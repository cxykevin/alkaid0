// Package log 日志模块
package log

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/cxykevin/alkaid0/internal/configutil"
)

var globalLogLevel = 1

const defaultLogDir = "~/.config/alkaid0"
const envLogName = "ALKAID0_LOG_PATH"

// logFilePattern 本程序生成的日志文件名：log-YYYYMMDD-HHMMSS[-N].log
const logFilePattern = `^log-?[0-9]{8}-[0-9]{6}(-[0-9]+)?\.log$`

// legacyLogFilePattern 旧版产物也纳入回收：固定名 log.log（历史 installer 默认值）
// 与撞名后缀 log-<n>.log。它们不会被新命名规则匹配，若不显式回收会永久占着目录，
// 并且可能把 O_EXCL 的候选名耗尽，导致日志初始化失败。
const legacyLogFilePattern = `^(log\.log|log-[0-9]+\.log)$`

const maxLogFiles = 10

var logPath string

var logFileNamePattern = regexp.MustCompile(logFilePattern)
var legacyLogFileNamePattern = regexp.MustCompile(legacyLogFilePattern)

// logFileNameAt 返回时间戳日志文件名。
func logFileNameAt(now time.Time) string {
	return "log-" + now.Format("20060102-150405") + ".log"
}

func defaultLogPathAt(now time.Time) string {
	return filepath.Join(defaultLogDir, logFileNameAt(now))
}

// timestampedLogPath 把 ALKAID0_LOG_PATH 归一化成带时间戳的日志文件路径。
//
// 配置值既可以是目录（/var/log/alkaid0），也可以是具体文件名（历史 installer
// 写的是 /var/log/alkaid0/log.log）；两种情况都只取其所在目录，实际文件名固定
// 为 log-YYYYMMDD-HHMMSS.log。这样占位/固定名不会再与旧文件撞名，日志清理也能
// 统一按目录进行。
func timestampedLogPath(configured string, now time.Time) string {
	expanded := configutil.ExpandPath(configured)
	if info, err := os.Stat(expanded); err == nil && info.IsDir() {
		return filepath.Join(expanded, logFileNameAt(now))
	}
	// 目录尚不存在（首次启动）时没有扩展名、或以分隔符结尾 → 仍按目录处理。
	if filepath.Ext(expanded) == "" || strings.HasSuffix(configured, "/") ||
		strings.HasSuffix(configured, string(filepath.Separator)) {
		return filepath.Join(expanded, logFileNameAt(now))
	}
	return filepath.Join(filepath.Dir(expanded), logFileNameAt(now))
}

// Path 返回当前日志文件路径；日志尚未初始化时返回默认路径模板所在目录之外的空串。
// 只用于展示/诊断，不改变日志行为。
func Path() string {
	if logPath == "" {
		return ""
	}
	return configutil.ExpandPath(logPath)
}

// Dir 返回日志文件所在目录。
// 日志未初始化时返回默认日志目录（~/.config/alkaid0）。沙盒用它把日志目录设为
// 不可读写，避免沙箱内进程读到日志里的密钥/请求内容或篡改日志。
func Dir() string {
	if logPath != "" {
		return filepath.Dir(configutil.ExpandPath(logPath))
	}
	return configutil.ExpandPath(defaultLogDir)
}

// openLogFile 以独占方式创建日志文件。
//
// 日志文件名精确到秒（log-YYYYMMDD-HHMMSS.log）。此前用 O_TRUNC 打开：
// 同一秒内启动的第二个进程会把第一个进程刚写入的日志清空（多进程部署下丢日志）。
// 改为 O_EXCL 独占创建，重名时追加 -<n> 后缀（该后缀仍被 logFilePattern 匹配，
// 不会逃过 maxLogFiles 清理）。
func openLogFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		return file, nil
	}
	if !errors.Is(err, fs.ErrExist) {
		return nil, err
	}

	ext := filepath.Ext(path)
	base := strings.TrimSuffix(path, ext)
	for i := 1; i <= 100; i++ {
		candidate := fmt.Sprintf("%s-%d%s", base, i, ext)
		file, err = os.OpenFile(candidate, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			return file, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("log file %s already exists (tried 100 numbered suffixes)", path)
}

type storedLogFile struct {
	name string
	path string
	mod  time.Time
}

// isManagedLogName 是否是本程序生成的日志文件（含旧版遗留命名）。
func isManagedLogName(name string) bool {
	return logFileNamePattern.MatchString(name) || legacyLogFileNamePattern.MatchString(name)
}

// cleanupLogFiles 只保留 maxLogFiles 个最新日志，其余删除。
//
// 无论日志路径来自默认值还是显式 ALKAID0_LOG_PATH，都会执行清理：显式路径
// （如 installer 默认的 /var/log/alkaid0/log.log）以前不参与清理，目录里的
// 老文件会一直堆着，最终占满 O_EXCL 的候选名让日志初始化失败。
// currentPath 是本次刚打开的文件，始终保留；其余按 mtime 由旧到新淘汰。
func cleanupLogFiles(dir, currentPath string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}

	files := make([]storedLogFile, 0, len(entries))
	for _, entry := range entries {
		if !isManagedLogName(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		files = append(files, storedLogFile{
			name: entry.Name(),
			path: filepath.Join(dir, entry.Name()),
			mod:  info.ModTime(),
		})
	}

	// 由旧到新排序；mtime 相同的（同一秒）按文件名兜底，保证结果稳定。
	sort.Slice(files, func(i, j int) bool {
		if files[i].mod.Equal(files[j].mod) {
			return files[i].name < files[j].name
		}
		return files[i].mod.Before(files[j].mod)
	})

	keep := make(map[string]bool, maxLogFiles)
	keepCount := 0
	if currentPath != "" {
		keep[filepath.Clean(currentPath)] = true
		keepCount = 1
	}
	for i := len(files) - 1; i >= 0 && keepCount < maxLogFiles; i-- {
		clean := filepath.Clean(files[i].path)
		if keep[clean] {
			continue
		}
		keep[clean] = true
		keepCount++
	}

	var firstErr error
	for _, file := range files {
		if keep[filepath.Clean(file.path)] {
			continue
		}
		if err := os.Remove(file.path); err != nil && !os.IsNotExist(err) {
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// Logger 日志对象
var Logger *log.Logger

var loggerInited atomic.Bool

// 异步日志相关
type logMessage struct {
	level      string
	moduleName string
	message    string
}

var logChannel chan logMessage
var logWaitGroup sync.WaitGroup
var logFlushMutex sync.Mutex
var droppedLogCount atomic.Uint64
var isShutdown atomic.Uint32

// var logLck sync.Mutex

// syncOnly 为 true 时表示日志初始化失败、已降级为直写 stderr 的同步模式。
// 此时 logChannel 为 nil，必须绕开异步通道，否则每条日志都会走 select-default
// 变成 "log channel full" 警告，真实内容全部丢失。
var syncOnly atomic.Bool

var loadMu sync.Mutex

// Load 加载配置文件。使用互斥锁保证并发安全，首次调用执行实际初始化。
func Load() {
	loadMu.Lock()
	if loggerInited.Load() {
		loadMu.Unlock()
		return
	}

	if v := os.Getenv("ALKAID0_LOG_LEVEL"); v != "" {
		switch v {
		case "debug":
			globalLogLevel = 0
		case "info":
			globalLogLevel = 1
		case "warn":
			globalLogLevel = 2
		case "error":
			globalLogLevel = 3
		}
	}
	// 读取环境变量。显式路径只取所在目录，文件名统一带时间戳：
	// 固定文件名（如 installer 默认的 /var/log/alkaid0/log.log）在 O_EXCL 下会与
	// 上一次启动的文件撞名，-1..-100 后缀也会被历史文件耗尽，最终静默降级到 stderr、
	// 日志全部丢失。统一成 log-<日期>-<时间>.log 后每次启动都是新文件。
	if path := os.Getenv(envLogName); path != "" {
		logPath = timestampedLogPath(path, time.Now())
	} else {
		logPath = defaultLogPathAt(time.Now())
	}

	// 展开用户目录路径
	expandedPath := configutil.ExpandPath(logPath)

	// 确保目录存在
	dir := filepath.Dir(expandedPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		// 目录创建失败：回退到 stderr，绝不 panic、绝不留下 nil Logger。
		// 必须置 syncOnly 并把 loggerInited 置位：否则后续每条日志都会因为
		// logChannel 为 nil 而走 select-default，被替换成无意义的
		// "log channel full" 警告，真实日志内容全部丢失。
		fmt.Fprintf(os.Stderr, "log: create log dir %s failed: %v (falling back to stderr)\n", dir, err)
		Logger = log.New(os.Stderr, "", log.LstdFlags)
		syncOnly.Store(true)
		loggerInited.Store(true)
		loadMu.Unlock()
		return
	}

	// 使用覆盖模式打开日志文件，确保同名启动日志从本次启动内容开始。
	file, err := openLogFile(expandedPath)
	if err != nil {
		// 打开失败时回退到 stderr，绝不 panic（理由同上）
		fmt.Fprintf(os.Stderr, "log: open %s failed: %v (falling back to stderr)\n", expandedPath, err)
		Logger = log.New(os.Stderr, "", log.LstdFlags)
		syncOnly.Store(true)
		loggerInited.Store(true)
		loadMu.Unlock()
		return
	}

	// 创建logger，输出到文件
	Logger = log.New(file, "", log.LstdFlags)

	// 无论默认路径还是显式路径，都只保留最近 maxLogFiles 个日志文件。
	if err := cleanupLogFiles(dir, expandedPath); err != nil {
		fmt.Fprintf(os.Stderr, "log cleanup failed: %v\n", err)
	}

	// 初始化异步日志channel
	// logChannel 的写和读分别由 logFlushMutex 保护：
	//   - 此处写时获取锁
	//   - log() 在发送前获取锁
	// 建立 happens-before 消除 race detector 的误报。
	ch := make(chan logMessage, 200) // 缓冲200条日志，静默时可大幅减少内存占用
	logFlushMutex.Lock()
	logChannel = ch
	logFlushMutex.Unlock()

	// 启动日志处理goroutine，传入本地变量避免 worker 直接读 package 变量（跑 -race 需要）
	go logWorker(ch)

	loggerInited.Store(true)
	loadMu.Unlock() // 先释放锁，避免 log.go:New→Load 的环形调用导致死锁

	sysObj := New("log")
	sysObj.Info("log inited")

	// logLck.Unlock()

}

// Tail 返回日志文件末尾最多 maxBytes 字节的内容。
// 日志未初始化、文件不存在或读取失败时返回空字符串，不 panic。
// 从完整行边界开始截取（避免从行中间/UTF-8 中间字节切开），
// 供 /feedback 等场景随反馈附带最近日志。
func Tail(maxBytes int) string {
	if maxBytes <= 0 || logPath == "" {
		return ""
	}
	expanded := configutil.ExpandPath(logPath)
	f, err := os.Open(expanded)
	if err != nil {
		return ""
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil || fi.Size() <= 0 {
		return ""
	}
	size := fi.Size()
	offset := max(size-int64(maxBytes), 0)
	buf := make([]byte, size-offset)
	if _, err := f.ReadAt(buf, offset); err != nil {
		return ""
	}
	if offset > 0 {
		// 跳到下一个完整行，避免从行中间/UTF-8 中间字节开始。
		if i := bytes.IndexByte(buf, '\n'); i >= 0 {
			buf = buf[i+1:]
		} else {
			// 无换行：剥离开头不完整的 UTF-8 序列。
			for len(buf) > 0 {
				r, size := utf8.DecodeRune(buf)
				if r != utf8.RuneError || size > 1 {
					break
				}
				buf = buf[1:]
			}
		}
	}
	return string(buf)
}

// DebugLevelEnabled 日志是否处于 debug 级别（ALKAID0_LOG_LEVEL=debug）。
// 供 debug 模式下禁用反馈等旁路功能。
func DebugLevelEnabled() bool {
	return globalLogLevel <= 0
}

// logWorker 异步日志处理 worker goroutine。
// 后台循环读取 logChannel，将日志逐条同步写入文件。
// 使用缓冲通道（容量 1000）解耦日志调用方和 I/O 写入方，
// 防止主程序在日志写入时阻塞。
// 通道关闭时 goroutine 自动退出。
func logWorker(ch chan logMessage) {
	for msg := range ch {
		str := fmt.Sprintf("[%s][%s] %s", msg.level, msg.moduleName, msg.message)
		Logger.Println(str)
		logWaitGroup.Done()
	}
}

// flushLogs 等待所有pending的日志写入完成
func flushLogs() {
	logFlushMutex.Lock()
	defer logFlushMutex.Unlock()
	logWaitGroup.Wait()
}

// Shutdown 关闭日志模块
func Shutdown() {
	if !loggerInited.Load() {
		return
	}
	isShutdown.Store(1)
	if syncOnly.Load() {
		// 降级模式下没有异步 worker，logChannel 为 nil，close 会 panic
		return
	}
	flushLogs()
	close(logChannel)
}

// LogsObj 日志对象
type LogsObj struct {
	moduleName string
}

// sanitizeAndEscape 对日志消息进行脱敏和转义处理。
// 先脱敏 API 密钥等敏感信息，再将多行内容转义为单行（\n→\\n 等），
// 保持日志文件格式整洁，便于后续 grep/awk 处理。
func sanitizeAndEscape(msg string, v ...any) string {
	str := fmt.Sprintf(msg, v...)
	// 自动脱敏 API 密钥等敏感信息，避免日志泄露
	str = SanitizeSensitiveInfo(str)
	// 转义特殊字符保持日志单行格式
	str = strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(
		str,
		"\\", "\\\\"),
		"\n", "\\n"),
		"\r", "\\r"),
		"\t", "\\t")
	return str
}

// log 核心日志写入方法。
// 设计要点：
//  1. 先脱敏（SanitizeSensitiveInfo）再写入，确保密钥等敏感信息不被记录
//  2. 将多行内容转义为单行（\n→\\n 等），保持日志文件格式整洁
//  3. 关闭阶段（isShutdown）降级为同步写入，避免通道关闭后 panic
//  4. 正常运行时使用有缓冲通道异步写入，select-default 在通道满时丢弃日志
//     防止高频日志拖慢主程序
func (l *LogsObj) log(level string, msg string, v ...any) {
	if syncOnly.Load() {
		// 初始化失败已降级为直写 stderr：没有异步通道可投递
		l.logSync(level, msg, v...)
		return
	}

	str := sanitizeAndEscape(msg, v...)

	// 在 logFlushMutex 保护下检查 isShutdown。
	// 防止 Shutdown 在 isShutdown 检查和 logWaitGroup.Add(1) 之间关闭通道导致 panic。
	// 详见 Shutdown() 中对 flushLogs 的调用顺序说明。
	logFlushMutex.Lock()
	if isShutdown.Load() == 1 {
		logFlushMutex.Unlock()
		l.logSync(level, "%s", str)
		return
	}
	logWaitGroup.Add(1)
	logFlushMutex.Unlock()

	select {
	case logChannel <- logMessage{
		level:      level,
		moduleName: l.moduleName,
		message:    str,
	}:
	default:
		// 通道已满时丢弃日志并计数，防止日志阻塞主程序
		// 同时同步回写一条 WARN 日志作为预警
		logWaitGroup.Done()
		droppedLogCount.Add(1)
		l.logSync("WARN", "log channel full, drop log (total dropped: %d)", droppedLogCount.Load())
	}
}

// logSync 同步日志写入方法，绕开异步通道直接写入日志文件。
// 在关闭阶段（isShutdown）或通道满载时作为 fallback 使用。
// 同步写入虽会阻塞，但能保证日志不丢失。
func (l *LogsObj) logSync(level string, msg string, v ...any) {
	str := sanitizeAndEscape(msg, v...)

	// 同步写入日志
	Logger.Printf("[%s][%s] %s", level, l.moduleName, str)
}

// Info 打印日志
func (l *LogsObj) Info(msg string, v ...any) {
	if globalLogLevel <= 1 {
		l.log("INFO", msg, v...)
	}
}

// Warn 打印警告
func (l *LogsObj) Warn(msg string, v ...any) {
	if globalLogLevel <= 2 {
		l.log("WARN", msg, v...)
	}
}

// Error 打印错误 - 强制同步写入
func (l *LogsObj) Error(msg string, v ...any) {
	if globalLogLevel <= 3 {
		// 先flush所有pending的日志
		flushLogs()
		// 然后同步写入error日志
		l.logSync("ERROR", msg, v...)
	}
}

// Debug 打印调试
func (l *LogsObj) Debug(msg string, v ...any) {
	if globalLogLevel <= 0 {
		l.log("DEBUG", msg, v...)
	}
}

// New 创建日志对象
func New(moduleName string) *LogsObj {
	// logLck.Lock()
	// logLck.Unlock()
	if !loggerInited.Load() {
		Load()
	}
	return &LogsObj{moduleName: moduleName}
}
