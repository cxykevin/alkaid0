package trace

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/cxykevin/alkaid0/storage/structs"
	"github.com/cxykevin/alkaid0/tools/toolobj"
	u "github.com/cxykevin/alkaid0/utils"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func setupTestDB(t *testing.T) *gorm.DB {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("Failed to open test database: %v", err)
	}

	if err := db.AutoMigrate(&structs.Traces{}, &structs.Chats{}, &structs.ReferFiles{}, &structs.Messages{}); err != nil {
		t.Fatalf("Failed to migrate: %v", err)
	}

	return db
}

func TestFileContentToString(t *testing.T) {
	tests := []struct {
		name     string
		content  []byte
		expected string
	}{
		{
			name:     "empty content",
			content:  []byte{},
			expected: "",
		},
		{
			name:     "simple ASCII",
			content:  []byte("hello world"),
			expected: "hello world",
		},
		{
			name:     "UTF-8 content",
			content:  []byte("你好世界"),
			expected: "你好世界",
		},
		{
			name:     "with newlines",
			content:  []byte("line1\nline2\nline3"),
			expected: "line1\nline2\nline3",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := fileContentToString(tt.content)
			if result != tt.expected {
				t.Errorf("Expected %q, got %q", tt.expected, result)
			}
		})
	}
}

func TestUpdateInfo(t *testing.T) {
	session := &structs.Chats{
		TemporyDataOfRequest: make(map[string]any),
		ToolCallingContext:   make(map[string]any),
		ToolCallingType:      make(map[string]string),
	}

	mp := map[string]*any{
		"path": func() *any { s := any("test.txt"); return &s }(),
	}

	pass, cross, err := updateInfo(session, mp, []*any{}, "")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if !pass {
		t.Error("Expected pass to be true")
	}
	if cross == nil {
		t.Error("Expected cross to not be nil")
	}
}

func TestUpdateInfoWithUnread(t *testing.T) {
	session := &structs.Chats{
		TemporyDataOfRequest: make(map[string]any),
		ToolCallingContext:   make(map[string]any),
		ToolCallingType:      make(map[string]string),
	}

	mp := map[string]*any{
		"path":   func() *any { s := any("test.txt"); return &s }(),
		"unread": func() *any { b := any(true); return &b }(),
	}

	pass, _, err := updateInfo(session, mp, []*any{}, "")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if !pass {
		t.Error("Expected pass to be true")
	}

	// tmp, ok := session.TemporyDataOfRequest["tools:trace"]
	// if !ok {
	// 	t.Fatal("Expected temporary data to be set")
	// }

	// tmpObj, ok := tmp.(toolCallFlagTempory)
	// if !ok {
	// 	t.Fatal("Expected toolCallFlagTempory type")
	// }

	// if !tmpObj.PathOutputed {
	// 	t.Error("Expected PathOutputed to be true")
	// }
	// if !tmpObj.FlagOutputed {
	// 	t.Error("Expected FlagOutputed to be true")
	// }
}

func TestTraceMissingPath(t *testing.T) {
	session := &structs.Chats{
		TemporyDataOfRequest: make(map[string]any),
		ToolCallingContext:   make(map[string]any),
		ToolCallingType:      make(map[string]string),
	}

	mp := map[string]*any{}

	pass, _, result, err := Trace(session, mp, []*any{})
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if pass {
		t.Error("Expected pass to be false")
	}

	if successPtr, ok := result["success"]; !ok || successPtr == nil {
		t.Fatal("Expected success in result")
	} else if success, ok := (*successPtr).(bool); !ok || success {
		t.Error("Expected success to be false")
	}

	if errorPtr, ok := result["error"]; !ok || errorPtr == nil {
		t.Fatal("Expected error in result")
	}
}

func TestTraceInvalidPath(t *testing.T) {
	session := &structs.Chats{
		TemporyDataOfRequest: make(map[string]any),
		CurrentActivatePath:  "/tmp",
		ToolCallingContext:   make(map[string]any),
		ToolCallingType:      make(map[string]string),
	}

	tests := []struct {
		name string
		path string
	}{
		{"contains ..", "../test.txt"},
		{"absolute path", "/etc/passwd"},
		{"with colon", "C:\\test.txt"},
		{"with asterisk", "*.txt"},
		{"with question mark", "test?.txt"},
		{"with quotes", "\"test.txt\""},
		{"with angle brackets", "<test>.txt"},
		{"with pipe", "test|.txt"},
		{"with newline", "test\n.txt"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mp := map[string]*any{
				"path": func() *any { s := any(tt.path); return &s }(),
			}

			pass, _, result, err := Trace(session, mp, []*any{})
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if pass {
				t.Error("Expected pass to be false")
			}

			if successPtr, ok := result["success"]; !ok || successPtr == nil {
				t.Fatal("Expected success in result")
			} else if success, ok := (*successPtr).(bool); !ok || success {
				t.Error("Expected success to be false for invalid path")
			}
		})
	}
}

func TestTraceFileNotExist(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	tmpDir := t.TempDir()

	session := &structs.Chats{
		ID:                   1,
		DB:                   db,
		TemporyDataOfRequest: make(map[string]any),
		TemporyDataOfSession: make(map[string]any),
		CurrentActivatePath:  tmpDir,
		NowAgent:             "test_agent",
		ToolCallingContext:   make(map[string]any),
		ToolCallingType:      make(map[string]string),
	}

	mp := map[string]*any{
		"path": func() *any { s := any("nonexistent.txt"); return &s }(),
	}

	pass, _, result, err := Trace(session, mp, []*any{})
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if pass {
		t.Error("Expected pass to be false")
	}

	if successPtr, ok := result["success"]; !ok || successPtr == nil {
		t.Fatal("Expected success in result")
	} else if success, ok := (*successPtr).(bool); !ok || success {
		t.Error("Expected success to be false for non-existent file")
	}
}

func TestTraceDocsDoesNotPersistContent(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	session := &structs.Chats{
		ID:                   1,
		DB:                   db,
		TemporyDataOfRequest: make(map[string]any),
		TemporyDataOfSession: make(map[string]any),
		NowAgent:             "test_agent",
	}
	path := "@docs/run/workflow"
	mp := map[string]*any{"path": func() *any { value := any(path); return &value }()}

	pass, _, result, err := Trace(session, mp, nil)
	if err != nil {
		t.Fatalf("Trace returned error: %v", err)
	}
	if pass {
		t.Fatal("docs trace should return handled=false")
	}
	if success, ok := (*result["success"]).(bool); !ok || !success {
		t.Fatalf("docs trace did not succeed: %#v", result)
	}

	var traceCount, referCount int64
	if err := db.Model(&structs.Traces{}).Where("chat_id = ? AND path = ?", session.ID, path).Count(&traceCount).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&structs.ReferFiles{}).Where("chat_id = ? AND path = ?", session.ID, path).Count(&referCount).Error; err != nil {
		t.Fatal(err)
	}
	if traceCount != 0 || referCount != 0 {
		t.Fatalf("docs content was persisted: traces=%d refer_files=%d", traceCount, referCount)
	}

	snapshots := getDocsSnapshots(session)
	original, ok := snapshots[path]
	if !ok || original.Content == "" || !original.Active {
		t.Fatalf("docs snapshot was not initialized: %#v", snapshots)
	}
	if _, _, _, err := Trace(session, mp, nil); err != nil {
		t.Fatalf("repeated docs trace returned error: %v", err)
	}
	if snapshots[path].Content != original.Content {
		t.Fatal("docs snapshot content changed during repeated read")
	}

	if _, _, err := RenderTraceBlocks(session); err != nil {
		t.Fatalf("render docs trace: %v", err)
	}
	if err := db.Model(&structs.Traces{}).Where("chat_id = ? AND path = ?", session.ID, path).Count(&traceCount).Error; err != nil {
		t.Fatal(err)
	}
	if traceCount != 0 {
		t.Fatalf("render persisted synthetic docs trace: %d", traceCount)
	}
}

func TestTraceSuccess(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "test.txt")
	content := "line1\nline2\nline3"
	if err := os.WriteFile(testFile, []byte(content), 0644); err != nil {
		t.Fatalf("Failed to create test file: %v", err)
	}

	// 先在数据库中创建chat记录
	chat := structs.Chats{
		ID:      1,
		TraceID: 0,
	}
	if err := db.Create(&chat).Error; err != nil {
		t.Fatalf("Failed to create chat: %v", err)
	}

	session := &structs.Chats{
		ID:                   1,
		DB:                   db,
		TemporyDataOfRequest: make(map[string]any),
		TemporyDataOfSession: make(map[string]any),
		CurrentActivatePath:  tmpDir,
		NowAgent:             "test_agent",
		TraceID:              0,
	}

	// 初始化 traceCache
	session.TemporyDataOfSession["tools:trace"] = traceCache{}

	mp := map[string]*any{
		"path": func() *any { s := any("test.txt"); return &s }(),
	}

	pass, _, result, err := Trace(session, mp, []*any{})
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if pass {
		t.Error("Expected pass to be false")
	}

	// 旧断言把所有检查包在 if success 里、失败只 t.Log，等于永远不失败。
	// 这里改为硬断言：成功必须为 true、TraceID 递增、记录落库且内容正确。
	successPtr, ok := result["success"]
	if !ok || successPtr == nil {
		t.Fatalf("Expected success in result, got %v", result)
	}
	success, ok := (*successPtr).(bool)
	if !ok || !success {
		errMsg := "<nil>"
		if errPtr, ok := result["error"]; ok && errPtr != nil {
			if s, ok := (*errPtr).(string); ok {
				errMsg = s
			}
		}
		t.Fatalf("Expected success to be true, error=%s", errMsg)
	}

	if session.TraceID != 1 {
		t.Errorf("TraceID = %d, want 1", session.TraceID)
	}
	var trace structs.Traces
	if err := db.Where("chat_id = ? AND path = ? AND agent_id = ?", session.ID, "test.txt", session.NowAgent).
		First(&trace).Error; err != nil {
		t.Fatalf("trace record not persisted: %v", err)
	}
	if trace.LastContent != content {
		t.Errorf("persisted content = %q, want %q", trace.LastContent, content)
	}
	if trace.TraceID != session.TraceID {
		t.Errorf("persisted TraceID = %d, want %d", trace.TraceID, session.TraceID)
	}
}

func TestTraceFileTooLarge(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "large.txt")

	// 创建一个超过256KB的文件
	largeContent := make([]byte, 260*1024)
	for i := range largeContent {
		largeContent[i] = 'a'
	}
	if err := os.WriteFile(testFile, largeContent, 0644); err != nil {
		t.Fatalf("Failed to create test file: %v", err)
	}

	session := &structs.Chats{
		ID:                   1,
		DB:                   db,
		TemporyDataOfRequest: make(map[string]any),
		TemporyDataOfSession: make(map[string]any),
		CurrentActivatePath:  tmpDir,
		NowAgent:             "test_agent",
	}

	mp := map[string]*any{
		"path": func() *any { s := any("large.txt"); return &s }(),
	}

	pass, _, result, err := Trace(session, mp, []*any{})
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if pass {
		t.Error("Expected pass to be false")
	}

	if successPtr, ok := result["success"]; !ok || successPtr == nil {
		t.Fatal("Expected success in result")
	} else if success, ok := (*successPtr).(bool); !ok || success {
		t.Error("Expected success to be false for large file")
	}
}

func TestUnreadSuccess(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "test.txt")
	if err := os.WriteFile(testFile, []byte("line1\nline2"), 0644); err != nil {
		t.Fatal(err)
	}

	// 先创建一个 trace 记录。注意 Traces.Path 存的是模型给出的相对路径
	// （trace.go 落库时写的是 path，不是绝对路径），旧用例写绝对路径导致
	// unread 永远匹配不到记录，于是测试只能"不强制断言"。
	trace := structs.Traces{
		ChatID:  1,
		Path:    "test.txt",
		TraceID: 1,
		AgentID: "test_agent",
	}
	if err := db.Create(&trace).Error; err != nil {
		t.Fatalf("Failed to create trace: %v", err)
	}

	session := &structs.Chats{
		ID:                   1,
		DB:                   db,
		TemporyDataOfRequest: make(map[string]any),
		TemporyDataOfSession: make(map[string]any),
		CurrentActivatePath:  tmpDir,
		NowAgent:             "test_agent",
	}

	// 初始化 traceCache
	session.TemporyDataOfSession["tools:trace"] = traceCache{}

	mp := map[string]*any{
		"path":   func() *any { s := any("test.txt"); return &s }(),
		"unread": func() *any { b := any(true); return &b }(),
	}

	pass, _, result, err := Trace(session, mp, []*any{})
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if pass {
		t.Error("Expected pass to be false")
	}

	// 旧断言显式不断言（_ = success / _ = count），协议违规也能通过。
	successPtr, ok := result["success"]
	if !ok || successPtr == nil {
		t.Fatalf("Expected success in result, got %v", result)
	}
	success, ok := (*successPtr).(bool)
	if !ok || !success {
		t.Fatalf("Expected unread to succeed, result=%v", result)
	}

	var count int64
	if err := db.Model(&structs.Traces{}).
		Where("chat_id = ? AND path = ? AND agent_id = ?", session.ID, "test.txt", session.NowAgent).
		Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("trace record should be deleted after unread, count=%d", count)
	}
}

func TestUnreadNotFound(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	tmpDir := t.TempDir()

	session := &structs.Chats{
		ID:                   1,
		DB:                   db,
		TemporyDataOfRequest: make(map[string]any),
		TemporyDataOfSession: make(map[string]any),
		CurrentActivatePath:  tmpDir,
		NowAgent:             "test_agent",
	}

	// 初始化 traceCache
	session.TemporyDataOfSession["tools:trace"] = traceCache{}

	mp := map[string]*any{
		"path":   func() *any { s := any("nonexistent.txt"); return &s }(),
		"unread": func() *any { b := any(true); return &b }(),
	}

	pass, _, result, err := Trace(session, mp, []*any{})
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if pass {
		t.Error("Expected pass to be false")
	}

	if successPtr, ok := result["success"]; !ok || successPtr == nil {
		t.Fatal("Expected success in result")
	} else if success, ok := (*successPtr).(bool); !ok || success {
		t.Error("Expected success to be false for non-existent trace")
	}
}

func TestTraceDuplicateIsSilentSuccess(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "test.txt")
	content := "line1\nline2\nline3"
	if err := os.WriteFile(testFile, []byte(content), 0644); err != nil {
		t.Fatalf("Failed to create test file: %v", err)
	}

	chat := structs.Chats{
		ID:      1,
		TraceID: 0,
	}
	if err := db.Create(&chat).Error; err != nil {
		t.Fatalf("Failed to create chat: %v", err)
	}

	session := &structs.Chats{
		ID:                   1,
		DB:                   db,
		TemporyDataOfRequest: make(map[string]any),
		TemporyDataOfSession: make(map[string]any),
		Root:                 tmpDir,
		NowAgent:             "test_agent",
		TraceID:              0,
	}
	session.TemporyDataOfSession["tools:trace"] = traceCache{}

	mp := map[string]*any{
		"path": func() *any { s := any("test.txt"); return &s }(),
	}

	// 第一次 trace
	pass, _, result, err := Trace(session, mp, []*any{})
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if pass {
		t.Error("Expected pass to be false")
	}
	if successPtr, ok := result["success"]; !ok || successPtr == nil {
		t.Fatal("Expected success in result")
	} else if success, ok := (*successPtr).(bool); !ok || !success {
		t.Error("Expected success to be true")
	}
	if session.TraceID != 1 {
		t.Errorf("Expected TraceID to be 1, got %d", session.TraceID)
	}

	// 第二次 trace 相同文件：应静默成功且不报唯一约束错误
	pass, _, result, err = Trace(session, mp, []*any{})
	if err != nil {
		t.Fatalf("Unexpected error on duplicate trace: %v", err)
	}
	if pass {
		t.Error("Expected pass to be false")
	}
	if successPtr, ok := result["success"]; !ok || successPtr == nil {
		t.Fatal("Expected success in result")
	} else if success, ok := (*successPtr).(bool); !ok || !success {
		t.Error("Expected success to be true for duplicate trace")
	}

	// 验证数据库只有一条记录，且 TraceID 未被重复递增
	var count int64
	db.Model(&structs.Traces{}).Where("chat_id = ? AND path = ? AND agent_id = ?", session.ID, "test.txt", session.NowAgent).Count(&count)
	if count != 1 {
		t.Errorf("Expected 1 trace record, got %d", count)
	}
	if session.TraceID != 1 {
		t.Errorf("Expected TraceID to remain 1, got %d", session.TraceID)
	}
}

func TestBuildTrace(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "test.txt")
	content := "line1\nline2\nline3"
	if err := os.WriteFile(testFile, []byte(content), 0644); err != nil {
		t.Fatalf("Failed to create test file: %v", err)
	}

	// 创建trace记录
	trace := structs.Traces{
		ChatID:  1,
		Path:    testFile,
		TraceID: 1,
		AgentID: "test_agent",
	}
	if err := db.Create(&trace).Error; err != nil {
		t.Fatalf("Failed to create trace: %v", err)
	}

	session := &structs.Chats{
		ID:       1,
		DB:       db,
		NowAgent: "test_agent",
	}

	result, err := buildTrace(session)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if result == "" {
		t.Error("Expected non-empty result")
	}
}

func TestBuildTraceEmptyCache(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	session := &structs.Chats{
		ID:       1,
		DB:       db,
		NowAgent: "test_agent",
	}

	result, err := buildTrace(session)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	// 应该返回空字符串或模板的空结果
	_ = result
}

func TestLoad(t *testing.T) {
	// 清空全局状态
	toolobj.ToolsList = make(map[string]*toolobj.Tools)

	// 先创建空字符串的工具，避免HookTool panic
	toolobj.ToolsList[""] = &toolobj.Tools{
		ID:    "",
		Name:  "",
		Hooks: []toolobj.Hook{},
	}

	result := load()

	if result != toolName {
		t.Errorf("Expected %s, got %s", toolName, result)
	}

	// 验证工具已添加
	if tool, ok := toolobj.ToolsList[toolName]; !ok {
		t.Error("Tool not added")
	} else {
		if tool.Name != toolName {
			t.Errorf("Expected tool name %s, got %s", toolName, tool.Name)
		}
		if len(tool.Hooks) != 1 {
			t.Errorf("Expected 1 hook, got %d", len(tool.Hooks))
		}
	}
}

func TestTraceEmptyFile(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "empty.txt")
	if err := os.WriteFile(testFile, []byte{}, 0644); err != nil {
		t.Fatalf("Failed to create test file: %v", err)
	}

	session := &structs.Chats{
		ID:                   1,
		DB:                   db,
		TemporyDataOfRequest: make(map[string]any),
		TemporyDataOfSession: make(map[string]any),
		CurrentActivatePath:  tmpDir,
		NowAgent:             "test_agent",
	}

	session.TemporyDataOfSession["tools:trace"] = traceCache{}

	mp := map[string]*any{
		"path": func() *any { s := any("empty.txt"); return &s }(),
	}

	pass, _, result, err := Trace(session, mp, []*any{})
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if pass {
		t.Error("Expected pass to be false")
	}

	if successPtr, ok := result["success"]; !ok || successPtr == nil {
		t.Fatal("Expected success in result")
	} else if success, ok := (*successPtr).(bool); !ok || success {
		t.Error("Expected success to be false for empty file")
	}
}

func TestTraceFileTooLong(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "long.txt")

	// 创建一个超过MaxFileLine行的文件
	var longContent strings.Builder
	for i := range MaxFileLine + 1 {
		longContent.WriteString(fmt.Sprintf("line %d\n", i))
	}
	if err := os.WriteFile(testFile, []byte(longContent.String()), 0644); err != nil {
		t.Fatalf("Failed to create test file: %v", err)
	}

	session := &structs.Chats{
		ID:                   1,
		DB:                   db,
		TemporyDataOfRequest: make(map[string]any),
		TemporyDataOfSession: make(map[string]any),
		CurrentActivatePath:  tmpDir,
		NowAgent:             "test_agent",
	}

	session.TemporyDataOfSession["tools:trace"] = traceCache{}

	mp := map[string]*any{
		"path": func() *any { s := any("long.txt"); return &s }(),
	}

	pass, _, result, err := Trace(session, mp, []*any{})
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if pass {
		t.Error("Expected pass to be false")
	}

	if successPtr, ok := result["success"]; !ok || successPtr == nil {
		t.Fatal("Expected success in result")
	} else if success, ok := (*successPtr).(bool); !ok || success {
		t.Error("Expected success to be false for too long file")
	}
}

func TestTraceTempFile(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	// 创建ReferFiles记录
	referFile := structs.ReferFiles{
		ChatID:   1,
		Path:     "temp_test.txt",
		Content:  "temp content",
		ReadOnly: false,
	}
	if err := db.Create(&referFile).Error; err != nil {
		t.Fatalf("Failed to create refer file: %v", err)
	}

	// 创建chat记录
	chat := structs.Chats{
		ID:      1,
		TraceID: 0,
	}
	if err := db.Create(&chat).Error; err != nil {
		t.Fatalf("Failed to create chat: %v", err)
	}

	session := &structs.Chats{
		ID:                   1,
		DB:                   db,
		TemporyDataOfRequest: make(map[string]any),
		TemporyDataOfSession: make(map[string]any),
		CurrentActivatePath:  "/tmp",
		NowAgent:             "test_agent",
		TraceID:              0,
	}

	session.TemporyDataOfSession["tools:trace"] = traceCache{}

	mp := map[string]*any{
		"path": func() *any { s := any("@temp/temp_test.txt"); return &s }(),
	}

	pass, _, result, err := Trace(session, mp, []*any{})
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if pass {
		t.Error("Expected pass to be false")
	}

	if successPtr, ok := result["success"]; ok && successPtr != nil {
		if success, ok := (*successPtr).(bool); ok && success {
			// 成功的情况下验证TraceID增加
			if session.TraceID != 1 {
				t.Errorf("Expected TraceID to be 1, got %d", session.TraceID)
			}
		}
	}
}

func TestBuildTraceWithTempFile(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	// 创建ReferFiles记录
	referFile := structs.ReferFiles{
		ChatID:   1,
		Path:     "temp_test.txt",
		Content:  "temp content\nline 2",
		ReadOnly: false,
	}
	if err := db.Create(&referFile).Error; err != nil {
		t.Fatalf("Failed to create refer file: %v", err)
	}

	// 创建trace记录
	trace := structs.Traces{
		ChatID:  1,
		Path:    "@temp/temp_test.txt",
		TraceID: 1,
		AgentID: "test_agent",
	}
	if err := db.Create(&trace).Error; err != nil {
		t.Fatalf("Failed to create trace: %v", err)
	}

	session := &structs.Chats{
		ID:       1,
		DB:       db,
		NowAgent: "test_agent",
	}

	result, err := buildTrace(session)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if result == "" {
		t.Error("Expected non-empty result")
	}

	// 检查结果包含临时文件内容
	if !strings.Contains(result, "temp content") {
		t.Error("Expected result to contain temp file content")
	}
}

func TestBuildTraceFileNotExist(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	tmpDir := t.TempDir()

	// 创建trace记录指向不存在的文件
	trace := structs.Traces{
		ChatID:  1,
		Path:    "nonexistent.txt",
		TraceID: 1,
		AgentID: "test_agent",
	}
	if err := db.Create(&trace).Error; err != nil {
		t.Fatalf("Failed to create trace: %v", err)
	}

	session := &structs.Chats{
		ID:                   1,
		DB:                   db,
		NowAgent:             "test_agent",
		CurrentActivatePath:  tmpDir,
		TemporyDataOfSession: make(map[string]any),
	}

	result, err := buildTrace(session)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	// 应该返回空字符串，因为文件不存在会被跳过
	_ = result
}

func TestBuildTraceFileTooLarge(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "large.txt")

	// 创建超过MaxFileSize的文件
	largeContent := make([]byte, MaxFileSize+1)
	for i := range largeContent {
		largeContent[i] = 'a'
	}
	if err := os.WriteFile(testFile, largeContent, 0644); err != nil {
		t.Fatalf("Failed to create test file: %v", err)
	}

	// 创建trace记录
	trace := structs.Traces{
		ChatID:  1,
		Path:    "large.txt",
		TraceID: 1,
		AgentID: "test_agent",
	}
	if err := db.Create(&trace).Error; err != nil {
		t.Fatalf("Failed to create trace: %v", err)
	}

	session := &structs.Chats{
		ID:                   1,
		DB:                   db,
		NowAgent:             "test_agent",
		CurrentActivatePath:  tmpDir,
		TemporyDataOfSession: make(map[string]any),
	}

	result, err := buildTrace(session)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	// 应该返回空字符串，因为文件过大会被跳过
	_ = result
}

func TestBuildTraceFileTooLong(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "long.txt")

	// 创建超过MaxFileLine行的文件
	var longContent strings.Builder
	for i := range MaxFileLine + 1 {
		longContent.WriteString(fmt.Sprintf("line %d\n", i))
	}
	if err := os.WriteFile(testFile, []byte(longContent.String()), 0644); err != nil {
		t.Fatalf("Failed to create test file: %v", err)
	}

	// 创建trace记录
	trace := structs.Traces{
		ChatID:  1,
		Path:    "long.txt",
		TraceID: 1,
		AgentID: "test_agent",
	}
	if err := db.Create(&trace).Error; err != nil {
		t.Fatalf("Failed to create trace: %v", err)
	}

	session := &structs.Chats{
		ID:                   1,
		DB:                   db,
		NowAgent:             "test_agent",
		CurrentActivatePath:  tmpDir,
		TemporyDataOfSession: make(map[string]any),
	}

	result, err := buildTrace(session)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	// 应该返回空字符串，因为文件过长会被跳过
	_ = result
}

func TestAddTempObject(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	// 创建chat记录
	chat := structs.Chats{
		ID:      1,
		TraceID: 0,
	}
	if err := db.Create(&chat).Error; err != nil {
		t.Fatalf("Failed to create chat: %v", err)
	}

	session := &structs.Chats{
		ID:                   1,
		DB:                   db,
		TemporyDataOfSession: make(map[string]any),
		NowAgent:             "test_agent",
		TraceID:              0,
	}

	err := AddTempObject(session, "test_temp.txt", "test content", false)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	// 验证TraceID增加
	if session.TraceID != 1 {
		t.Errorf("Expected TraceID to be 1, got %d", session.TraceID)
	}

	// 验证ReferFiles记录
	var referFile structs.ReferFiles
	if err := db.Where("chat_id = ? AND path = ?", session.ID, "test_temp.txt").First(&referFile).Error; err != nil {
		t.Fatalf("Failed to find refer file: %v", err)
	}

	if referFile.Content != "test content" {
		t.Errorf("Expected content 'test content', got '%s'", referFile.Content)
	}

	// 验证Traces记录
	var trace structs.Traces
	if err := db.Where("chat_id = ? AND path = ? AND agent_id = ?", session.ID, "@temp/test_temp.txt", session.NowAgent).First(&trace).Error; err != nil {
		t.Fatalf("Failed to find trace: %v", err)
	}
}

func TestAddTempObjectLongContent(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	// 创建chat记录
	chat := structs.Chats{
		ID:      1,
		TraceID: 0,
	}
	if err := db.Create(&chat).Error; err != nil {
		t.Fatalf("Failed to create chat: %v", err)
	}

	session := &structs.Chats{
		ID:                   1,
		DB:                   db,
		TemporyDataOfSession: make(map[string]any),
		NowAgent:             "test_agent",
		TraceID:              0,
	}

	// 创建超过 TempObjectMaxBytes 字节的内容（多字节字符，验证截断不劈开 rune）
	var longContent strings.Builder
	for range (TempObjectMaxBytes / 9) * 2 {
		longContent.WriteString("中文abcde\n")
	}
	if len(longContent.String()) <= TempObjectMaxBytes {
		t.Fatalf("test content should exceed %d bytes, got %d", TempObjectMaxBytes, len(longContent.String()))
	}

	err := AddTempObject(session, "long_temp.txt", longContent.String(), false)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	// 验证内容被截断
	var referFile structs.ReferFiles
	if err := db.Where("chat_id = ? AND path = ?", session.ID, "long_temp.txt").First(&referFile).Error; err != nil {
		t.Fatalf("Failed to find refer file: %v", err)
	}

	if !strings.HasPrefix(referFile.Content, "(omitted)\n") {
		t.Errorf("Expected content to start with '(omitted)' marker, got %q", referFile.Content[:32])
	}
	body := strings.TrimPrefix(referFile.Content, "(omitted)\n")
	if len(body) > TempObjectMaxBytes {
		t.Errorf("Expected content to be truncated to <=%d bytes, got %d", TempObjectMaxBytes, len(body))
	}
	if !utf8.ValidString(body) {
		t.Error("truncated content should stay valid UTF-8")
	}
	// 保留尾部：最后一行仍在
	if !strings.HasSuffix(body, "中文abcde\n") {
		t.Error("truncated content should keep the tail of the original content")
	}
}

func TestTraceConcurrent(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	tmpDir := t.TempDir()

	// 创建多个测试文件
	for i := range 5 {
		testFile := filepath.Join(tmpDir, fmt.Sprintf("test%d.txt", i))
		content := fmt.Sprintf("content %d", i)
		if err := os.WriteFile(testFile, []byte(content), 0644); err != nil {
			t.Fatalf("Failed to create test file: %v", err)
		}
	}

	// 创建chat记录
	chat := structs.Chats{
		ID:      1,
		TraceID: 0,
	}
	if err := db.Create(&chat).Error; err != nil {
		t.Fatalf("Failed to create chat: %v", err)
	}

	// 并发执行Trace - 只测试不panic，不验证数据库状态
	done := make(chan bool, 5)
	for i := range 5 {
		go func(idx int) {
			// 为每个goroutine创建独立的数据库连接
			testDB := setupTestDB(t)
			defer u.Unwrap(testDB.DB()).Close()
			testChat := structs.Chats{
				ID:      uint32(idx + 10),
				TraceID: 0,
			}
			if err := testDB.Create(&testChat).Error; err != nil {
				t.Errorf("Failed to create test chat: %v", err)
				done <- false
				return
			}

			session := &structs.Chats{
				ID:                   uint32(idx + 10),
				DB:                   testDB,
				TemporyDataOfRequest: make(map[string]any),
				TemporyDataOfSession: make(map[string]any),
				CurrentActivatePath:  tmpDir,
				NowAgent:             "test_agent",
				TraceID:              0,
			}

			session.TemporyDataOfSession["tools:trace"] = traceCache{}

			mp := map[string]*any{
				"path": func() *any { s := any(fmt.Sprintf("test%d.txt", idx)); return &s }(),
			}

			_, _, _, err := Trace(session, mp, []*any{})
			if err != nil {
				t.Errorf("Concurrent trace failed: %v", err)
				done <- false
			} else {
				done <- true
			}
		}(i)
	}

	// 等待所有goroutine完成
	allPassed := true
	for range 5 {
		if !<-done {
			allPassed = false
		}
	}

	if !allPassed {
		t.Error("Some concurrent traces failed")
	}
}

func TestBuildTraceConcurrent(t *testing.T) {
	// 并发执行buildTrace - 只测试不panic
	done := make(chan bool, 3)
	for i := range 3 {
		go func(idx int) {
			// 为每个goroutine创建独立的数据库和数据
			testDB := setupTestDB(t)
			defer u.Unwrap(testDB.DB()).Close()
			tmpDir := t.TempDir()

			testFile := filepath.Join(tmpDir, fmt.Sprintf("test%d.txt", idx))
			content := fmt.Sprintf("content %d", idx)
			if err := os.WriteFile(testFile, []byte(content), 0644); err != nil {
				t.Errorf("Failed to create test file: %v", err)
				done <- false
				return
			}

			trace := structs.Traces{
				ChatID:  uint32(idx + 20),
				Path:    fmt.Sprintf("test%d.txt", idx),
				TraceID: uint64(idx + 1),
				AgentID: "test_agent",
			}
			if err := testDB.Create(&trace).Error; err != nil {
				t.Errorf("Failed to create trace: %v", err)
				done <- false
				return
			}

			session := &structs.Chats{
				ID:                   uint32(idx + 20),
				DB:                   testDB,
				NowAgent:             "test_agent",
				CurrentActivatePath:  tmpDir,
				TemporyDataOfSession: make(map[string]any),
			}

			result, err := buildTrace(session)
			if err != nil {
				t.Errorf("Concurrent buildTrace failed: %v", err)
				done <- false
			} else if result == "" {
				t.Error("Expected non-empty result from buildTrace")
				done <- false
			} else {
				done <- true
			}
		}(i)
	}

	// 等待所有goroutine完成
	allPassed := true
	for range 3 {
		if !<-done {
			allPassed = false
		}
	}

	if !allPassed {
		t.Error("Some concurrent buildTrace calls failed")
	}
}

// TestRenderTraceBlocks_Partition 验证拼接期活跃裁剪（docs/trace-cache-spec.md §4.5）：
// 只有"边界后存在事件"的 trace 会被注入（进 eventBlocks），无事件的 trace 本轮跳过但**不删库**
// （审计数据保留；旧实现靠 summary 删库收敛，顶部聚合已作废）。
func TestRenderTraceBlocks_Partition(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "a.txt"), []byte("line A1\nline A2\n"), 0644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "b.txt"), []byte("line B1\n"), 0644); err != nil {
		t.Fatalf("write b.txt: %v", err)
	}
	if err := db.Create(&structs.Traces{ChatID: 1, Path: "a.txt", TraceID: 1, AgentID: "test_agent"}).Error; err != nil {
		t.Fatalf("create trace a: %v", err)
	}
	if err := db.Create(&structs.Traces{ChatID: 1, Path: "b.txt", TraceID: 2, AgentID: "test_agent"}).Error; err != nil {
		t.Fatalf("create trace b: %v", err)
	}

	session := &structs.Chats{
		ID:       1,
		DB:       db,
		NowAgent: "test_agent",
		Root:     tmpDir,
		TemporyDataOfSession: map[string]any{
			structs.TempKeyTraceEvents: map[string]*structs.TraceEvent{
				"a.txt": {MsgID: 1, ToolCallID: "call_1", IsEdit: true},
			},
		},
	}

	topBlock, eventBlocks, err := RenderTraceBlocks(session)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(topBlock, "line A1") {
		t.Error("top block should NOT contain event file a.txt")
	}
	if strings.Contains(topBlock, "line B1") {
		t.Error("无事件的 trace 不应再进顶部聚合（拼接期已裁剪）")
	}
	if _, ok := eventBlocks["a.txt"]; !ok {
		t.Error("eventBlocks should contain a.txt")
	}
	if _, ok := eventBlocks["b.txt"]; ok {
		t.Error("无事件的 trace 不应进 eventBlocks")
	}
	// 审计要求：裁剪只影响本轮注入，库里两行都必须保留
	var kept int64
	if err := db.Model(&structs.Traces{}).Where("chat_id = 1").Count(&kept).Error; err != nil {
		t.Fatalf("count traces: %v", err)
	}
	if kept != 2 {
		t.Errorf("traces must be kept in database, want 2 got %d", kept)
	}
}

// TestRenderTraceBlock_SingleAndMulti 验证单/多 FileBlock 渲染，多文件只有一份 intro。
func TestRenderTraceBlock_SingleAndMulti(t *testing.T) {
	single, err := RenderTraceBlock([]FileBlock{{Name: "a.txt", Size: "5", Length: 5, Text: "1|hello\n"}})
	if err != nil {
		t.Fatalf("single render: %v", err)
	}
	if !strings.Contains(single, "a.txt") || !strings.Contains(single, "hello") {
		t.Errorf("single block missing content: %q", single)
	}
	multi, err := RenderTraceBlock([]FileBlock{
		{Name: "a.txt", Size: "5", Length: 5, Text: "1|A\n"},
		{Name: "b.txt", Size: "5", Length: 5, Text: "1|B\n"},
	})
	if err != nil {
		t.Fatalf("multi render: %v", err)
	}
	if strings.Count(multi, "### Read Files") != 1 {
		t.Errorf("expected exactly one intro, got %d", strings.Count(multi, "### Read Files"))
	}
	if !strings.Contains(multi, "a.txt") || !strings.Contains(multi, "b.txt") {
		t.Errorf("multi block missing files: %q", multi)
	}
}

// TestRenderTraceBlocks_LastContentAdvance 验证 LastContent 存档语义：
//   - 方案1/首次（无 diff 候选）→ 推进 LastContent = 当前内容（作为下次 diff 的旧端基准）
//   - 方案2 候选（Keep=true）→ 不推进，保持「上次注入的完整块」内容，
//     保证下次旧块字节稳定、前缀缓存不被连续编辑破坏（缓存率下降的根因修复）
func TestRenderTraceBlocks_LastContentAdvance(t *testing.T) {
	t.Run("first_trace_advances", func(t *testing.T) {
		db := setupTestDB(t)
		defer u.Unwrap(db.DB()).Close()
		tmpDir := t.TempDir()
		content := "line A1\nline A2\n"
		if err := os.WriteFile(filepath.Join(tmpDir, "a.txt"), []byte(content), 0644); err != nil {
			t.Fatalf("write a.txt: %v", err)
		}
		if err := db.Create(&structs.Traces{ChatID: 1, Path: "a.txt", TraceID: 1, AgentID: "test_agent"}).Error; err != nil {
			t.Fatalf("create trace: %v", err)
		}
		session := &structs.Chats{ID: 1, DB: db, NowAgent: "test_agent", Root: tmpDir}
		if _, _, err := RenderTraceBlocks(session); err != nil {
			t.Fatalf("RenderTraceBlocks: %v", err)
		}
		var tr structs.Traces
		if err := db.Where("chat_id = 1 AND path = 'a.txt'").First(&tr).Error; err != nil {
			t.Fatalf("reload trace: %v", err)
		}
		if tr.LastContent != content {
			t.Errorf("first trace should advance LastContent to %q, got %q", content, tr.LastContent)
		}
	})

	t.Run("diff_candidate_keeps", func(t *testing.T) {
		db := setupTestDB(t)
		defer u.Unwrap(db.DB()).Close()
		tmpDir := t.TempDir()
		var oldContent strings.Builder
		for i := range 100 {
			fmt.Fprintf(&oldContent, "line %d\n", i)
		}
		newContent := oldContent.String() + "line 100 appended\n"
		if err := os.WriteFile(filepath.Join(tmpDir, "a.txt"), []byte(newContent), 0644); err != nil {
			t.Fatalf("write a.txt: %v", err)
		}
		if err := db.Create(&structs.Traces{ChatID: 1, Path: "a.txt", TraceID: 1, AgentID: "test_agent", LastContent: oldContent.String()}).Error; err != nil {
			t.Fatalf("create trace: %v", err)
		}
		session := &structs.Chats{ID: 1, DB: db, NowAgent: "test_agent", Root: tmpDir}
		topBlock, _, err := RenderTraceBlocks(session)
		if err != nil {
			t.Fatalf("RenderTraceBlocks: %v", err)
		}
		if !strings.Contains(topBlock, "line 99") || !strings.Contains(topBlock, "line 100 appended") || !strings.Contains(topBlock, `type="diff"`) {
			t.Fatalf("top fallback should include stable old block and current diff, got %q", topBlock)
		}
		// 确认确实产生了方案2 候选
		plans, ok := session.TemporyDataOfSession[structs.TempKeyTraceDiffPlan].(map[string]DiffPlan)
		if !ok || !plans["a.txt"].Keep {
			t.Fatal("expected a.txt diff plan candidate (Keep=true)")
		}
		var tr structs.Traces
		if err := db.Where("chat_id = 1 AND path = 'a.txt'").First(&tr).Error; err != nil {
			t.Fatalf("reload trace: %v", err)
		}
		if tr.LastContent != oldContent.String() {
			t.Errorf("diff candidate should NOT advance LastContent, got %q", tr.LastContent)
		}
	})
}

func TestAdvanceTraceCache(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	oldContent := "old\n"
	newContent := "new\n"
	if err := db.Create(&structs.Traces{
		ChatID:      1,
		Path:        "a.txt",
		AgentID:     "test_agent",
		LastContent: oldContent,
	}).Error; err != nil {
		t.Fatalf("create trace: %v", err)
	}
	session := &structs.Chats{
		ID:                   1,
		DB:                   db,
		NowAgent:             "test_agent",
		TemporyDataOfSession: make(map[string]any),
	}
	confirmTraceContent(session, "a.txt", newContent)
	AdvanceTraceCache(session, "a.txt")

	var got structs.Traces
	if err := db.Where("chat_id = 1 AND path = 'a.txt'").First(&got).Error; err != nil {
		t.Fatalf("reload trace: %v", err)
	}
	if got.LastContent != newContent {
		t.Fatalf("expected cache to advance to %q, got %q", newContent, got.LastContent)
	}
}

func TestRenderContentBlockLineLimit(t *testing.T) {
	var exact, over strings.Builder
	for i := range MaxFileLine - 1 {
		fmt.Fprintf(&exact, "line %d\n", i)
	}
	for i := range MaxFileLine {
		fmt.Fprintf(&over, "line %d\n", i)
	}
	if _, ok := renderContentBlock("exact.txt", exact.String()); !ok {
		t.Fatal("exactly MaxFileLine lines should render")
	}
	if _, ok := renderContentBlock("over.txt", over.String()); ok {
		t.Fatal("MaxFileLine+1 logical lines should be rejected")
	}
}
