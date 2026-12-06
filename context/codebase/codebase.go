package codebase

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cxykevin/alkaid0/config"
	"github.com/cxykevin/alkaid0/log"
)

// DB 单个目录的向量数据库实例
type DB struct {
	directory string
	db        *sql.DB

	// 嵌入模型信息（初始化时从配置快照，用于 schema 校验和 API 调用）
	modelName   string
	modelID     string
	dimension   int
	providerURL string
	providerKey string
	// vecDim codebase_vec 虚拟表实际声明的向量维度（ensureSchema 后读取），
	// 维度校验以物理表为准，避免配置/meta 与实际建表结果不一致时写入错误维度。
	vecDim int

	queue *QueueManager

	// workerOpMu 串行化 worker 的启动/停止（AddToQueue 与 StopDirectory），
	// 防止"停止并清空"与"确保 worker + 入队"交错后留下无人消费的任务。
	workerOpMu sync.Mutex

	workerCtx    context.Context
	workerCancel context.CancelFunc
	// workerDone 在 worker goroutine 退出时关闭，用于 stopWorker 等待其退出
	// （替代 WaitGroup：worker 可能在 Wait 期间被重启，复用 WaitGroup 会误 panic）。
	workerDone chan struct{}

	mu sync.RWMutex

	logger *log.LogsObj
}

// DirStatus 目录嵌入处理状态
type DirStatus struct {
	Directory    string `json:"directory"`
	QueueLen     int    `json:"queue_len"`
	TotalPushed  int    `json:"total_pushed"` // 累计入队任务数（用于进度计算）
	Processing   int    `json:"processing"`   // 已取走、尚未处理完成的任务数
	Failed       int    `json:"failed"`       // 嵌入失败的任务数
	WorkerActive bool   `json:"worker_active"`
	Paused       bool   `json:"paused"`
}

// Initialize 从全局配置读取嵌入模型信息，初始化 codebase 包
// 必须在调用其他任何函数前调用
func Initialize() error {
	mc, err := resolveModelFromCfg()
	if err != nil {
		return fmt.Errorf("codebase init: %w", err)
	}

	embedModelCfg = mc
	embedDim = mc.ProviderSpecificConfig.Dimension
	if embedDim <= 0 {
		embedDim = DefaultDim
	}

	logger.Info("codebase initialized: model=%s dim=%d", mc.ModelName, embedDim)
	return nil
}

// Shutdown 关闭所有目录的数据库连接和 worker
func Shutdown() error {
	VecDBsLock.Lock()
	dirs := make([]string, 0, len(VecDBs))
	for d := range VecDBs {
		dirs = append(dirs, d)
	}
	VecDBsLock.Unlock()

	var lastErr error
	for _, dir := range dirs {
		if err := closeDirectory(dir); err != nil {
			lastErr = err
		}
	}
	return lastErr
}

// AddToQueue 将嵌入任务加入指定目录的队列
// task.Priority=true 时插队到队头，否则加入队尾
func AddToQueue(directory string, task EmbedTask) error {
	cdb, err := getOrCreateDB(directory)
	if err != nil {
		return err
	}

	cdb.mu.RLock()
	q := cdb.queue
	cdb.mu.RUnlock()

	if q == nil {
		return fmt.Errorf("queue not ready for directory %s", directory)
	}

	// 与 StopDirectory 串行：保证"确保 worker 存活 + 入队"是原子的。
	// 否则 stopWorker 可能恰好在本函数判断 worker 之后、Push 之前完成停止与
	// 清空，任务留在队列里却没有任何消费者，队列永久卡住（丢唤醒）。
	cdb.workerOpMu.Lock()
	defer cdb.workerOpMu.Unlock()

	// 确保 worker 在运行：/index cancel 或 StopDirectory 会停止 worker，
	// 重新入队前需重启，否则任务无人消费、索引卡住（getOrCreateDB 只在创建时启动 worker）。
	cdb.startWorker()

	q.Push(&task)
	return nil
}

// CheckContentHash 检查指定文件+符号的嵌入哈希是否与当前内容一致
// 如果一致（内容未变）返回 true，可跳过入队
func CheckContentHash(directory, filePath, symbol, content string) (bool, error) {
	cdb, err := getOrCreateDB(directory)
	if err != nil {
		return false, err
	}

	existingHash, err := cdb.checkExistingHash(filePath, symbol)
	if err != nil {
		return false, err
	}
	if existingHash == "" {
		return false, nil
	}

	return existingHash == embedHash(content), nil
}

// StopDirectory 停止指定目录的 worker，清空队列中待处理的任务
func StopDirectory(directory string) error {
	cdb, err := getOrCreateDB(directory)
	if err != nil {
		return err
	}

	// 与 AddToQueue 串行，避免"停止并清空"与"确保 worker + 入队"交错后
	// 留下无人消费的任务（见 AddToQueue 注释）。
	cdb.workerOpMu.Lock()
	defer cdb.workerOpMu.Unlock()

	cdb.stopWorker()

	cdb.mu.Lock()
	if cdb.queue != nil {
		cdb.queue.Clear()
	}
	cdb.mu.Unlock()
	return nil
}

// ResumeDirectory 恢复指定目录的队列处理（重新启动 worker）
func ResumeDirectory(directory string) error {
	cdb, err := getOrCreateDB(directory)
	if err != nil {
		return err
	}
	cdb.startWorker()
	return nil
}

// DirectoryStatus 获取指定目录的处理状态
func DirectoryStatus(directory string) *DirStatus {
	VecDBsLock.Lock()
	cdb, ok := VecDBs[directory]
	VecDBsLock.Unlock()

	if !ok {
		return &DirStatus{
			Directory: directory,
		}
	}

	cdb.mu.RLock()
	defer cdb.mu.RUnlock()

	// workerCtx 已取消（stopWorker 正在停止、状态尚未清理）不算活跃
	workerActive := cdb.workerCancel != nil && cdb.workerCtx != nil && cdb.workerCtx.Err() == nil
	status := &DirStatus{
		Directory:    directory,
		WorkerActive: workerActive,
		Paused:       !workerActive,
	}
	if cdb.queue != nil {
		status.QueueLen, status.TotalPushed, status.Processing, status.Failed = cdb.queue.Stats()
	}
	return status
}

// CleanSymbols 删除指定文件中不在 activeSymbols 列表中的所有符号片段

// CleanDirectory 清空指定目录的 codebase 数据（删表重建，保留库文件）
func CleanDirectory(directory string) error {
	// 先取消正在进行的索引（RunIndex ctx + embedding worker + 队列）。
	// 否则残留的 RunIndex 会继续入队并重建刚清空的数据，clean 等于没清干净。
	if err := CancelIndex(directory); err != nil {
		return fmt.Errorf("cancel index: %w", err)
	}

	cdb, err := getOrCreateDB(directory)
	if err != nil {
		return fmt.Errorf("get db: %w", err)
	}

	// 先停止 worker（内部有自己的锁），再清数据
	cdb.stopWorker()

	cdb.mu.Lock()

	if cdb.queue != nil {
		cdb.queue.Clear()
	}

	if err := cdb.dropTables(); err != nil {
		cdb.mu.Unlock()
		return fmt.Errorf("drop tables: %w", err)
	}
	if err := cdb.createTables(); err != nil {
		cdb.mu.Unlock()
		return fmt.Errorf("create tables: %w", err)
	}

	cdb.mu.Unlock()

	// 重启 worker
	cdb.startWorker()

	return nil
}

// GetFilePaths 返回 codebase 中所有已索引的文件路径列表
func GetFilePaths(directory string) ([]string, error) {
	cdb, err := getOrCreateDB(directory)
	if err != nil {
		return nil, fmt.Errorf("get db: %w", err)
	}
	cdb.mu.RLock()
	defer cdb.mu.RUnlock()
	if err := cdb.ensureDBOpen(); err != nil {
		return nil, err
	}
	rows, err := cdb.db.Query("SELECT DISTINCT file_path FROM codebase_items")
	if err != nil {
		return nil, fmt.Errorf("query file paths: %w", err)
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("scan path: %w", err)
		}
		paths = append(paths, p)
	}
	return paths, rows.Err()
}

// RemoveFile 删除指定文件的所有索引条目（含向量）
func RemoveFile(directory, filePath string) error {
	cdb, err := getOrCreateDB(directory)
	if err != nil {
		return fmt.Errorf("get db: %w", err)
	}
	cdb.mu.Lock()
	defer cdb.mu.Unlock()
	if err := cdb.ensureDBOpen(); err != nil {
		return err
	}
	tx, err := cdb.db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()
	// 获取待删除 ID
	rows, err := tx.Query("SELECT id FROM codebase_items WHERE file_path=?", filePath)
	if err != nil {
		return fmt.Errorf("query ids: %w", err)
	}
	if rows.Err() != nil {
		return fmt.Errorf("query orphan ids: %w", rows.Err())
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("scan id: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	// 删除向量
	for _, id := range ids {
		if _, err := tx.Exec("DELETE FROM codebase_vec WHERE id=?", id); err != nil {
			return fmt.Errorf("delete vec id=%d: %w", id, err)
		}
	}
	// 删除条目
	if _, err := tx.Exec("DELETE FROM codebase_items WHERE file_path=?", filePath); err != nil {
		return fmt.Errorf("delete items: %w", err)
	}
	return tx.Commit()
}

// CleanSymbols symbol=""（整个文件）的记录不会被删除；同时清理对应的 vec0 向量
func CleanSymbols(directory, filePath string, activeSymbols []string) error {
	cdb, err := getOrCreateDB(directory)
	if err != nil {
		return err
	}

	cdb.mu.Lock()
	defer cdb.mu.Unlock()

	if err := cdb.ensureDBOpen(); err != nil {
		return err
	}

	tx, err := cdb.db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	var idsToDelete []int64
	n := len(activeSymbols)
	if n == 0 {
		// 无活跃符号，删除所有非空符号的记录
		rows, err := tx.Query(
			"SELECT id FROM codebase_items WHERE file_path=? AND symbol!=''",
			filePath,
		)
		if err != nil {
			return fmt.Errorf("query orphan ids: %w", err)
		}
		if rows.Err() != nil {
			return fmt.Errorf("query orphan ids: %w", rows.Err())
		}
		for rows.Next() {
			var id int64
			rows.Scan(&id)
			idsToDelete = append(idsToDelete, id)
		}
		rows.Close()

		if _, err := tx.Exec(
			"DELETE FROM codebase_items WHERE file_path=? AND symbol!=''",
			filePath,
		); err != nil {
			return fmt.Errorf("delete orphan items: %w", err)
		}
	} else {
		// 构建 IN 占位符。符号数量来自代码库扫描，属不可信输入：
		// 不做基于 n 的容量预分配（make([]string, n) / make([]any, 0, n+1) 的
		// 大小计算在 n 极大时可能溢出，CodeQL: allocation size overflow），
		// 改用 strings.Builder 动态拼接 + append 自动扩容，无算术运算。
		var inClause strings.Builder
		args := []any{filePath}
		for i, s := range activeSymbols {
			if i > 0 {
				inClause.WriteByte(',')
			}
			inClause.WriteByte('?')
			args = append(args, s)
		}

		// 先查需要删除的 ID
		query := fmt.Sprintf(
			"SELECT id FROM codebase_items WHERE file_path=? AND symbol!='' AND symbol NOT IN (%s)",
			inClause.String(),
		)
		rows, err := tx.Query(query, args...)
		if err != nil {
			return fmt.Errorf("query orphan ids: %w", err)
		}
		if rows.Err() != nil {
			return fmt.Errorf("query orphan ids: %w", rows.Err())
		}
		for rows.Next() {
			var id int64
			rows.Scan(&id)
			idsToDelete = append(idsToDelete, id)
		}
		rows.Close()

		// 删除 orphan items
		delQuery := fmt.Sprintf(
			"DELETE FROM codebase_items WHERE file_path=? AND symbol!='' AND symbol NOT IN (%s)",
			inClause.String(),
		)
		if _, err := tx.Exec(delQuery, args...); err != nil {
			return fmt.Errorf("delete orphan items: %w", err)
		}
	}

	// 清理 vec0 中的对应向量
	for _, id := range idsToDelete {
		if _, err := tx.Exec("DELETE FROM codebase_vec WHERE id=?", id); err != nil {
			// vec0 delete 可能因记录不存在而影响 0 行，忽略错误
			cdb.logger.Warn("clean vec0 id=%d: %v", id, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	if n := len(idsToDelete); n > 0 {
		cdb.logger.Info("clean %s: removed %d orphaned symbols", filePath, n)
	}
	return nil
}

// ---------------------------------------------------------------------------
// 内部函数
// ---------------------------------------------------------------------------

// getOrCreateDB 获取或创建指定目录的 CodebaseDB 实例
func getOrCreateDB(directory string) (*DB, error) {
	VecDBsLock.Lock()
	if cdb, ok := VecDBs[directory]; ok {
		VecDBsLock.Unlock()
		return cdb, nil
	}
	VecDBsLock.Unlock()

	if embedModelCfg == nil {
		// 无 embedding 模型时降级为 BM25-only 模式：Initialize() 失败不再中止。
		// 后续索引只做内容入库（codebase_items + FTS，供 BM25 检索），跳过向量嵌入。
		_ = Initialize()
	}

	var (
		modelName, modelID, providerURL, providerKey string
		dim                                          int
	)
	if embedModelCfg != nil {
		modelName = embedModelCfg.ModelName
		modelID = embedModelCfg.ModelID
		providerURL = embedModelCfg.ProviderURL
		providerKey = embedModelCfg.ProviderKey
		dim = embedDim
	}
	if dim <= 0 {
		dim = DefaultDim
	}

	cdb := &DB{
		directory:   directory,
		modelName:   modelName,
		modelID:     modelID,
		dimension:   dim,
		providerURL: providerURL,
		providerKey: providerKey,
		queue:       NewQueueManager(),
		logger:      log.New(fmt.Sprintf("codebase:%s", filepath.Base(directory))),
	}

	// 如果单模型没有设置 URL/Key，使用全局默认
	cfg := config.For(directory)
	if cdb.providerURL == "" {
		cdb.providerURL = cfg.Model.ProviderURL
	}
	if cdb.providerKey == "" {
		cdb.providerKey = cfg.Model.ProviderKey
	}

	if err := cdb.openDB(); err != nil {
		return nil, fmt.Errorf("open db for %s: %w", directory, err)
	}
	if err := cdb.ensureSchema(); err != nil {
		cdb.db.Close()
		return nil, fmt.Errorf("schema for %s: %w", directory, err)
	}
	// 缓存 codebase_vec 实际建表维度：配置/meta 与物理表不一致时，
	// 向量维度校验以物理表为准（见 expectedDim）。
	cdb.syncVecDimension()
	cdb.startWorker()

	VecDBsLock.Lock()
	// 双重检查：并发创建期间可能有另一个实例已写入，此时关闭新创建的并复用已有的，
	// 避免同一目录泄露两个数据库连接和 worker。
	if existing, ok := VecDBs[directory]; ok {
		VecDBsLock.Unlock()
		cdb.stopWorker()
		cdb.mu.Lock()
		if cdb.db != nil {
			_ = cdb.db.Close()
		}
		cdb.mu.Unlock()
		cdb.logger.Info("reusing existing codebase db for %s (concurrent creation)", directory)
		return existing, nil
	}
	VecDBs[directory] = cdb
	VecDBsLock.Unlock()

	cdb.logger.Info("codebase db created: dim=%d model=%s", cdb.dimension, cdb.modelName)
	return cdb, nil
}

// CloseDirectory 关闭指定目录的 CodebaseDB（停止 worker 并关闭数据库连接）。
// 导出供 server/actions 测试等外部调用：loadSession 的异步索引 goroutine 会打开
// codebase.sqlite 且连接常驻，Windows 上 TempDir 清理时无法删除被占用文件，
// 需在删除前显式关闭。
func CloseDirectory(directory string) error {
	return closeDirectory(directory)
}

// closeDirectory 关闭指定目录的 CodebaseDB
func closeDirectory(directory string) error {
	VecDBsLock.Lock()
	cdb, ok := VecDBs[directory]
	if !ok {
		VecDBsLock.Unlock()
		return nil
	}
	delete(VecDBs, directory)
	VecDBsLock.Unlock()

	cdb.stopWorker()

	cdb.mu.Lock()
	defer cdb.mu.Unlock()

	if cdb.db != nil {
		return cdb.db.Close()
	}
	return nil
}

// openDB 打开目录对应的 .alkaid0/codebase.sqlite
func (cdb *DB) openDB() error {
	dbPath := filepath.Join(cdb.directory, ".alkaid0", "codebase.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err != nil {
		return fmt.Errorf("create db dir: %w", err)
	}

	// temp_store=FILE 走 DSN 而不是 Exec：它是 per-connection 属性，
	// 连接闲置回收（ConnMaxIdleTime 到期）后新建的连接会退回默认值。
	// 统一写到磁盘也避免向量检索/BM25 排序的大临时数据常驻内存。
	dsn := dbPath + "?_pragma=" + url.QueryEscape("temp_store(FILE)")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("sql open: %w", err)
	}

	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(5 * time.Minute)

	// 验证连接
	if err := db.Ping(); err != nil {
		db.Close()
		return fmt.Errorf("db ping: %w", err)
	}

	// 开启 WAL 模式
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		db.Close()
		return fmt.Errorf("pragma wal: %w", err)
	}

	// WAL 模式下用 NORMAL 同步级别：避免每条写入都 fsync 磁盘（FULL 下单条
	// INSERT 可达 75ms，批量索引进度被拖慢百倍）。NORMAL 在崩溃时最多丢失
	// 最近提交的事务，库文件不会损坏，索引数据可由 /index 重建，安全可接受。
	if _, err := db.Exec("PRAGMA synchronous=NORMAL"); err != nil {
		db.Close()
		return fmt.Errorf("pragma synchronous: %w", err)
	}

	cdb.db = db
	return nil
}

// ensureDBOpen 确保数据库连接可用，在持有 mu 锁时调用
func (cdb *DB) ensureDBOpen() error {
	if cdb.db != nil {
		return nil
	}
	return cdb.openDB()
}

// ensureSchema 创建或迁移数据库 schema
func (cdb *DB) ensureSchema() error {
	// 检查 meta 表是否存在
	var tableName string
	err := cdb.db.QueryRow(
		"SELECT name FROM sqlite_master WHERE type='table' AND name='codebase_meta'",
	).Scan(&tableName)

	if err == sql.ErrNoRows {
		// 新数据库，创建所有表
		return cdb.createTables()
	}
	if err != nil {
		return fmt.Errorf("check meta table: %w", err)
	}

	// 读取已存储的 model_name 和 dimension
	storedModelName, _ := readMeta(cdb.db, "model_name")
	storedDimStr, _ := readMeta(cdb.db, "dimension")

	if storedModelName == "" && storedDimStr == "" {
		// meta 表存在但无数据（非正常情况），重建
		return cdb.createTables()
	}

	storedDim, _ := strconv.Atoi(storedDimStr)

	if storedModelName != cdb.modelName || storedDim != cdb.dimension {
		cdb.logger.Info("schema changed: model %s/%d -> %s/%d, rebuilding",
			storedModelName, storedDim, cdb.modelName, cdb.dimension)
		if err := cdb.dropTables(); err != nil {
			return err
		}
		return cdb.createTables()
	}

	// 检查并迁移 FTS5 表（兼容已有数据库文件）
	if err := cdb.ensureFTSSchema(); err != nil {
		return err
	}
	// 历史索引表（独立于代码表）与旧 chathistory 条目清理。
	if err := cdb.ensureHistorySchema(); err != nil {
		return err
	}
	return cdb.removeLegacyChatHistory()
}

// vecDimRe 匹配 vec0 建表语句中的 float[N] 维度声明
var vecDimRe = regexp.MustCompile(`float\s*\[\s*(\d+)\s*\]`)

// syncVecDimension 读取 codebase_vec 虚拟表实际声明的维度并缓存到 cdb.vecDim。
// 维度校验以物理表为准，避免配置/meta 与实际建表结果不一致时把错误维度的向量写进 vec0。
func (cdb *DB) syncVecDimension() {
	var ddl string
	if err := cdb.db.QueryRow(
		"SELECT sql FROM sqlite_master WHERE type='table' AND name='codebase_vec'",
	).Scan(&ddl); err != nil {
		return
	}
	m := vecDimRe.FindStringSubmatch(ddl)
	if len(m) < 2 {
		return
	}
	dim, err := strconv.Atoi(m[1])
	if err != nil || dim <= 0 {
		return
	}
	cdb.vecDim = dim
	if dim != cdb.dimension {
		cdb.logger.Warn("vec table dimension=%d != configured dimension=%d; 以实际表维度为准", dim, cdb.dimension)
	}
}

// createTables 创建所有表和 FTS 触发器
func (cdb *DB) createTables() error {
	// vec0 虚拟表（维度在 DDL 中固定）
	vecSQL := fmt.Sprintf(
		`CREATE VIRTUAL TABLE IF NOT EXISTS codebase_vec USING vec0(
			id INTEGER PRIMARY KEY,
			embedding float[%d]
		)`, cdb.dimension)
	if _, err := cdb.db.Exec(vecSQL); err != nil {
		return fmt.Errorf("create vec table: %w", err)
	}

	// items 表
	if _, err := cdb.db.Exec(`
		CREATE TABLE IF NOT EXISTS codebase_items(
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			file_path TEXT NOT NULL,
			symbol TEXT NOT NULL DEFAULT '',
			tags TEXT DEFAULT '',
			full_content TEXT NOT NULL,
			embed_text TEXT NOT NULL,
			embed_hash TEXT NOT NULL DEFAULT '',
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(file_path, symbol)
		)
	`); err != nil {
		return fmt.Errorf("create items table: %w", err)
	}

	// FTS5 全文搜索表（BM25 关键词检索）
	ftsSQL := `CREATE VIRTUAL TABLE IF NOT EXISTS codebase_fts USING fts5(
		symbol,
		tags,
		embed_text,
		content='codebase_items',
		content_rowid='id',
		tokenize='unicode61 remove_diacritics 2'
	)`
	if _, err := cdb.db.Exec(ftsSQL); err != nil {
		return fmt.Errorf("create fts5 table: %w", err)
	}

	// FTS5 内容同步触发器
	if _, err := cdb.db.Exec(`
		CREATE TRIGGER IF NOT EXISTS codebase_items_ai AFTER INSERT ON codebase_items BEGIN
			INSERT INTO codebase_fts(rowid, symbol, tags, embed_text)
			VALUES (new.id, new.symbol, new.tags, new.embed_text);
		END
	`); err != nil {
		return fmt.Errorf("create fts insert trigger: %w", err)
	}
	if _, err := cdb.db.Exec(`
		CREATE TRIGGER IF NOT EXISTS codebase_items_ad AFTER DELETE ON codebase_items BEGIN
			INSERT INTO codebase_fts(codebase_fts, rowid, symbol, tags, embed_text)
			VALUES ('delete', old.id, old.symbol, old.tags, old.embed_text);
		END
	`); err != nil {
		return fmt.Errorf("create fts delete trigger: %w", err)
	}
	if _, err := cdb.db.Exec(`
		CREATE TRIGGER IF NOT EXISTS codebase_items_au AFTER UPDATE ON codebase_items BEGIN
			INSERT INTO codebase_fts(codebase_fts, rowid, symbol, tags, embed_text)
			VALUES ('delete', old.id, old.symbol, old.tags, old.embed_text);
			INSERT INTO codebase_fts(rowid, symbol, tags, embed_text)
			VALUES (new.id, new.symbol, new.tags, new.embed_text);
		END
	`); err != nil {
		return fmt.Errorf("create fts update trigger: %w", err)
	}

	// meta 表
	if _, err := cdb.db.Exec(`
		CREATE TABLE IF NOT EXISTS codebase_meta(
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)
	`); err != nil {
		return fmt.Errorf("create meta table: %w", err)
	}

	// 写入当前配置
	if err := writeMeta(cdb.db, "model_name", cdb.modelName); err != nil {
		return err
	}
	if err := writeMeta(cdb.db, "model_id", cdb.modelID); err != nil {
		return err
	}
	if err := writeMeta(cdb.db, "dimension", strconv.Itoa(cdb.dimension)); err != nil {
		return err
	}

	// 历史索引与代码索引同库但独立建表。
	return cdb.ensureHistorySchema()
}

// dropTables 删除 vec0、FTS5、items 与会话历史表（保留 meta 表用于校验）
func (cdb *DB) dropTables() error {
	drops := []struct {
		name string
		sql  string
	}{
		{"codebase_fts", "DROP TABLE IF EXISTS codebase_fts"},
		{"codebase_vec", "DROP TABLE IF EXISTS codebase_vec"},
		{"codebase_items", "DROP TABLE IF EXISTS codebase_items"},
		{"codebase_history_fts", "DROP TABLE IF EXISTS codebase_history_fts"},
		{"codebase_history_vec", "DROP TABLE IF EXISTS codebase_history_vec"},
		{"codebase_history", "DROP TABLE IF EXISTS codebase_history"},
	}
	for _, d := range drops {
		if _, err := cdb.db.Exec(d.sql); err != nil {
			return fmt.Errorf("drop %s: %w", d.name, err)
		}
	}
	return nil
}

// ensureFTSSchema 检查 FTS5 表是否存在，不存在则创建并重建索引（迁移路径）
func (cdb *DB) ensureFTSSchema() error {
	// 检查 FTS 表是否已存在
	var tableName string
	err := cdb.db.QueryRow(
		"SELECT name FROM sqlite_master WHERE type='table' AND name='codebase_fts'",
	).Scan(&tableName)
	if err == nil {
		return nil // 已存在
	}
	if err != sql.ErrNoRows {
		return fmt.Errorf("check fts table: %w", err)
	}

	cdb.logger.Info("migrating: creating FTS5 table and rebuilding index")

	// 创建 FTS5 虚拟表
	ftsSQL := `CREATE VIRTUAL TABLE IF NOT EXISTS codebase_fts USING fts5(
		symbol,
		tags,
		embed_text,
		content='codebase_items',
		content_rowid='id',
		tokenize='unicode61 remove_diacritics 2'
	)`
	if _, err := cdb.db.Exec(ftsSQL); err != nil {
		return fmt.Errorf("create fts5 table: %w", err)
	}

	// 创建同步触发器
	if _, err := cdb.db.Exec(`
		CREATE TRIGGER IF NOT EXISTS codebase_items_ai AFTER INSERT ON codebase_items BEGIN
			INSERT INTO codebase_fts(rowid, symbol, tags, embed_text)
			VALUES (new.id, new.symbol, new.tags, new.embed_text);
		END
	`); err != nil {
		return fmt.Errorf("create fts insert trigger: %w", err)
	}
	if _, err := cdb.db.Exec(`
		CREATE TRIGGER IF NOT EXISTS codebase_items_ad AFTER DELETE ON codebase_items BEGIN
			INSERT INTO codebase_fts(codebase_fts, rowid, symbol, tags, embed_text)
			VALUES ('delete', old.id, old.symbol, old.tags, old.embed_text);
		END
	`); err != nil {
		return fmt.Errorf("create fts delete trigger: %w", err)
	}
	if _, err := cdb.db.Exec(`
		CREATE TRIGGER IF NOT EXISTS codebase_items_au AFTER UPDATE ON codebase_items BEGIN
			INSERT INTO codebase_fts(codebase_fts, rowid, symbol, tags, embed_text)
			VALUES ('delete', old.id, old.symbol, old.tags, old.embed_text);
			INSERT INTO codebase_fts(rowid, symbol, tags, embed_text)
			VALUES (new.id, new.symbol, new.tags, new.embed_text);
		END
	`); err != nil {
		return fmt.Errorf("create fts update trigger: %w", err)
	}

	// 重建 FTS 索引（适用于已有数据的数据库）
	if _, err := cdb.db.Exec("INSERT INTO codebase_fts(codebase_fts) VALUES('rebuild')"); err != nil {
		return fmt.Errorf("rebuild fts index: %w", err)
	}

	cdb.logger.Info("FTS5 table created and index rebuilt")
	return nil
}

// readMeta 从 codebase_meta 读取值
func readMeta(db *sql.DB, key string) (string, error) {
	var value string
	err := db.QueryRow("SELECT value FROM codebase_meta WHERE key=?", key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return value, err
}

// writeMeta 写入 or 更新 codebase_meta
func writeMeta(db *sql.DB, key, value string) error {
	_, err := db.Exec(
		"INSERT OR REPLACE INTO codebase_meta (key, value) VALUES (?, ?)",
		key, value,
	)
	return err
}
