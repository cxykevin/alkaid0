package log

import (
	"bytes"
	"fmt"
	stdlog "log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cxykevin/alkaid0/internal/configutil"
)

// tempLogDir 返回一个不参与测试清理的日志目录。
// 日志文件句柄随进程存活（没有 Close API），Windows 上 t.TempDir() 的
// RemoveAll 会因为文件仍被占用而失败，因此改用 MkdirTemp 并留给系统临时目录回收。
func tempLogDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "alkaid0-log-test-*")
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestExpandPath(t *testing.T) {
	home, _ := os.UserHomeDir()
	tests := []struct {
		input    string
		expected string
	}{
		{"~/test", home + "/test"},
		{"/tmp/test", "/tmp/test"},
	}

	for _, tt := range tests {
		got := configutil.ExpandPath(tt.input)
		if got != filepath.Clean(tt.expected) {
			t.Errorf("ExpandPath(%q) = %q; want %q", tt.input, got, tt.expected)
		}
	}
}

func TestDefaultLogPathAt(t *testing.T) {
	now := time.Date(2026, time.August, 18, 14, 30, 15, 0, time.Local)
	got := defaultLogPathAt(now)
	want := filepath.Join(defaultLogDir, "log-20260818-143015.log")
	if got != want {
		t.Fatalf("defaultLogPathAt() = %q, want %q", got, want)
	}
}

func TestLogFileNamePattern(t *testing.T) {
	matched := []string{
		"log-20261212-201052.log",
		"log-20261212-201052-3.log",
		"log20260818-143015.log", // 旧版格式仍由新规则接管
	}
	for _, name := range matched {
		if !logFileNamePattern.MatchString(name) {
			t.Errorf("expected %q to match %s", name, logFilePattern)
		}
	}
	for _, name := range []string{"log.log", "log-7.log", "other.log", "log-20261212-201052.txt"} {
		if logFileNamePattern.MatchString(name) {
			t.Errorf("expected %q not to match %s", name, logFilePattern)
		}
	}
	for _, name := range []string{"log-20261212-201052.log", "log.log", "log-7.log", "log20260818-143015.log"} {
		if !isManagedLogName(name) {
			t.Errorf("expected %q to be managed (reclaimable)", name)
		}
	}
	for _, name := range []string{"other.log", "log-20261212-201052.txt"} {
		if isManagedLogName(name) {
			t.Errorf("expected %q not to be managed", name)
		}
	}
}

func TestTimestampedLogPath(t *testing.T) {
	now := time.Date(2026, time.August, 18, 14, 30, 15, 0, time.Local)
	dir := t.TempDir()
	want := filepath.Join(dir, "log-20260818-143015.log")

	// 已存在的目录：直接用目录 + 时间戳文件名
	if got := timestampedLogPath(dir, now); got != want {
		t.Errorf("dir: got %q, want %q", got, want)
	}
	// 历史 installer 的固定文件名（log.log）也只取其所在目录
	if got := timestampedLogPath(filepath.Join(dir, "log.log"), now); got != want {
		t.Errorf("file: got %q, want %q", got, want)
	}
	// 尚不存在的目录（无扩展名）按目录处理
	missing := filepath.Join(dir, "logs")
	wantMissing := filepath.Join(missing, "log-20260818-143015.log")
	if got := timestampedLogPath(missing, now); got != wantMissing {
		t.Errorf("missing dir: got %q, want %q", got, wantMissing)
	}
}

func TestCleanupLogFilesKeepsNewestTenWithLegacyNames(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, time.August, 18, 12, 0, 0, 0, time.Local)

	write := func(name string, mod time.Time) {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
	}

	for i := range 8 {
		write(fmt.Sprintf("log-20260818-1200%02d.log", i), base.Add(time.Duration(i)*time.Minute))
	}
	write("log.log", base.Add(-3*time.Minute))
	write("log-7.log", base.Add(-2*time.Minute))
	write("log20260818-115959.log", base.Add(-time.Minute))
	current := filepath.Join(dir, "log-20260818-120100.log")
	write(filepath.Base(current), base.Add(2*time.Hour))

	if err := cleanupLogFiles(dir, current); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	managed := 0
	names := map[string]bool{}
	for _, e := range entries {
		if isManagedLogName(e.Name()) {
			managed++
			names[e.Name()] = true
		}
	}
	if managed != maxLogFiles {
		t.Errorf("managed logs = %d, want %d", managed, maxLogFiles)
	}
	if !names[filepath.Base(current)] {
		t.Errorf("current log %q must be kept", current)
	}
	// 最旧的两个 legacy 文件应被淘汰。
	for _, name := range []string{"log.log", "log-7.log"} {
		if names[name] {
			t.Errorf("oldest legacy log %q should be removed", name)
		}
	}
}

func TestCleanupDefaultLogs(t *testing.T) {
	dir := t.TempDir()
	// 显式设置 mtime：Windows/macOS 的文件时间粒度与顺序和 Linux 不同，
	// 依赖"同一秒写入 → 同 mtime + 文件名兜底"会让淘汰结果在 CI 上不可复现。
	base := time.Date(2026, 8, 18, 14, 30, 0, 0, time.Local)
	writeWithTime := func(name string, mod time.Time) {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 12; i++ {
		writeWithTime(fmt.Sprintf("log20260818-1430%02d.log", i), base.Add(time.Duration(i)*time.Second))
	}
	writeWithTime("log.log", base.Add(-time.Minute))
	for _, name := range []string{"log20260818-143099.txt", "other.log"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	current := filepath.Join(dir, "log20260818-143001.log")
	if err := cleanupLogFiles(dir, current); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 12; i++ {
		name := fmt.Sprintf("log20260818-1430%02d.log", i)
		_, err := os.Stat(filepath.Join(dir, name))
		shouldExist := i == 1 || i >= 4
		if shouldExist && err != nil {
			t.Errorf("expected %s to remain: %v", name, err)
		}
		if !shouldExist && !os.IsNotExist(err) {
			t.Errorf("expected %s to be removed, err=%v", name, err)
		}
	}
	for _, name := range []string{"log20260818-143099.txt", "other.log"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("non-matching file %s should remain: %v", name, err)
		}
	}
	// log.log 属于历史遗留命名，必须被回收（它曾占着 O_EXCL 的固定名导致日志丢失）。
	if _, err := os.Stat(filepath.Join(dir, "log.log")); !os.IsNotExist(err) {
		t.Errorf("legacy log.log should be removed, err=%v", err)
	}
}

func TestOpenLogTruncatesExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "custom.log")
	if err := os.WriteFile(path, []byte("old content"), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 0 {
		t.Fatalf("truncated file has %d bytes, want 0", len(data))
	}
}

// TestLogger 测试初始化和基本日志功能。
func TestLogger(t *testing.T) {
	// 日志文件句柄随进程存活，不能放在 t.TempDir()（Windows 上 RemoveAll 会失败）。
	t.Setenv(envLogName, tempLogDir(t))

	Load()

	l := New("test-module")
	l.Info("test info message")
	l.Error("test error message")
	l.Debug("test debug message")
	l.Warn("test warn message")
}

// TestSanitizeSensitiveInfo_APIKeys 测试 API 密钥脱敏
func TestSanitizeSensitiveInfo_APIKeys(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "OpenAI API key",
			input:    "My key is sk-1234567890abcdef",
			expected: "My key is sk-***",
		},
		{
			name:     "Google API key",
			input:    "Using AIza1234567890abcdef for auth",
			expected: "Using AIza*** for auth",
		},
		{
			name:     "Claude API key",
			input:    "claude-1234567890abcdef is the key",
			expected: "claude-*** is the key",
		},
		{
			name:     "XAI API key",
			input:    "xai-1234567890abcdef",
			expected: "xai-***",
		},
		{
			name:     "HuggingFace token",
			input:    "hf_1234567890abcdef",
			expected: "hf_***",
		},
		{
			name:     "Groq API key",
			input:    "gsk_1234567890abcdef",
			expected: "gsk_***",
		},
		{
			name:     "Alkaid key",
			input:    "alk-1234567890abcdef",
			expected: "alk-***",
		},
		{
			name:     "Multiple keys",
			input:    "sk-abc123456789 and AIza987654321abc",
			expected: "sk-*** and AIza***",
		},
		{
			name:     "Empty string",
			input:    "",
			expected: "",
		},
		{
			name:     "No sensitive info",
			input:    "This is a normal message",
			expected: "This is a normal message",
		},
		{
			name:     "Short key (not matched)",
			input:    "sk-short",
			expected: "sk-short",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := SanitizeSensitiveInfo(tt.input)
			if got != tt.expected {
				t.Errorf("SanitizeSensitiveInfo(%q) = %q; want %q", tt.input, got, tt.expected)
			}
		})
	}
}

// TestSanitizeSensitiveInfo_URLs 测试 URL 脱敏
func TestSanitizeSensitiveInfo_URLs(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "HTTP URL with path",
			input:    "Visit http://example.com/api/v1",
			expected: "Visit http://***/api/v1",
		},
		{
			name:     "HTTPS URL with path",
			input:    "API at https://api.example.com/endpoint",
			expected: "API at https://***/endpoint",
		},
		{
			name:     "WWW URL",
			input:    "Check www.example.com for info",
			expected: "Check www.*** for info",
		},
		{
			name:     "URL without path",
			input:    "https://example.com",
			expected: "https://***",
		},
		{
			name:     "Multiple URLs",
			input:    "http://api1.com/v1 and https://api2.com/v2",
			expected: "http://***/v1 and https://***/v2",
		},
		{
			name:     "Mixed keys and URLs",
			input:    "Key sk-1234567890abc at https://api.example.com/v1",
			expected: "Key sk-*** at https://***/v1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := SanitizeSensitiveInfo(tt.input)
			if got != tt.expected {
				t.Errorf("SanitizeSensitiveInfo(%q) = %q; want %q", tt.input, got, tt.expected)
			}
		})
	}
}

// TestSanitizeSensitiveInfo_EdgeCases 测试边界情况
func TestSanitizeSensitiveInfo_EdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "Whitespace only",
			input:    "   ",
			expected: "",
		},
		{
			name:     "Key with trailing space",
			input:    "sk-1234567890abc ",
			expected: "sk-***",
		},
		{
			name:     "Key with leading space",
			input:    " sk-1234567890abc",
			expected: "sk-***",
		},
		{
			name:     "Very long key",
			input:    "sk-" + strings.Repeat("a", 100),
			expected: "sk-***",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := SanitizeSensitiveInfo(tt.input)
			if got != tt.expected {
				t.Errorf("SanitizeSensitiveInfo(%q) = %q; want %q", tt.input, got, tt.expected)
			}
		})
	}
}

// TestNew_WithoutInit 测试在未初始化时调用 New
func TestNew_WithoutInit(t *testing.T) {
	// 先关闭已有日志系统，确保旧 logWorker 退出后再重新初始化
	Shutdown()

	// 重置初始化标志
	loggerInited.Store(false)

	// 设置测试日志目录（文件名由程序按时间戳生成，不会写进工作区）
	t.Setenv(envLogName, tempLogDir(t))

	// 调用 New 应该自动初始化
	l := New("test-auto-init")

	if l == nil {
		t.Fatal("New() returned nil")
	}

	if l.moduleName != "test-auto-init" {
		t.Errorf("Expected module name 'test-auto-init', got '%s'", l.moduleName)
	}

	// 验证日志系统已初始化
	if !loggerInited.Load() {
		t.Error("Logger should be initialized after calling New()")
	}
}

// TestNew_AlreadyInited 测试在已初始化时调用 New
func TestNew_AlreadyInited(t *testing.T) {
	// 确保已初始化
	t.Setenv(envLogName, tempLogDir(t))
	Load()

	// 调用 New
	l := New("test-module-2")

	if l == nil {
		t.Fatal("New() returned nil")
	}

	if l.moduleName != "test-module-2" {
		t.Errorf("Expected module name 'test-module-2', got '%s'", l.moduleName)
	}
}

// TestSolvePanic_NoPanic 测试没有 panic 的情况
func TestSolvePanic_NoPanic(t *testing.T) {
	// 设置测试日志目录
	t.Setenv(envLogName, tempLogDir(t))

	// 在 defer 中调用 SolvePanic，但不触发 panic
	defer SolvePanic()

	// 正常执行，不应该有任何问题
	_ = 1 + 1
}

// // TestSolvePanic_WithPanic 测试有 panic 的情况
// // 注意：这个测试会导致进程退出，所以我们跳过它
// func TestSolvePanic_WithPanic(t *testing.T) {
// 	t.Skip("Skipping test that causes process exit")

// 	// 如果要测试，需要在子进程中运行
// 	// 这里只是展示如何使用 SolvePanic
// 	defer SolvePanic()
// 	panic("test panic")
// }

// TestTail 验证日志尾部读取：取最后 maxBytes、是原内容后缀、且超长时返回全部。
func TestTail(t *testing.T) {
	tmp := t.TempDir()
	p := filepath.Join(tmp, "log.log")
	var b strings.Builder
	for i := range 200 {
		b.WriteString(fmt.Sprintf("line %d: %s\n", i, strings.Repeat("x", 40)))
	}
	content := b.String()
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	old := logPath
	logPath = p
	defer func() { logPath = old }()

	// 小于整个文件 → 取尾部，且是原内容的后缀、不超 maxBytes
	got := Tail(512)
	if got == "" {
		t.Fatal("Tail returned empty")
	}
	if len(got) > 512 {
		t.Errorf("Tail length %d exceeds maxBytes 512", len(got))
	}
	if !strings.HasSuffix(content, got) {
		t.Error("Tail should be a suffix of the log file content")
	}

	// 大于整个文件 → 返回全部内容
	if full := Tail(1 << 20); full != content {
		t.Error("Tail with large maxBytes should return the entire file")
	}
}

// TestTailUninitialized 日志未初始化（logPath 为空）或 maxBytes<=0 时返回空。
func TestTailUninitialized(t *testing.T) {
	old := logPath
	logPath = ""
	defer func() { logPath = old }()

	if got := Tail(100); got != "" {
		t.Errorf("Tail should return empty when log not initialized, got %q", got)
	}
	if got := Tail(0); got != "" {
		t.Errorf("Tail with maxBytes<=0 should return empty, got %q", got)
	}
}

// TestDebugLevelEnabled 验证 debug 级别判断（0=debug，其余非 debug）。
func TestDebugLevelEnabled(t *testing.T) {
	old := globalLogLevel
	defer func() { globalLogLevel = old }()

	globalLogLevel = 0 // debug
	if !DebugLevelEnabled() {
		t.Error("DebugLevelEnabled should be true at debug level")
	}
	globalLogLevel = 1 // info
	if DebugLevelEnabled() {
		t.Error("DebugLevelEnabled should be false at info level")
	}
	globalLogLevel = 2 // warn
	if DebugLevelEnabled() {
		t.Error("DebugLevelEnabled should be false at warn level")
	}
}

// TestOpenLogFileDoesNotTruncateExisting 回归：同名日志文件已存在时不得截断。
//
// 旧实现用 O_CREATE|O_TRUNC 打开日志文件，而默认文件名只精确到秒：
// 同一秒内启动的第二个进程会把第一个进程刚写入的日志清空（多进程部署丢日志）。
func TestOpenLogFileDoesNotTruncateExisting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log20260101-000000.log")
	if err := os.WriteFile(path, []byte("first process log"), 0600); err != nil {
		t.Fatal(err)
	}

	f, err := openLogFile(path)
	if err != nil {
		t.Fatalf("openLogFile failed: %v", err)
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if filepath.Clean(name) == filepath.Clean(path) {
		t.Fatal("同名文件已存在时不应复用（会截断其它进程的日志）")
	}
	if !logFileNamePattern.MatchString(filepath.Base(name)) {
		t.Errorf("新文件名 %q 必须仍被清理规则匹配，否则不会被 maxLogFiles 回收", filepath.Base(name))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "first process log" {
		t.Errorf("已存在的日志被改写: %q", string(data))
	}
}

// TestSanitizeSensitiveInfo_BearerAndURLCredentials 回归：真实日志里
// "Bearer <token>"（中间有空格，token 无固定前缀）与 URL 查询参数中的凭据
// 此前原样落盘，会被 /feedback 一起上传。
func TestSanitizeSensitiveInfo_BearerAndURLCredentials(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "Bearer with space",
			input:    "Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9",
			expected: "Authorization: Bearer ***",
		},
		{
			name:     "lowercase bearer",
			input:    "authorization: bearer abcdefgh12345678",
			expected: "authorization: bearer ***",
		},
		{
			name:     "url query key",
			input:    "GET https://api.example.com/v1?key=abc123def456&x=1",
			expected: "GET https://***/v1?key=***&x=1",
		},
		{
			name:     "access token query",
			input:    "https://api.example.com/v1?access_token=zzzzzzzzzzzz",
			expected: "https://***/v1?access_token=***",
		},
		{
			name:     "plain prose untouched",
			input:    "basic authentication is required",
			expected: "basic authentication is required",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SanitizeSensitiveInfo(tt.input); got != tt.expected {
				t.Errorf("SanitizeSensitiveInfo(%q) = %q; want %q", tt.input, got, tt.expected)
			}
		})
	}
}

// TestLogFallbackKeepsMessages 回归：日志初始化失败降级到 stderr 后，
// 真实日志内容不能变成无意义的 "log channel full" 警告，Shutdown 也不能 panic。
func TestLogFallbackKeepsMessages(t *testing.T) {
	Shutdown() // 结束当前 worker，避免与下面的全局状态改写并发

	oldLogger := Logger
	oldPath := logPath
	oldEnv, hadEnv := os.LookupEnv(envLogName)
	t.Cleanup(func() {
		// 本用例改写了全局日志状态：恢复环境后重建正常的日志系统
		if hadEnv {
			os.Setenv(envLogName, oldEnv)
		} else {
			os.Unsetenv(envLogName)
		}
		Logger, logPath = oldLogger, oldPath
		loggerInited.Store(false)
		syncOnly.Store(false)
		isShutdown.Store(0)
		Load()
	})

	// 让 MkdirAll 失败：日志路径的父级是一个普通文件
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	os.Setenv(envLogName, filepath.Join(blocker, "log.log"))

	loggerInited.Store(false)
	syncOnly.Store(false)
	isShutdown.Store(0)
	logPath = ""

	Load()

	if !syncOnly.Load() {
		t.Fatal("日志目录创建失败时应降级为 stderr 同步模式")
	}

	var buf bytes.Buffer
	Logger = stdlog.New(&buf, "", 0)
	New("fallback-test").Info("REAL-MESSAGE-42")

	got := buf.String()
	if !strings.Contains(got, "REAL-MESSAGE-42") {
		t.Errorf("降级模式下真实日志丢失: %q", got)
	}
	if strings.Contains(got, "log channel full") {
		t.Errorf("降级模式仍走了异步通道: %q", got)
	}

	Shutdown() // 修复前这里会对 nil channel 调用 close 而 panic
}
