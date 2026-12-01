package run

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cxykevin/alkaid0-command-runner/sandbox"
	"github.com/cxykevin/alkaid0/config"
	"github.com/cxykevin/alkaid0/library/json"
	storageStructs "github.com/cxykevin/alkaid0/storage/structs"
	"github.com/cxykevin/alkaid0/tools/tools/trace"
)

func TestAsInt32(t *testing.T) {
	tests := []struct {
		name     string
		input    any
		expected int32
		ok       bool
	}{
		{"int", 60, 60, true},
		{"float64", 60.0, 60, true},
		{"string int", "60", 60, true},
		{"string float", "60.0", 60, true},
		{"invalid string", "abc", 0, false},
		{"nil", nil, 0, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var p *any
			if tt.input != nil {
				val := tt.input
				p = &val
			}
			got, ok := asInt32(p)
			if got != tt.expected || ok != tt.ok {
				t.Errorf("asInt32() = %v, %v; want %v, %v", got, ok, tt.expected, tt.ok)
			}
		})
	}
}

func TestAsString(t *testing.T) {
	tests := []struct {
		name     string
		input    any
		expected string
		ok       bool
	}{
		{"string", "hello", "hello", true},
		{"StringSlot", json.StringSlot("world"), "world", true},
		{"int", 123, "", false},
		{"nil", nil, "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var p *any
			if tt.input != nil {
				val := tt.input
				p = &val
			}
			got, ok := asString(p)
			if got != tt.expected || ok != tt.ok {
				t.Errorf("asString() = %v, %v; want %v, %v", got, ok, tt.expected, tt.ok)
			}
		})
	}
}

func TestUpdateInfo(t *testing.T) {
	session := &storageStructs.Chats{
		TemporyDataOfRequest: make(map[string]any),
		ToolCallingContext:   make(map[string]any),
		ToolCallingType:      make(map[string]string),
		CurrentMessageID:     123,
	}

	mp := map[string]*any{
		"type":    func() *any { s := any("shell"); return &s }(),
		"reason":  func() *any { s := any("test reason"); return &s }(),
		"command": func() *any { s := any("echo hello"); return &s }(),
		"sandbox": func() *any { b := any(true); return &b }(),
	}

	pass, cross, err := updateInfo(session, mp, []*any{}, "test_tool")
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

func TestRunTaskMissingType(t *testing.T) {
	session := &storageStructs.Chats{
		TemporyDataOfRequest: make(map[string]any),
	}

	mp := map[string]*any{}

	pass, _, result, err := runTask(session, mp, []*any{})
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
}

func TestRunTaskInvalidType(t *testing.T) {
	session := &storageStructs.Chats{
		TemporyDataOfRequest: make(map[string]any),
	}

	mp := map[string]*any{
		"type": func() *any { s := any("invalid"); return &s }(),
	}

	pass, _, result, err := runTask(session, mp, []*any{})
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
}

func TestRunTaskMissingReason(t *testing.T) {
	session := &storageStructs.Chats{
		TemporyDataOfRequest: make(map[string]any),
	}

	mp := map[string]*any{
		"type": func() *any { s := any("shell"); return &s }(),
	}

	pass, _, result, err := runTask(session, mp, []*any{})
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
}

func TestRunTaskEmptyReason(t *testing.T) {
	session := &storageStructs.Chats{
		TemporyDataOfRequest: make(map[string]any),
	}

	mp := map[string]*any{
		"type":   func() *any { s := any("shell"); return &s }(),
		"reason": func() *any { s := any(""); return &s }(),
	}

	pass, _, result, err := runTask(session, mp, []*any{})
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
}

func TestRunTaskMissingCommand(t *testing.T) {
	session := &storageStructs.Chats{
		TemporyDataOfRequest: make(map[string]any),
	}

	mp := map[string]*any{
		"type":   func() *any { s := any("shell"); return &s }(),
		"reason": func() *any { s := any("test"); return &s }(),
	}

	pass, _, result, err := runTask(session, mp, []*any{})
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
}

func TestRunTaskEmptyCommand(t *testing.T) {
	session := &storageStructs.Chats{
		TemporyDataOfRequest: make(map[string]any),
	}

	mp := map[string]*any{
		"type":    func() *any { s := any("shell"); return &s }(),
		"reason":  func() *any { s := any("test"); return &s }(),
		"command": func() *any { s := any(""); return &s }(),
	}

	pass, _, result, err := runTask(session, mp, []*any{})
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
}

func TestRunTaskInvalidTimeout(t *testing.T) {
	session := &storageStructs.Chats{
		TemporyDataOfRequest: make(map[string]any),
	}

	mp := map[string]*any{
		"type":    func() *any { s := any("shell"); return &s }(),
		"reason":  func() *any { s := any("test"); return &s }(),
		"command": func() *any { s := any("echo hello"); return &s }(),
		"timeout": func() *any { i := any(400); return &i }(),
	}

	pass, _, result, err := runTask(session, mp, []*any{})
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
}

func TestGetShell(t *testing.T) {
	emptyShell := ""
	switch runtime.GOOS {
	case "linux":
		emptyShell = "bash"
	case "darwin":
		emptyShell = "zsh"
	case "windows":
		emptyShell = "powershell.exe"
	default:
		emptyShell = "bash"
	}
	tests := []struct {
		name     string
		shell    string
		expected string
	}{
		{"empty shell", "", emptyShell},
		{"specified shell", "zsh", "zsh"},
		{"powershell", "powershell.exe", "powershell.exe"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getShell(tt.shell)
			if result != tt.expected {
				t.Errorf("getShell(%q) = %q, want %q", tt.shell, result, tt.expected)
			}
		})
	}
}

func TestGenOSInfo(t *testing.T) {
	session := &storageStructs.Chats{
		Root:                 "/tmp",
		CurrentActivatePath:  "/test",
		TemporyDataOfRequest: make(map[string]any),
	}

	result, err := genOSInfo(session)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if result == "" {
		t.Error("Expected non-empty result")
	}

	// 检查结果包含工作目录信息
	if !strings.Contains(result, "/tmp/test") {
		t.Error("Expected result to contain workdir")
	}
}

func TestAsInt32EdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		input    any
		expected int32
		ok       bool
	}{
		{"int64 max", int64(2147483647), 2147483647, true},
		{"int64 min", int64(-2147483648), -2147483648, true},
		{"float64 with decimal", 3.14, 0, false},
		{"string with decimal", "3.14", 3, true},
		{"json.StringSlot int", json.StringSlot("42"), 42, true},
		{"json.StringSlot float", json.StringSlot("3.5"), 3, true},
		{"json.StringSlot invalid", json.StringSlot("abc"), 0, false},
		{"unsupported type", []int{1, 2}, 0, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var p *any
			if tt.input != nil {
				val := tt.input
				p = &val
			}
			got, ok := asInt32(p)
			if got != tt.expected || ok != tt.ok {
				t.Errorf("asInt32() = %v, %v; want %v, %v", got, ok, tt.expected, tt.ok)
			}
		})
	}
}

func TestAsStringEdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		input    any
		expected string
		ok       bool
	}{
		{"json.StringSlot", json.StringSlot("test"), "test", true},
		{"int", 123, "", false},
		{"bool", true, "", false},
		{"nil pointer", nil, "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var p *any
			if tt.input != nil {
				val := tt.input
				p = &val
			}
			got, ok := asString(p)
			if got != tt.expected || ok != tt.ok {
				t.Errorf("asString() = %v, %v; want %v, %v", got, ok, tt.expected, tt.ok)
			}
		})
	}
}

func TestAsInt32MoreEdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		input    any
		expected int32
		ok       bool
	}{
		{"int64 max", int64(2147483647), 2147483647, true},
		{"int64 min", int64(-2147483648), -2147483648, true},
		{"float64 with decimal", 3.14, 0, false},
		{"string with decimal", "3.14", 3, true},
		{"json.StringSlot int", json.StringSlot("42"), 42, true},
		{"json.StringSlot float", json.StringSlot("3.5"), 3, true},
		{"json.StringSlot invalid", json.StringSlot("abc"), 0, false},
		{"unsupported type", []int{1, 2}, 0, false},
		{"nil value", nil, 0, false},
		{"empty string", "", 0, false},
		{"string zero", "0", 0, true},
		{"negative string", "-123", -123, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var p *any
			if tt.input != nil {
				val := tt.input
				p = &val
			}
			got, ok := asInt32(p)
			if got != tt.expected || ok != tt.ok {
				t.Errorf("asInt32() = %v, %v; want %v, %v", got, ok, tt.expected, tt.ok)
			}
		})
	}
}

func TestGetShellVarious(t *testing.T) {
	// Note: getShell depends on runtime.GOOS, so we can only test the current OS
	result := getShell("")
	if result == "" {
		t.Error("getShell should not return empty string")
	}

	result2 := getShell("zsh")
	if result2 != "zsh" {
		t.Errorf("getShell(\"zsh\") = %q, want \"zsh\"", result2)
	}
}

func TestUpdateInfoWithAllParameters(t *testing.T) {
	session := &storageStructs.Chats{
		TemporyDataOfRequest: make(map[string]any),
		ToolCallingContext:   make(map[string]any),
		ToolCallingType:      make(map[string]string),
		CurrentMessageID:     123,
	}

	mp := map[string]*any{
		"type":    func() *any { s := any("shell"); return &s }(),
		"reason":  func() *any { s := any("test reason"); return &s }(),
		"command": func() *any { s := any("echo hello"); return &s }(),
		"timeout": func() *any { i := any(30); return &i }(),
		"sandbox": func() *any { b := any(true); return &b }(),
	}

	pass, cross, err := updateInfo(session, mp, []*any{}, "test_tool")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if !pass {
		t.Error("Expected pass to be true")
	}
	if cross == nil {
		t.Error("Expected cross to not be nil")
	}

	// Check if tool calling context was set
	toolCallID := fmt.Sprintf("call_%d_%d_%s", session.ID, session.CurrentMessageID, "test_tool")
	if _, ok := session.ToolCallingContext[toolCallID]; !ok {
		t.Error("Expected tool calling context to be set")
	}
}

func TestUpdateInfoPartialParameters(t *testing.T) {
	session := &storageStructs.Chats{
		TemporyDataOfRequest: make(map[string]any),
		ToolCallingContext:   make(map[string]any),
		ToolCallingType:      make(map[string]string),
		CurrentMessageID:     124,
	}

	mp := map[string]*any{
		"type":   func() *any { s := any("shell"); return &s }(),
		"reason": func() *any { s := any("test reason"); return &s }(),
		// Missing command and other parameters
	}

	pass, cross, err := updateInfo(session, mp, []*any{}, "test_tool")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if !pass {
		t.Error("Expected pass to be true")
	}
	if cross == nil {
		t.Error("Expected cross to not be nil")
	}

	// Check if tool calling context was set
	toolCallID := fmt.Sprintf("call_%d_%d_%s", session.ID, session.CurrentMessageID, "test_tool")
	if _, ok := session.ToolCallingContext[toolCallID]; !ok {
		t.Error("Expected tool calling context to be set")
	}
}

// TestRunCmdContextCancel 测试 runCmd 在 context 取消时能正常返回（不 hang）
func TestRunCmdContextCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("跳过 Windows")
	}

	sb, err := sandbox.New(sandbox.Config{
		IsolationMode: sandbox.IsolationNone,
	})
	if err != nil {
		t.Fatalf("创建沙盒失败: %v", err)
	}

	cmd, err := sb.Execute("sleep", "10")
	if err != nil {
		t.Fatalf("创建命令失败: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动命令失败: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var buf bytes.Buffer

	done := make(chan struct{})
	go func() {
		_ = runCmd(ctx, cmd, &buf, "sleep 10")
		close(done)
	}()

	// 等待命令启动后取消 context
	time.Sleep(200 * time.Millisecond)
	cancel()

	// 验证 runCmd 在 3 秒内返回（不 hang）
	select {
	case <-done:
		t.Log("runCmd 在 context 取消后正常返回")
	case <-time.After(3 * time.Second):
		t.Fatal("runCmd 在 context 取消后 3 秒仍未返回，疑似 hang")
	}
}

// TestRunCmdTimeout 测试 runCmd 在沙箱超时后能正常返回（不 hang）
func TestRunCmdTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("跳过 Windows")
	}

	sb, err := sandbox.New(sandbox.Config{
		Timeout:       100 * time.Millisecond,
		IsolationMode: sandbox.IsolationNone,
	})
	if err != nil {
		t.Fatalf("创建沙盒失败: %v", err)
	}

	cmd, err := sb.Execute("sleep", "10")
	if err != nil {
		t.Fatalf("创建命令失败: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动命令失败: %v", err)
	}

	var buf bytes.Buffer

	done := make(chan struct{})
	go func() {
		_ = runCmd(context.Background(), cmd, &buf, "sleep 10")
		close(done)
	}()

	// 验证 runCmd 在 3 秒内返回（超时 100ms，加上缓存时间）
	select {
	case <-done:
		t.Log("runCmd 在沙箱超时后正常返回")
	case <-time.After(3 * time.Second):
		t.Fatal("runCmd 在沙箱超时后 3 秒仍未返回，疑似 hang")
	}
}

func sleepTestSession() *storageStructs.Chats {
	return &storageStructs.Chats{
		TemporyDataOfRequest: make(map[string]any),
	}
}

func TestSleepTaskSuccess(t *testing.T) {
	session := sleepTestSession()
	mp := map[string]*any{
		"type":    func() *any { s := any("sleep"); return &s }(),
		"reason":  func() *any { s := any("test reason"); return &s }(),
		"command": func() *any { i := any(0); return &i }(),
	}

	pass, _, result, err := sleepTask(session, mp, []*any{})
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

	if secsPtr, ok := result["seconds"]; !ok || secsPtr == nil {
		t.Fatal("Expected seconds in result")
	} else if secs, ok := (*secsPtr).(int32); !ok || secs != 0 {
		t.Errorf("Expected seconds=0, got %v", secsPtr)
	}
}

func TestSleepTaskMissingReason(t *testing.T) {
	session := sleepTestSession()
	mp := map[string]*any{
		"type":    func() *any { s := any("sleep"); return &s }(),
		"command": func() *any { i := any(0); return &i }(),
	}

	pass, _, result, err := sleepTask(session, mp, []*any{})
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
}

func TestSleepTaskInvalidCommand(t *testing.T) {
	session := sleepTestSession()
	mp := map[string]*any{
		"type":    func() *any { s := any("sleep"); return &s }(),
		"reason":  func() *any { s := any("test reason"); return &s }(),
		"command": func() *any { s := any("abc"); return &s }(),
	}

	pass, _, result, err := sleepTask(session, mp, []*any{})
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
}

func TestSleepTaskNegativeCommand(t *testing.T) {
	session := sleepTestSession()
	mp := map[string]*any{
		"type":    func() *any { s := any("sleep"); return &s }(),
		"reason":  func() *any { s := any("test reason"); return &s }(),
		"command": func() *any { i := any(-1); return &i }(),
	}

	pass, _, result, err := sleepTask(session, mp, []*any{})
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
}

func TestSleepTaskTooLarge(t *testing.T) {
	session := sleepTestSession()
	mp := map[string]*any{
		"type":    func() *any { s := any("sleep"); return &s }(),
		"reason":  func() *any { s := any("test reason"); return &s }(),
		"command": func() *any { i := any(maxSleepSeconds + 1); return &i }(),
	}

	pass, _, result, err := sleepTask(session, mp, []*any{})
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
}

func TestSleepTaskInterrupt(t *testing.T) {
	session := sleepTestSession()
	ctx, cancel := context.WithCancel(context.Background())
	session.SetContext(ctx)
	mp := map[string]*any{
		"type":    func() *any { s := any("sleep"); return &s }(),
		"reason":  func() *any { s := any("test reason"); return &s }(),
		"command": func() *any { i := any(60); return &i }(),
	}

	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	pass, _, result, err := sleepTask(session, mp, []*any{})
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if pass {
		t.Error("Expected pass to be false when interrupted")
	}
	if elapsed > 3*time.Second {
		t.Errorf("sleepTask did not return promptly after cancel, elapsed=%v", elapsed)
	}

	if successPtr, ok := result["success"]; !ok || successPtr == nil {
		t.Fatal("Expected success in result")
	} else if success, ok := (*successPtr).(bool); !ok || success {
		t.Error("Expected success to be false when interrupted")
	}
}

func TestRunTaskSleepDispatch(t *testing.T) {
	session := sleepTestSession()
	mp := map[string]*any{
		"type":    func() *any { s := any("sleep"); return &s }(),
		"reason":  func() *any { s := any("wait"); return &s }(),
		"command": func() *any { i := any(0); return &i }(),
	}

	pass, _, result, err := runTask(session, mp, []*any{})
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
}

func TestUpdateInfoIntCommand(t *testing.T) {
	session := &storageStructs.Chats{
		TemporyDataOfRequest: make(map[string]any),
		ToolCallingContext:   make(map[string]any),
		ToolCallingType:      make(map[string]string),
		CurrentMessageID:     125,
	}

	mp := map[string]*any{
		"type":    func() *any { s := any("sleep"); return &s }(),
		"reason":  func() *any { s := any("wait"); return &s }(),
		"command": func() *any { i := any(30); return &i }(),
	}

	pass, cross, err := updateInfo(session, mp, []*any{}, "test_tool")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if !pass {
		t.Error("Expected pass to be true")
	}
	if cross == nil {
		t.Error("Expected cross to not be nil")
	}

	toolCallID := fmt.Sprintf("call_%d_%d_%s", session.ID, session.CurrentMessageID, "test_tool")
	if _, ok := session.ToolCallingContext[toolCallID]; !ok {
		t.Error("Expected tool calling context to be set")
	}
}

func TestSleepTaskStringCommand(t *testing.T) {
	session := sleepTestSession()
	mp := map[string]*any{
		"type":    func() *any { s := any("sleep"); return &s }(),
		"reason":  func() *any { s := any("test reason"); return &s }(),
		"command": func() *any { s := any("1"); return &s }(),
	}

	start := time.Now()
	pass, _, result, err := sleepTask(session, mp, []*any{})
	elapsed := time.Since(start)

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

	if secsPtr, ok := result["seconds"]; !ok || secsPtr == nil {
		t.Fatal("Expected seconds in result")
	} else if secs, ok := (*secsPtr).(int32); !ok || secs != 1 {
		t.Errorf("Expected seconds=1, got %v", secsPtr)
	}

	// 验证 string "1" 被正确转为 1 秒并实际等待
	if elapsed < 900*time.Millisecond {
		t.Errorf("Expected sleep ~1s, got %v", elapsed)
	}
}

// runOutputSession 构造带测试 DB 的会话（主路径写 trace 需要 ReferFiles/Traces 表）。
func runOutputSession(t *testing.T) *storageStructs.Chats {
	t.Helper()
	db := setupTestDB(t)
	return &storageStructs.Chats{
		DB:                   db,
		Root:                 t.TempDir(),
		CurrentActivatePath:  "",
		TemporyDataOfRequest: make(map[string]any),
	}
}

// TestRunTaskReturnsOutputField 验证 run 工具把命令输出直接放进工具结果的 output 字段，
// AI 在 role:tool 消息里第一眼就能看到本次调用结果，不必从 trace 聚合块（可能数百 KB、
// 几十条 run 记录）中大海捞针地定位最新输出。非沙盒执行保证测试确定性、不依赖 unshare。
func TestRunTaskReturnsOutputField(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("跳过 Windows")
	}
	oldDisable := config.GlobalConfig.Agent.DisableSandbox
	config.GlobalConfig.Agent.DisableSandbox = true
	defer func() { config.GlobalConfig.Agent.DisableSandbox = oldDisable }()

	session := runOutputSession(t)
	mp := map[string]*any{
		"type":    new(any("shell")),
		"reason":  new(any("test output field")),
		"command": new(any("echo alkaid0-run-output-test")),
	}

	pass, _, res, err := runTask(session, mp, []*any{})
	if err != nil {
		t.Fatalf("runTask: %v", err)
	}
	if pass {
		t.Error("Expected pass to be false")
	}
	outPtr, ok := res["output"]
	if !ok || outPtr == nil {
		t.Fatalf("期望结果含 output 字段，实际 %v", res)
	}
	out, ok := (*outPtr).(string)
	if !ok {
		t.Fatalf("output 应为字符串，实际 %T", *outPtr)
	}
	if !strings.Contains(out, "alkaid0-run-output-test") {
		t.Errorf("output 应包含命令输出，实际 %q", out)
	}
	// 小输出不截断，不应带截断提示
	if strings.Contains(out, "(truncated;") {
		t.Errorf("小输出不应截断，实际 %q", out)
	}
	// path 字段仍指向完整输出所在 trace 路径
	if p, ok := res["path"]; ok && p != nil {
		if ps, ok := (*p).(string); !ok || !strings.HasPrefix(ps, "@temp/run/") {
			t.Errorf("path 应为 @temp/run/ 前缀，实际 %v", *p)
		}
	}
}

// TestRunTaskOutputTruncated 验证超过 TempObjectMaxBytes 的大输出：工具结果仍只给
// 前 maxRunOutputChars 字符，并说明 @temp 里只剩最后 64KiB（直接 read 看尾部）。
func TestRunTaskOutputTruncated(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("跳过 Windows")
	}
	oldDisable := config.GlobalConfig.Agent.DisableSandbox
	config.GlobalConfig.Agent.DisableSandbox = true
	defer func() { config.GlobalConfig.Agent.DisableSandbox = oldDisable }()

	session := runOutputSession(t)
	// seq 1 20000 约 108KiB，超过 trace.TempObjectMaxBytes
	mp := map[string]*any{
		"type":    new(any("shell")),
		"reason":  new(any("test truncate")),
		"command": new(any("seq 1 20000")),
	}

	_, _, res, err := runTask(session, mp, []*any{})
	if err != nil {
		t.Fatalf("runTask: %v", err)
	}
	outPtr, ok := res["output"]
	if !ok || outPtr == nil {
		t.Fatalf("期望结果含 output 字段，实际 %v", res)
	}
	out, ok := (*outPtr).(string)
	if !ok {
		t.Fatalf("output 应为字符串，实际 %T", *outPtr)
	}
	if len(out) <= maxRunOutputChars {
		t.Errorf("输出应超过 %d 字符并被截断，实际 output len=%d", maxRunOutputChars, len(out))
	}
	if !strings.Contains(out, "(truncated; the output exceeded the 64 KiB temp-object budget") ||
		!strings.Contains(out, "@temp/run/") ||
		!strings.Contains(out, "Use another approach") {
		t.Errorf("截断提示应说明只保留尾部、指向 @temp 路径并建议换用其它方法，实际 %q", out)
	}

	// 入库内容按字节截断：保留尾部、加 (omitted) 前缀、不超上限
	var files []storageStructs.ReferFiles
	if err := session.DB.Where("chat_id = ?", session.ID).Find(&files).Error; err != nil {
		t.Fatalf("query refer files: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("期望 1 条 ReferFiles 记录，实际 %d", len(files))
	}
	if !strings.HasPrefix(files[0].Content, "(omitted)\n") {
		t.Errorf("trace 内容超过 %d 字节时应以 (omitted) 截断，实际 %q", trace.TempObjectMaxBytes, files[0].Content)
	}
	if body := strings.TrimPrefix(files[0].Content, "(omitted)\n"); len(body) > trace.TempObjectMaxBytes {
		t.Errorf("trace 内容应 ≤ %d 字节，实际 %d", trace.TempObjectMaxBytes, len(body))
	}
}

// TestRunTaskOutputCompleteGuidesFileCopy 验证输出完整进 @temp（≤ TempObjectMaxBytes）
// 但超过 maxRunOutputChars 时，截断提示引导 AI 用 file 工具转存成工作区文件再 read。
func TestRunTaskOutputCompleteGuidesFileCopy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("跳过 Windows")
	}
	oldDisable := config.GlobalConfig.Agent.DisableSandbox
	config.GlobalConfig.Agent.DisableSandbox = true
	defer func() { config.GlobalConfig.Agent.DisableSandbox = oldDisable }()

	session := runOutputSession(t)
	// seq 1 2000 约 8.9KiB：超过 maxRunOutputChars，但完整进得了 @temp
	mp := map[string]*any{
		"type":    new(any("shell")),
		"reason":  new(any("test truncate hint")),
		"command": new(any("seq 1 2000")),
	}

	_, _, res, err := runTask(session, mp, []*any{})
	if err != nil {
		t.Fatalf("runTask: %v", err)
	}
	outPtr, ok := res["output"]
	if !ok || outPtr == nil {
		t.Fatalf("期望结果含 output 字段，实际 %v", res)
	}
	out, ok := (*outPtr).(string)
	if !ok {
		t.Fatalf("output 应为字符串，实际 %T", *outPtr)
	}
	if len(out) <= maxRunOutputChars {
		t.Errorf("输出应超过 %d 字符并被截断，实际 output len=%d", maxRunOutputChars, len(out))
	}
	if !strings.Contains(out, `"type":"copy"`) || !strings.Contains(out, "@temp/run/") {
		t.Errorf("截断提示应引导用 file 工具转存 @temp 对象，实际 %q", out)
	}

	var files []storageStructs.ReferFiles
	if err := session.DB.Where("chat_id = ?", session.ID).Find(&files).Error; err != nil {
		t.Fatalf("query refer files: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("期望 1 条 ReferFiles 记录，实际 %d", len(files))
	}
	if strings.HasPrefix(files[0].Content, "(omitted)") {
		t.Errorf("未超上限的 @temp 内容不应被截断，实际 %q", files[0].Content[:32])
	}
	if !strings.Contains(files[0].Content, "\n2000") {
		t.Error("完整入库内容应包含命令输出的末尾行")
	}
}

// TestRunTaskWritesTrace 验证 run 结果全部进 trace 表（截断后）：Traces 表应有
// @temp/run/ 记录，ReferFiles 保存命令输出，AI 可经 <tracedFiles> topBlock 与
// output 字段看到本次调用结果。
func TestRunTaskWritesTrace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("跳过 Windows")
	}
	oldDisable := config.GlobalConfig.Agent.DisableSandbox
	config.GlobalConfig.Agent.DisableSandbox = true
	defer func() { config.GlobalConfig.Agent.DisableSandbox = oldDisable }()

	session := runOutputSession(t)
	mp := map[string]*any{
		"type":    new(any("shell")),
		"reason":  new(any("test trace")),
		"command": new(any("echo alkaid0-traced")),
	}
	if _, _, _, err := runTask(session, mp, []*any{}); err != nil {
		t.Fatalf("runTask: %v", err)
	}

	var traces []storageStructs.Traces
	if err := session.DB.Where("chat_id = ?", session.ID).Find(&traces).Error; err != nil {
		t.Fatalf("query traces: %v", err)
	}
	if len(traces) != 1 {
		t.Fatalf("期望 run 结果写入 1 条 Traces，实际 %d", len(traces))
	}
	if !strings.HasPrefix(traces[0].Path, "@temp/run/") {
		t.Errorf("Traces path 应为 @temp/run/ 前缀，实际 %s", traces[0].Path)
	}

	var files []storageStructs.ReferFiles
	if err := session.DB.Where("chat_id = ?", session.ID).Find(&files).Error; err != nil {
		t.Fatalf("query refer files: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("期望 1 条 ReferFiles 记录，实际 %d", len(files))
	}
	if !strings.Contains(files[0].Content, "alkaid0-traced") {
		t.Errorf("ReferFiles 应保存命令输出，实际 %q", files[0].Content)
	}
}

// TestRunTaskWritesTerminalID 验证 run 工具调用携带终端 ID，且终端内容写入同源的
// 持久化路径（@temp/run/<n>）：客户端据此在终端结束后取回内容。
func TestRunTaskWritesTerminalID(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("跳过 Windows")
	}
	oldDisable := config.GlobalConfig.Agent.DisableSandbox
	config.GlobalConfig.Agent.DisableSandbox = true
	defer func() { config.GlobalConfig.Agent.DisableSandbox = oldDisable }()

	session := runOutputSession(t)
	const toolID = "terminalid"
	mp := map[string]*any{
		"type":    new(any("shell")),
		"reason":  new(any("test terminal id")),
		"command": new(any("echo alkaid0-terminal-id")),
		"_id":     new(any(toolID)),
	}
	if _, _, _, err := runTask(session, mp, []*any{}); err != nil {
		t.Fatalf("runTask: %v", err)
	}

	toolCallID := fmt.Sprintf("call_%d_%d_%s", session.ID, session.CurrentMessageID, toolID)
	terminalID := session.ToolCallingTerminalID[toolCallID]
	if terminalID == "" {
		t.Fatal("工具调用应携带 terminal id")
	}
	// 终端 ID 与 run id 统一为 @temp/run/<n>
	if !strings.HasPrefix(terminalID, RunIDPrefix) {
		t.Fatalf("terminal id 应为 %s<n> 形式，实际 %q", RunIDPrefix, terminalID)
	}
	runPath, ok := TempPath(terminalID)
	if !ok {
		t.Fatalf("terminal id 不合法: %q", terminalID)
	}

	// 内容应已持久化到该路径（服务端重启后可据此取回）
	var file storageStructs.ReferFiles
	if err := session.DB.Where("chat_id = ? AND path = ?", session.ID, runPath).First(&file).Error; err != nil {
		t.Fatalf("持久化内容缺失（path=%s）: %v", runPath, err)
	}
	if !strings.Contains(file.Content, "alkaid0-terminal-id") {
		t.Errorf("持久化内容应包含命令输出，实际 %q", file.Content)
	}

	// 最终工具调用快照应带出 run id / terminal id（同一值，ACP tool_call_update 顶层字段）
	session.SetToolCalling(toolCallID, map[string]any{"name": "run"}, "run")
	_, _, runIDs, terminalIDs := session.TakeFinalToolCallingWithIDs()
	if terminalIDs[toolCallID] != terminalID {
		t.Errorf("TakeFinalToolCallingWithIDs terminal id = %q, want %q", terminalIDs[toolCallID], terminalID)
	}
	if runIDs[toolCallID] != terminalID {
		t.Errorf("run id 应与 terminal id 统一，得到 %q, want %q", runIDs[toolCallID], terminalID)
	}
}

func TestUpdateInfoStringCommand(t *testing.T) {
	session := &storageStructs.Chats{
		TemporyDataOfRequest: make(map[string]any),
		ToolCallingContext:   make(map[string]any),
		ToolCallingType:      make(map[string]string),
		CurrentMessageID:     126,
	}

	mp := map[string]*any{
		"type":    func() *any { s := any("sleep"); return &s }(),
		"reason":  func() *any { s := any("wait"); return &s }(),
		"command": func() *any { s := any("30"); return &s }(),
	}

	pass, cross, err := updateInfo(session, mp, []*any{}, "test_tool")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if !pass {
		t.Error("Expected pass to be true")
	}
	if cross == nil {
		t.Error("Expected cross to not be nil")
	}

	toolCallID := fmt.Sprintf("call_%d_%d_%s", session.ID, session.CurrentMessageID, "test_tool")
	if _, ok := session.ToolCallingContext[toolCallID]; !ok {
		t.Error("Expected tool calling context to be set")
	}
}

// TestSandboxForceDisabled 验证沙盒强制禁用策略：即使请求 sandbox=true、配置未禁用，
// 命令也在沙盒外执行（能写工作目录之外的文件）。策略常量恢复为 false 后该用例跳过，
// 原沙盒用例继续生效。
func TestSandboxForceDisabled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("跳过 Windows")
	}
	if !sandboxForceDisabled {
		t.Skip("沙盒已重新启用，强制策略用例不再适用")
	}
	oldDisable := config.GlobalConfig.Agent.DisableSandbox
	config.GlobalConfig.Agent.DisableSandbox = false
	defer func() { config.GlobalConfig.Agent.DisableSandbox = oldDisable }()

	session := runOutputSession(t)
	outside := t.TempDir()
	target := filepath.Join(outside, "sandbox-policy-probe.txt")
	mp := map[string]*any{
		"type":    new(any("shell")),
		"reason":  new(any("sandbox force-disable policy probe")),
		"command": new(any("echo probe > '" + target + "'")),
		"sandbox": new(any(true)),
	}
	if _, _, _, err := runTask(session, mp, []*any{}); err != nil {
		t.Fatalf("runTask: %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("沙盒被强制禁用时命令应能写到工作目录之外: %v", err)
	}
}
