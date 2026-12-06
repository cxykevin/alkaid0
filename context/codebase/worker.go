package codebase

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime"

	"github.com/cxykevin/alkaid0/provider/request"
	"github.com/cxykevin/alkaid0/provider/request/structs"
)

// startWorker 启动当前目录的 worker goroutine（如果尚未运行）。
//
// 已注册的 worker 若其 ctx 已被取消（stopWorker 已发出 cancel、但状态尚未清理的
// 停止窗口），同样视为不可用并启动新 worker 接管：只判断 workerCancel != nil
// 会把停止窗口内入队的任务留给一个正在退出的 worker，队列将永久停摆（丢唤醒）。
func (cdb *DB) startWorker() {
	cdb.mu.Lock()
	if cdb.workerCtx != nil && cdb.workerCtx.Err() == nil {
		cdb.mu.Unlock()
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	cdb.workerCtx = ctx
	cdb.workerCancel = cancel
	cdb.workerDone = done
	cdb.mu.Unlock()

	go cdb.worker(ctx, done)
}

// stopWorker 停止当前目录的 worker，等待当前任务处理完成
func (cdb *DB) stopWorker() {
	cdb.mu.Lock()
	cancel := cdb.workerCancel
	ctx := cdb.workerCtx
	done := cdb.workerDone
	cdb.mu.Unlock()

	if cancel == nil {
		return
	}

	cancel()
	if done != nil {
		<-done
	}

	cdb.mu.Lock()
	// 只清理仍指向本次停止的 worker 的状态：等待退出期间可能有新的 worker
	// 被 startWorker 启动（旧 ctx 已取消），不能把新 worker 的状态一并清掉。
	if cdb.workerCtx == ctx {
		cdb.workerCtx = nil
		cdb.workerCancel = nil
		cdb.workerDone = nil
	}
	cdb.mu.Unlock()
}

// worker 单个目录的嵌入任务处理 goroutine
func (cdb *DB) worker(ctx context.Context, done chan struct{}) {
	defer close(done)
	defer func() {
		if r := recover(); r != nil {
			cdb.logger.Error("worker panic: %v", r)
			buf := make([]byte, 4096)
			n := runtime.Stack(buf, false)
			cdb.logger.Error("stack: %s", string(buf[:n]))

			if ctx.Err() == nil {
				// 先清除仍属于本 worker 的状态再重启，否则 startWorker 会因
				// workerCtx 仍指向本（已 panic 的）worker 而直接返回，
				// 导致 worker 永久死亡、队列停摆。
				cdb.mu.Lock()
				if cdb.workerCtx == ctx {
					cdb.workerCancel = nil
					cdb.workerCtx = nil
					cdb.workerDone = nil
				}
				cdb.mu.Unlock()
				cdb.startWorker()
			}
		}
	}()

	cdb.logger.Info("worker started")
	defer cdb.logger.Info("worker stopped")

	for {
		task := cdb.queue.WaitPop(ctx)
		if task == nil {
			return
		}

		cdb.processTask(ctx, task)
	}
}

// errStaleEmbedTask 任务代次已过期：await 期间文件被重新刷新，内容已被新任务覆盖，
// 本次写入必须放弃（否则会把已清理的符号重新插回 BM25）。
var errStaleEmbedTask = errors.New("stale embed task")

// processTask 处理单个嵌入任务：无论成功与否都结束 in-flight 计数并关闭 Done；
// 失败时记录失败数，供索引终态如实报告（不再"条目被丢弃但状态仍写 completed"）。
func (cdb *DB) processTask(ctx context.Context, task *EmbedTask) {
	defer cdb.queue.FinishTask()

	// 刷新代次校验：单文件刷新入队的任务带 Seq；若之后又发生刷新（代次前进），
	// 本任务的内容已过期——继续处理会把已删除/已改写的符号重新写回索引，
	// 让 BM25 与磁盘不一致。
	if !cdb.seqStillCurrent(task) {
		cdb.logger.Debug("drop stale embed task %s:%s (seq %d)", task.FilePath, task.Symbol, task.Seq)
		if task.Done != nil {
			close(task.Done)
		}
		return
	}

	if err := cdb.embedAndStore(ctx, task); err != nil {
		if errors.Is(err, errStaleEmbedTask) {
			// 等待 API 期间文件又被刷新：内容已由刷新路径同步写入，这里丢弃即可。
			cdb.logger.Debug("drop stale embed task %s:%s (superseded while embedding)", task.FilePath, task.Symbol)
		} else {
			cdb.queue.RecordFailure()
			cdb.logger.Error("embed %s:%s: %v", task.FilePath, task.Symbol, err)
		}
	}

	if task.Done != nil {
		close(task.Done)
	}
}

// seqStillCurrent 判断任务代次是否仍是最新：普通索引任务（Seq=0）恒为 true；
// 刷新任务在之后又发生刷新时返回 false，调用方应丢弃任务。
func (cdb *DB) seqStillCurrent(task *EmbedTask) bool {
	return task.Seq == 0 || task.Seq == fileRefreshSeq(fileKey(cdb.directory, task.FilePath))
}

// embedAndStore 执行嵌入计算并存储结果到数据库
func (cdb *DB) embedAndStore(ctx context.Context, task *EmbedTask) error {
	if task.FileType == EmbedTaskHistory {
		return cdb.embedAndStoreHistory(ctx, task)
	}

	hash := embedHash(task.EmbedText)

	// 检查是否已有相同 hash 的记录，避免重复嵌入
	existingHash, err := cdb.checkExistingHash(task.FilePath, task.Symbol)
	if err != nil {
		return fmt.Errorf("check hash: %w", err)
	}
	if existingHash == hash {
		// hash 相同：跳过 API 和向量写入，但更新元数据（full_content, tags）
		cdb.logger.Debug("skip %s:%s (hash unchanged)", task.FilePath, task.Symbol)
		return cdb.updateMetadata(task.FilePath, task.Symbol, task.FullContent, task.Tags)
	}

	// 无 embedding 模型（BM25-only 模式）：仅入库内容，不嵌入、不存向量。
	// 这样即使未配置 embedding 模型，代码库的 BM25 全文检索依然可用。
	if cdb.modelID == "" {
		if _, err := cdb.upsertItem(task, hash); err != nil {
			return err
		}
		cdb.logger.Info("stored (bm25 only) %s:%s", task.FilePath, task.Symbol)
		return nil
	}

	cdb.logger.Info("embedding %s:%s (%d chars)", task.FilePath, task.Symbol, len(task.EmbedText))

	// 调用嵌入 API
	req := structs.EmbeddingRequest{
		Input: []string{task.EmbedText},
		Model: cdb.modelID,
	}
	embeddings, err := request.SimpleOpenAIEmbedding(ctx, cdb.providerURL, cdb.providerKey, cdb.modelID, req)
	if err != nil {
		return cdb.storeContentOnly(task, fmt.Errorf("api call: %w", err))
	}
	if len(embeddings) == 0 {
		return cdb.storeContentOnly(task, fmt.Errorf("api returned empty embeddings"))
	}

	// 维度校验：写入 vec0 前必须确认向量维度与建表维度一致。
	// 模型换版本或 Dimension 配置错误时，错误维度的向量要么写入失败（整条被丢弃）、
	// 要么污染索引使检索结果随机错误；这里显式拒绝并给出可定位的错误。
	if wantDim := cdb.expectedDim(); len(embeddings[0]) != wantDim {
		return cdb.storeContentOnly(task, fmt.Errorf(
			"embedding dimension mismatch: got %d, want %d (model=%s)；请检查 embedding 模型的 ProviderSpecificConfig.Dimension",
			len(embeddings[0]), wantDim, cdb.modelID))
	}

	// 存入数据库
	cdb.mu.Lock()
	defer cdb.mu.Unlock()

	// API 调用可能耗时数秒；期间文件可能又被刷新（代次前进），落库前再校验一次。
	// 校验必须与写入同处 cdb.mu 之下：CleanSymbols/RefreshFile 也在该锁内写库，
	// 否则会出现"校验通过 → 刷新删除旧符号 → 旧任务把符号写回"的窗口。
	if !cdb.seqStillCurrent(task) {
		return errStaleEmbedTask
	}

	if err := cdb.ensureDBOpen(); err != nil {
		return err
	}

	tx, err := cdb.db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	tagsJSON := tagsToJSON(task.Tags)

	// 用 RETURNING id 取回记录主键，不能用 res.LastInsertId()：
	// SQLite 仅在真正执行 INSERT 时更新 last_insert_rowid()，走 ON CONFLICT DO UPDATE
	// 分支时它保持上一次插入的值，于是"更新已有条目"会拿到陈旧的 id —— 新向量被写到
	// 别的代码条目上、被更新条目的旧向量被误删，语义检索会静默返回错误结果。
	var itemID int64
	if err := tx.QueryRow(`
		INSERT INTO codebase_items (file_path, symbol, tags, full_content, embed_text, embed_hash)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(file_path, symbol) DO UPDATE SET
			tags=excluded.tags,
			full_content=excluded.full_content,
			embed_text=excluded.embed_text,
			embed_hash=excluded.embed_hash,
			updated_at=CURRENT_TIMESTAMP
		RETURNING id
	`, task.FilePath, task.Symbol, tagsJSON, task.FullContent, task.EmbedText, hash).Scan(&itemID); err != nil {
		return fmt.Errorf("upsert items: %w", err)
	}

	// 先删除旧向量（如果是更新），再插入新向量
	if _, err := tx.Exec("DELETE FROM codebase_vec WHERE id=?", itemID); err != nil {
		return fmt.Errorf("delete old vec id=%d: %w", itemID, err)
	}

	vecBytes := float32SliceToBytes(embeddings[0])
	if _, err := tx.Exec(
		"INSERT INTO codebase_vec (id, embedding) VALUES (?, ?)",
		itemID, vecBytes,
	); err != nil {
		return fmt.Errorf("insert vec: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	cdb.logger.Info("stored %s:%s id=%d dim=%d", task.FilePath, task.Symbol, itemID, len(embeddings[0]))
	return nil
}

// storeContentOnly 嵌入失败时的兜底写入：内容照常入库供 BM25 全文检索，
// 但 embed_hash 留空——表示尚未完成向量嵌入，既不会被后续索引当作"已完成"
// 跳过重试，也不会留下与内容错配的旧向量。
func (cdb *DB) storeContentOnly(task *EmbedTask, cause error) error {
	itemID, err := cdb.upsertItem(task, "")
	if errors.Is(err, errStaleEmbedTask) {
		// 旧代次任务的内容已由 RefreshFile 同步写入 BM25；兜底写入只会把已被
		// 清理的符号复活，按丢弃处理（不算嵌入失败）。
		return nil
	}
	if err != nil {
		cdb.logger.Error("store content-only %s:%s failed: %v", task.FilePath, task.Symbol, err)
		return fmt.Errorf("%w（兜底写入内容也失败: %v）", cause, err)
	}

	// 内容已更新，删除可能残留的旧向量，避免旧向量与新内容错配返回错误结果
	cdb.mu.Lock()
	defer cdb.mu.Unlock()
	if err := cdb.ensureDBOpen(); err != nil {
		return fmt.Errorf("%w（清理旧向量失败: %v）", cause, err)
	}
	if _, err := cdb.db.Exec("DELETE FROM codebase_vec WHERE id=?", itemID); err != nil {
		cdb.logger.Warn("delete stale vec id=%d: %v", itemID, err)
	}
	return cause
}

// embedAndStoreHistory 处理历史索引任务：嵌入成功后写 codebase_history_vec
// 并把 embedded 置 1。embed_hash 始终等于 historyTurnHash（入队前已落库），
// 不在 worker 侧改写——否则 IndexHistoryTurn 会因 hash 不一致误判内容变化、
// 重复入队重嵌入（Windows CI 的 -race 曾抓到该缺陷）。
func (cdb *DB) embedAndStoreHistory(ctx context.Context, task *EmbedTask) error {
	existing, embedded, err := cdb.historyEmbedState(task.HistoryID)
	if err != nil {
		return fmt.Errorf("check history hash: %w", err)
	}
	// 行已删除（rewind / clean）或内容已被重新生成（新任务会写自己的向量）：
	// 过期任务静默丢弃，不算失败。
	if existing == "" && embedded == 0 && task.HistoryID != 0 {
		var exists bool
		if err := cdb.historyRowExists(task.HistoryID, &exists); err != nil {
			return fmt.Errorf("check history row: %w", err)
		}
		if !exists {
			return nil
		}
	}
	if existing != task.ExpectedHash {
		// 行还在但 hash 已被更新：内容被重新生成，交给新任务处理。
		return nil
	}
	if embedded == 1 {
		return nil
	}

	// 无 embedding 模型：只标记完成，保证同一轮不会被反复重试。
	if cdb.modelID == "" {
		return cdb.saveHistoryEmbedded(task.HistoryID)
	}

	req := structs.EmbeddingRequest{
		Input: []string{task.EmbedText},
		Model: cdb.modelID,
	}
	embeddings, err := request.SimpleOpenAIEmbedding(ctx, cdb.providerURL, cdb.providerKey, cdb.modelID, req)
	if err != nil {
		return cdb.storeHistoryContentOnly(task, fmt.Errorf("api call: %w", err))
	}
	if len(embeddings) == 0 {
		return cdb.storeHistoryContentOnly(task, fmt.Errorf("api returned empty embeddings"))
	}
	if wantDim := cdb.expectedDim(); len(embeddings[0]) != wantDim {
		return cdb.storeHistoryContentOnly(task, fmt.Errorf(
			"embedding dimension mismatch: got %d, want %d (model=%s)", len(embeddings[0]), wantDim, cdb.modelID))
	}

	cdb.mu.Lock()
	defer cdb.mu.Unlock()
	if err := cdb.ensureDBOpen(); err != nil {
		return err
	}

	tx, err := cdb.db.Begin()
	if err != nil {
		return fmt.Errorf("begin history tx: %w", err)
	}
	defer tx.Rollback()

	res, err := tx.Exec(
		"UPDATE codebase_history SET embedded=1, updated_at=CURRENT_TIMESTAMP WHERE id=? AND embed_hash=?",
		task.HistoryID, task.ExpectedHash,
	)
	if err != nil {
		return fmt.Errorf("update history hash: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// 行已被删除（rewind / clean）：不要把孤儿向量写进向量表。
		return nil
	}

	if _, err := tx.Exec("DELETE FROM codebase_history_vec WHERE id=?", task.HistoryID); err != nil {
		return fmt.Errorf("delete old history vec id=%d: %w", task.HistoryID, err)
	}
	if _, err := tx.Exec(
		"INSERT INTO codebase_history_vec (id, embedding) VALUES (?, ?)",
		task.HistoryID, float32SliceToBytes(embeddings[0]),
	); err != nil {
		return fmt.Errorf("insert history vec: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit history tx: %w", err)
	}
	cdb.logger.Info("stored history id=%d dim=%d", task.HistoryID, len(embeddings[0]))
	return nil
}

// storeHistoryContentOnly 历史嵌入失败时的兜底：保留 BM25 内容、清掉旧向量，
// embed_hash 留空以便下次索引重试。
func (cdb *DB) storeHistoryContentOnly(task *EmbedTask, cause error) error {
	cdb.mu.Lock()
	defer cdb.mu.Unlock()
	if err := cdb.ensureDBOpen(); err != nil {
		return fmt.Errorf("%w（清理历史向量失败: %v）", cause, err)
	}
	if _, err := cdb.db.Exec("UPDATE codebase_history SET embed_hash='', embedded=0 WHERE id=?", task.HistoryID); err != nil {
		cdb.logger.Warn("reset history hash id=%d: %v", task.HistoryID, err)
	}
	if _, err := cdb.db.Exec("DELETE FROM codebase_history_vec WHERE id=?", task.HistoryID); err != nil {
		cdb.logger.Warn("delete stale history vec id=%d: %v", task.HistoryID, err)
	}
	return cause
}

// expectedDim 返回索引实际使用的向量维度：优先使用 codebase_vec 建表时声明的维度，
// 读不到时退回配置维度。检索与写入共用，保证两边校验一致。
func (cdb *DB) expectedDim() int {
	cdb.mu.RLock()
	defer cdb.mu.RUnlock()
	if cdb.vecDim > 0 {
		return cdb.vecDim
	}
	return cdb.dimension
}

// upsertItem 插入或更新 codebase_items 记录（FTS5 触发器自动同步全文索引），返回记录 ID。
// 供 BM25-only 模式（无 embedding 模型）与完整嵌入流程共用。
func (cdb *DB) upsertItem(task *EmbedTask, hash string) (int64, error) {
	cdb.mu.Lock()
	defer cdb.mu.Unlock()

	// 代次校验放在锁内：CleanSymbols/RefreshFile 也持有 cdb.mu 写库，锁内校验
	// 才能保证"过期任务不会在清理之后把符号写回"。RefreshFile 自己的同步写入
	// 刚取得代次，恒为最新，不受影响。
	if !cdb.seqStillCurrent(task) {
		return 0, errStaleEmbedTask
	}

	if err := cdb.ensureDBOpen(); err != nil {
		return 0, err
	}

	tagsJSON := tagsToJSON(task.Tags)

	// 同 storeEmbedding：必须用 RETURNING id，LastInsertId 在 ON CONFLICT DO UPDATE
	// 分支下返回的是陈旧值。
	var itemID int64
	if err := cdb.db.QueryRow(`
		INSERT INTO codebase_items (file_path, symbol, tags, full_content, embed_text, embed_hash)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(file_path, symbol) DO UPDATE SET
			tags=excluded.tags,
			full_content=excluded.full_content,
			embed_text=excluded.embed_text,
			embed_hash=excluded.embed_hash,
			updated_at=CURRENT_TIMESTAMP
		RETURNING id
	`, task.FilePath, task.Symbol, tagsJSON, task.FullContent, task.EmbedText, hash).Scan(&itemID); err != nil {
		return 0, fmt.Errorf("upsert items: %w", err)
	}
	return itemID, nil
}

// checkExistingHash 检查指定文件+符号是否已存在并返回其 hash
func (cdb *DB) checkExistingHash(filePath, symbol string) (string, error) {
	if err := cdb.ensureDBOpen(); err != nil {
		return "", err
	}

	var hash string
	err := cdb.db.QueryRow(
		"SELECT embed_hash FROM codebase_items WHERE file_path=? AND symbol=?",
		filePath, symbol,
	).Scan(&hash)

	if err == sql.ErrNoRows {
		return "", nil
	}
	return hash, err
}

// updateMetadata 更新指定文件+符号的元数据和更新时间戳（hash 未变时调用）
func (cdb *DB) updateMetadata(filePath, symbol, fullContent string, tags []string) error {
	cdb.mu.Lock()
	defer cdb.mu.Unlock()

	if err := cdb.ensureDBOpen(); err != nil {
		return err
	}

	tagsJSON := tagsToJSON(tags)
	_, err := cdb.db.Exec(
		`UPDATE codebase_items SET full_content=?, tags=?, updated_at=CURRENT_TIMESTAMP
		 WHERE file_path=? AND symbol=?`,
		fullContent, tagsJSON, filePath, symbol,
	)
	return err
}

// float32SliceToBytes 将 float32 向量编码为 little-endian 字节序列（sqlite-vec 格式）
func float32SliceToBytes(vec []float32) []byte {
	b := make([]byte, len(vec)*4)
	for i, v := range vec {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(v))
	}
	return b
}
