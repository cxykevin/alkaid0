package codebase

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cxykevin/alkaid0/config"
)

// ---------------------------------------------------------------------------
// 会话历史索引
//
// 与代码索引共用同一个 .alkaid0/codebase.sqlite，但使用独立的 items / FTS /
// vec 三张表：代码按「文件+符号」唯一，历史按「会话+轮次」唯一，两者混在同一
// 张表会互相覆盖。
//
// 一条记录 = 一轮对话：用户输入 + 该轮最后一条 assistant 正文。思考内容、
// 工具调用与工具结果、以及工具调用前后的中间 assistant 消息全部不收录。
// ---------------------------------------------------------------------------

// historyContentMaxBytes 单轮内容入库上限（按字节，保留开头并标注截断）。
const historyContentMaxBytes = 32 * 1024

// HistoryTurn 一轮对话（用户输入 + 该轮最后一条 assistant 正文）。
type HistoryTurn struct {
	ChatID     uint32
	UserMsgID  uint64
	AgentMsgID uint64
	Content    string
	// CreatedAt 用户消息时间（unix 秒）。0 时取当前时间。
	CreatedAt int64
}

// HistoryResult 历史检索结果。
type HistoryResult struct {
	ID         int64   `json:"id"`
	ChatID     uint32  `json:"chat_id"`
	UserMsgID  uint64  `json:"user_msg_id"`
	AgentMsgID uint64  `json:"agent_msg_id"`
	Content    string  `json:"content"`
	CreatedAt  int64   `json:"created_at"`
	Score      float64 `json:"score,omitempty"`
	Distance   float64 `json:"distance,omitempty"`
}

// historyTurnHash 计算一轮内容的嵌入哈希。agentMsgID 参与哈希：
// 重新生成/回滚后同一 user 消息会得到新的 assistant 回复，内容必须重嵌入。
func historyTurnHash(turn HistoryTurn) string {
	return embedHash(strconv.FormatUint(turn.AgentMsgID, 10) + "\x00" + turn.Content)
}

// truncateHistoryContent 截断超长轮次内容，保留开头（用户问题通常在最前）。
func truncateHistoryContent(content string) string {
	if len(content) <= historyContentMaxBytes {
		return content
	}
	cut := historyContentMaxBytes
	for cut > 0 && !utf8RuneStart(content[cut]) {
		cut--
	}
	return content[:cut] + "\n...[truncated]"
}

// utf8RuneStart 判断字节是否是 UTF-8 字符的首字节。
func utf8RuneStart(b byte) bool {
	return b&0xC0 != 0x80
}

// normalizeHistoryTurn 归一化轮次：裁剪内容、补时间。
func normalizeHistoryTurn(turn HistoryTurn) HistoryTurn {
	turn.Content = truncateHistoryContent(turn.Content)
	if turn.CreatedAt <= 0 {
		turn.CreatedAt = time.Now().Unix()
	}
	return turn
}

// IndexHistoryTurn 写入一轮历史：同步更新 BM25/FTS，内容变化时再异步提交嵌入任务。
// 返回是否真正写入/更新（已索引且内容未变时返回 false，调用方可跳过）。
func IndexHistoryTurn(directory string, turn HistoryTurn) (bool, error) {
	if turn.ChatID == 0 || turn.UserMsgID == 0 {
		return false, nil
	}
	turn = normalizeHistoryTurn(turn)
	if strings.TrimSpace(turn.Content) == "" {
		return false, nil
	}

	cdb, err := getOrCreateDB(directory)
	if err != nil {
		return false, err
	}
	if err := cdb.ensureDBOpen(); err != nil {
		return false, err
	}

	hash := historyTurnHash(turn)
	// 内容 hash 入队前就落库，用于跳过重复索引与 worker 的过期判定；
	// 向量是否已完成由 embedded 列表达。

	embedded := 0
	if cdb.modelID == "" {
		// 无 embedding 模型（BM25-only）：直接标记已完成，不入队。
		embedded = 1
	}
	id, changed, err := cdb.upsertHistory(turn, hash, embedded)
	if err != nil || !changed {
		return changed, err
	}

	if cdb.modelID != "" {
		task := EmbedTask{
			FileType:     EmbedTaskHistory,
			HistoryID:    id,
			ExpectedHash: hash,
			EmbedText:    turn.Content,
			FullContent:  turn.Content,
			FilePath:     fmt.Sprintf("history/%d", turn.ChatID),
		}
		if err := AddToQueue(directory, task); err != nil {
			cdb.logger.Warn("enqueue history %d/%d: %v", turn.ChatID, turn.UserMsgID, err)
		}
	}
	return true, nil
}

// IndexHistoryTurns 批量写入轮次，返回实际写入/更新的条数。
// progress 可为 nil；回调参数为 (已处理轮次, 总轮次)。
func IndexHistoryTurns(directory string, turns []HistoryTurn, progress func(processed, total int)) (int, error) {
	total := len(turns)
	written := 0
	for i, turn := range turns {
		changed, err := IndexHistoryTurn(directory, turn)
		if err != nil {
			return written, err
		}
		if changed {
			written++
		}
		if progress != nil {
			progress(i+1, total)
		}
	}
	return written, nil
}

// upsertHistory 在 cdb.mu 下写入 codebase_history。
// 已存在且 hash 相同返回 changed=false；hash 为空表示上次嵌入失败，需要重试。
func (cdb *DB) upsertHistory(turn HistoryTurn, hash string, embedded int) (int64, bool, error) {
	cdb.mu.Lock()
	defer cdb.mu.Unlock()

	if err := cdb.ensureDBOpen(); err != nil {
		return 0, false, err
	}

	var (
		id       int64
		existing string
	)
	err := cdb.db.QueryRow(
		"SELECT id, embed_hash FROM codebase_history WHERE chat_id=? AND user_msg_id=?",
		turn.ChatID, turn.UserMsgID,
	).Scan(&id, &existing)
	switch {
	case err == nil:
		// hash 相同说明内容未变：无论向量是否仍在队列里，都不重复写入/入队。
		if existing == hash {
			return id, false, nil
		}
		if _, err := cdb.db.Exec(`
			UPDATE codebase_history
			SET agent_msg_id=?, content=?, embed_text=?, embed_hash=?, embedded=?, created_at=?, updated_at=CURRENT_TIMESTAMP
			WHERE id=?`,
			turn.AgentMsgID, turn.Content, turn.Content, hash, embedded, turn.CreatedAt, id,
		); err != nil {
			return 0, false, fmt.Errorf("update history: %w", err)
		}
		return id, true, nil
	case errors.Is(err, sql.ErrNoRows):
		err = cdb.db.QueryRow(`
			INSERT INTO codebase_history (chat_id, user_msg_id, agent_msg_id, content, embed_text, embed_hash, embedded, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			RETURNING id`,
			turn.ChatID, turn.UserMsgID, turn.AgentMsgID, turn.Content, turn.Content, hash, embedded, turn.CreatedAt,
		).Scan(&id)
		if err != nil {
			return 0, false, fmt.Errorf("insert history: %w", err)
		}
		return id, true, nil
	default:
		return 0, false, fmt.Errorf("query history: %w", err)
	}
}

// historyEmbedState 读取指定历史行的内容 hash 与「向量是否已写入」标记。
// 内容 hash 在入队前就落库（用于跳过重复索引），因此 worker 不能只看 hash，
// 必须同时确认 embedded=1 才能跳过。
func (cdb *DB) historyEmbedState(id int64) (hash string, embedded int, err error) {
	cdb.mu.RLock()
	defer cdb.mu.RUnlock()

	if err := cdb.ensureDBOpen(); err != nil {
		return "", 0, err
	}
	err = cdb.db.QueryRow("SELECT embed_hash, embedded FROM codebase_history WHERE id=?", id).Scan(&hash, &embedded)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	return hash, embedded, err
}

// saveHistoryEmbedded 标记历史行向量已完成（BM25-only 模式使用）。
func (cdb *DB) saveHistoryEmbedded(id int64) error {
	cdb.mu.Lock()
	defer cdb.mu.Unlock()

	if err := cdb.ensureDBOpen(); err != nil {
		return err
	}
	_, err := cdb.db.Exec(
		"UPDATE codebase_history SET embedded=1, updated_at=CURRENT_TIMESTAMP WHERE id=?",
		id,
	)
	return err
}

// historyRowExists 判断历史行是否仍存在（rewind / clean 可能已删除）。
func (cdb *DB) historyRowExists(id int64, exists *bool) error {
	cdb.mu.RLock()
	defer cdb.mu.RUnlock()

	if err := cdb.ensureDBOpen(); err != nil {
		return err
	}
	return cdb.db.QueryRow("SELECT EXISTS(SELECT 1 FROM codebase_history WHERE id=?)", id).Scan(exists)
}

// ---------------------------------------------------------------------------
// 检索
// ---------------------------------------------------------------------------

// searchHistoryBM25 历史表的 BM25 关键词检索。
// scopeChatID 非 0 时只搜该会话；否则排除 excludeChatID（默认排除当前会话）。
func (cdb *DB) searchHistoryBM25(ctx context.Context, query string, limit int, scopeChatID, excludeChatID uint32) ([]HistoryResult, error) {
	keywords := extractKeywords(query)
	if len(keywords) == 0 {
		return nil, nil
	}

	where, args := historyChatFilter(scopeChatID, excludeChatID)
	sqlQuery := fmt.Sprintf(`SELECT
		h.id, h.chat_id, h.user_msg_id, h.agent_msg_id, h.content, h.created_at,
		bm25(codebase_history_fts, 1.0) AS score
	FROM codebase_history_fts
	JOIN codebase_history h ON h.id = codebase_history_fts.rowid
	WHERE codebase_history_fts MATCH ?%s
	ORDER BY score
	LIMIT ?`, where)
	args = append([]any{buildFTSQuery(keywords)}, args...)
	args = append(args, limit)

	cdb.mu.RLock()
	defer cdb.mu.RUnlock()
	if err := cdb.ensureDBOpen(); err != nil {
		return nil, err
	}
	rows, err := cdb.db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("history bm25: %w", err)
	}
	defer rows.Close()

	var out []HistoryResult
	for rows.Next() {
		var (
			r                                      HistoryResult
			id, chatID, userID, agentID, createdAt int64
		)
		if err := rows.Scan(&id, &chatID, &userID, &agentID, &r.Content, &createdAt, &r.Score); err != nil {
			return nil, fmt.Errorf("scan history bm25: %w", err)
		}
		r.ID, r.ChatID, r.UserMsgID, r.AgentMsgID, r.CreatedAt = id, uint32(chatID), uint64(userID), uint64(agentID), createdAt
		out = append(out, r)
	}
	return out, rows.Err()
}

// searchHistoryVector 历史表的向量检索。
func (cdb *DB) searchHistoryVector(ctx context.Context, query string, limit int, scopeChatID, excludeChatID uint32) ([]HistoryResult, error) {
	if cdb.modelID == "" {
		return nil, nil
	}
	vec, err := cdb.embedQuery(ctx, query)
	if err != nil {
		return nil, err
	}
	if wantDim := cdb.expectedDim(); len(vec) != wantDim {
		return nil, fmt.Errorf("embedding dimension mismatch: query vector has %d dimensions, history index expects %d", len(vec), wantDim)
	}

	where, args := historyChatFilter(scopeChatID, excludeChatID)
	sqlQuery := fmt.Sprintf(`SELECT
		h.id, h.chat_id, h.user_msg_id, h.agent_msg_id, h.content, h.created_at, v.distance
	FROM codebase_history_vec v
	JOIN codebase_history h ON h.id = v.id
	WHERE v.embedding MATCH ? AND v.k = ?%s`, where)
	args = append([]any{float32SliceToBytes(vec), limit}, args...)

	cdb.mu.RLock()
	defer cdb.mu.RUnlock()
	if err := cdb.ensureDBOpen(); err != nil {
		return nil, err
	}
	rows, err := cdb.db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("history vector: %w", err)
	}
	defer rows.Close()

	var out []HistoryResult
	for rows.Next() {
		var (
			r                                      HistoryResult
			id, chatID, userID, agentID, createdAt int64
		)
		if err := rows.Scan(&id, &chatID, &userID, &agentID, &r.Content, &createdAt, &r.Distance); err != nil {
			return nil, fmt.Errorf("scan history vector: %w", err)
		}
		r.ID, r.ChatID, r.UserMsgID, r.AgentMsgID, r.CreatedAt = id, uint32(chatID), uint64(userID), uint64(agentID), createdAt
		out = append(out, r)
	}
	return out, rows.Err()
}

// historyChatFilter 构造会话过滤条件（SQL 片段 + 参数）。
func historyChatFilter(scopeChatID, excludeChatID uint32) (string, []any) {
	if scopeChatID != 0 {
		return " AND h.chat_id = ?", []any{scopeChatID}
	}
	if excludeChatID != 0 {
		return " AND h.chat_id <> ?", []any{excludeChatID}
	}
	return "", nil
}

// SearchHistory 在历史表上执行 BM25 + 向量混合检索。
//
// 两路结果按 row id 去重；先按融合得分选出最相关的 limit 条，再按时间倒序
// （最新在前）返回。调用方通常把 limit 限制为 3。
func (cdb *DB) SearchHistory(ctx context.Context, query string, limit int, scopeChatID, excludeChatID uint32) ([]HistoryResult, error) {
	if limit <= 0 {
		limit = 10
	}
	ec := config.For(cdb.directory).Context.Codebase
	bm25Weight := clampWeight(ec.BM25Weight, 0.7)
	vecWeight := 1.0 - bm25Weight

	var vecL2Threshold float64
	vecMinSim := clampWeight(ec.VectorMinSimilarity, 0.5)
	if vecMinSim < 1.0 {
		vecL2Threshold = math.Sqrt(2.0 * (1.0 - vecMinSim))
	}
	bm25RetScore := ec.BM25RetentionScore

	candidate := limit * 4
	bm25, bm25Err := cdb.searchHistoryBM25(ctx, query, candidate, scopeChatID, excludeChatID)
	vec, vecErr := cdb.searchHistoryVector(ctx, query, candidate, scopeChatID, excludeChatID)
	if bm25Err != nil && vecErr != nil {
		return nil, fmt.Errorf("history search failed: bm25=%v, vector=%v", bm25Err, vecErr)
	}

	type scored struct {
		result    HistoryResult
		bm25Score float64
		vecDist   float64
		hasBM25   bool
		hasVec    bool
	}
	merged := make(map[int64]*scored, len(bm25)+len(vec))

	var minBM25Score float64
	haveBM25 := false
	for _, r := range bm25 {
		if !bm25Retained(r.Score, bm25RetScore) {
			continue
		}
		merged[r.ID] = &scored{result: r, bm25Score: r.Score, hasBM25: true}
		if !haveBM25 || r.Score < minBM25Score {
			minBM25Score = r.Score
			haveBM25 = true
		}
	}

	var maxDist float64
	for _, r := range vec {
		if vecL2Threshold > 0 && r.Distance > vecL2Threshold {
			continue
		}
		if r.Distance > maxDist {
			maxDist = r.Distance
		}
	}
	for _, r := range vec {
		if vecL2Threshold > 0 && r.Distance > vecL2Threshold {
			continue
		}
		if s, ok := merged[r.ID]; ok {
			s.vecDist, s.hasVec = r.Distance, true
			s.result.Distance = r.Distance
		} else {
			merged[r.ID] = &scored{result: r, vecDist: r.Distance, hasVec: true}
		}
	}

	if len(merged) == 0 {
		return nil, nil
	}

	all := make([]*scored, 0, len(merged))
	for _, s := range merged {
		normBM25 := 1.0
		if s.hasBM25 {
			normBM25 = normalizedBM25(s.bm25Score, minBM25Score)
		}
		normVec := 1.0
		if maxDist > 0 && s.hasVec {
			normVec = s.vecDist / maxDist
		}
		s.result.Score = bm25Weight*normBM25 + vecWeight*normVec
		all = append(all, s)
	}

	// 先按相关度取前 limit 条，再按时间倒序（同时间按 id 倒序）。
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].result.Score != all[j].result.Score {
			return all[i].result.Score < all[j].result.Score
		}
		return all[i].result.ID > all[j].result.ID
	})
	if len(all) > limit {
		all = all[:limit]
	}
	out := make([]HistoryResult, len(all))
	for i, s := range all {
		out[i] = s.result
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

// SearchHistory 包级便捷入口。
func SearchHistory(ctx context.Context, directory, query string, limit int, scopeChatID, excludeChatID uint32) ([]HistoryResult, error) {
	cdb, err := getOrCreateDB(directory)
	if err != nil {
		return nil, fmt.Errorf("get db for %s: %w", directory, err)
	}
	return cdb.SearchHistory(ctx, query, limit, scopeChatID, excludeChatID)
}

// ---------------------------------------------------------------------------
// Schema
// ---------------------------------------------------------------------------

// ensureHistorySchema 创建历史索引表（幂等，供新库与已有库迁移共用）。
func (cdb *DB) ensureHistorySchema() error {
	if _, err := cdb.db.Exec(fmt.Sprintf(
		`CREATE VIRTUAL TABLE IF NOT EXISTS codebase_history_vec USING vec0(
			id INTEGER PRIMARY KEY,
			embedding float[%d]
		)`, cdb.dimension)); err != nil {
		return fmt.Errorf("create history vec table: %w", err)
	}

	// 兼容开发期已建表但尚无 embedded 列的库（已发布版本没有历史表）。
	_, _ = cdb.db.Exec("ALTER TABLE codebase_history ADD COLUMN embedded INTEGER NOT NULL DEFAULT 0")

	if _, err := cdb.db.Exec(`
		CREATE TABLE IF NOT EXISTS codebase_history(
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			chat_id INTEGER NOT NULL,
			user_msg_id INTEGER NOT NULL,
			agent_msg_id INTEGER NOT NULL DEFAULT 0,
			content TEXT NOT NULL,
			embed_text TEXT NOT NULL,
			embed_hash TEXT NOT NULL DEFAULT '',
			embedded INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL DEFAULT 0,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(chat_id, user_msg_id)
		)
	`); err != nil {
		return fmt.Errorf("create history table: %w", err)
	}

	if _, err := cdb.db.Exec(`
		CREATE VIRTUAL TABLE IF NOT EXISTS codebase_history_fts USING fts5(
			content,
			content='codebase_history',
			content_rowid='id',
			tokenize='unicode61 remove_diacritics 2'
		)
	`); err != nil {
		return fmt.Errorf("create history fts table: %w", err)
	}

	triggers := []struct {
		name string
		sql  string
	}{
		{"codebase_history_ai", `
			CREATE TRIGGER IF NOT EXISTS codebase_history_ai AFTER INSERT ON codebase_history BEGIN
				INSERT INTO codebase_history_fts(rowid, content) VALUES (new.id, new.content);
			END
		`},
		{"codebase_history_ad", `
			CREATE TRIGGER IF NOT EXISTS codebase_history_ad AFTER DELETE ON codebase_history BEGIN
				INSERT INTO codebase_history_fts(codebase_history_fts, rowid, content)
				VALUES ('delete', old.id, old.content);
			END
		`},
		{"codebase_history_au", `
			CREATE TRIGGER IF NOT EXISTS codebase_history_au AFTER UPDATE ON codebase_history BEGIN
				INSERT INTO codebase_history_fts(codebase_history_fts, rowid, content)
				VALUES ('delete', old.id, old.content);
				INSERT INTO codebase_history_fts(rowid, content) VALUES (new.id, new.content);
			END
		`},
	}
	for _, t := range triggers {
		if _, err := cdb.db.Exec(t.sql); err != nil {
			return fmt.Errorf("create history trigger %s: %w", t.name, err)
		}
	}
	return nil
}

// legacyChatHistoryMetaKey 标记旧 chathistory/{id} 条目已清理。
const legacyChatHistoryMetaKey = "legacy_chathistory_removed"

// removeLegacyChatHistory 一次性清理旧实现写入 codebase_items 的 chathistory/{id}
// 整会话条目（连同其向量）。旧实现每条会话一个大文件，新历史表按轮次存储。
func (cdb *DB) removeLegacyChatHistory() error {
	if v, _ := readMeta(cdb.db, legacyChatHistoryMetaKey); v == "1" {
		return nil
	}

	tx, err := cdb.db.Begin()
	if err != nil {
		return fmt.Errorf("begin legacy cleanup: %w", err)
	}
	defer tx.Rollback()

	rows, err := tx.Query("SELECT id FROM codebase_items WHERE file_path LIKE 'chathistory/%'")
	if err != nil {
		return fmt.Errorf("query legacy chathistory: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()

	for _, id := range ids {
		if _, err := tx.Exec("DELETE FROM codebase_vec WHERE id=?", id); err != nil {
			cdb.logger.Warn("delete legacy chathistory vec id=%d: %v", id, err)
		}
	}
	if _, err := tx.Exec("DELETE FROM codebase_items WHERE file_path LIKE 'chathistory/%'"); err != nil {
		return fmt.Errorf("delete legacy chathistory: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit legacy cleanup: %w", err)
	}

	if err := writeMeta(cdb.db, legacyChatHistoryMetaKey, "1"); err != nil {
		cdb.logger.Warn("write legacy cleanup meta: %v", err)
	}
	if len(ids) > 0 {
		cdb.logger.Info("removed %d legacy chathistory entries from codebase_items", len(ids))
	}
	return nil
}
