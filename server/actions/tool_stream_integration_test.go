package actions

import (
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cxykevin/alkaid0/config"
	cfgStructs "github.com/cxykevin/alkaid0/config/structs"
	"github.com/cxykevin/alkaid0/mock/openai"
	"github.com/cxykevin/alkaid0/storage/structs"
	"github.com/cxykevin/alkaid0/tools/index"
	u "github.com/cxykevin/alkaid0/utils"
)

// updateWireJSON 把更新序列化为线上 JSON，用于断言协议字段是否出现。
func updateWireJSON(t *testing.T, upd SessionUpdateUpdate) string {
	t.Helper()
	b, err := json.Marshal(upd)
	if err != nil {
		t.Fatalf("marshal update failed: %v", err)
	}
	return string(b)
}

// callingInfoArgs 从 tool_call_update 的 content 中取出 calling_info.args（无则返回 nil）。
func callingInfoArgs(content any) map[string]any {
	blocks, ok := content.([]u.H)
	if !ok {
		return nil
	}
	for _, block := range blocks {
		if block["type"] != structs.ToolCallingInfoType {
			continue
		}
		if args, ok := block["args"].(map[string]any); ok {
			return args
		}
	}
	return nil
}

// TestToolCallStreaming 验证原生 tool_calls 增量流式广播：
// mock 返回 delta.tool_calls 参数增量 → solver 增量解析 →
// OnHook 把部分参数写入 ToolCallingContext → SetCallback 限流广播
// tool_call_update（status=streaming）；审批自动通过后广播最终 tool_call_update。
func TestToolCallStreaming(t *testing.T) {
	if os.Getenv("ALKAID0_DEBUG_MOCKSERVER") != "true" {
		t.Skip("ALKAID0_DEBUG_MOCKSERVER not set, skipping test")
		return
	}

	openai.StartServerTask()
	setupConfigForTest()
	// 集成测试不经过 startup，显式加载内置工具以便请求携带 tools 定义。
	index.Load()
	// 使用原生 toolcall 模型：mock 返回 delta.tool_calls 工具调用
	config.GlobalConfig.Model.Models[1] = cfgStructs.ModelConfig{
		ModelName:   "toolcall-native",
		ModelID:     "toolcall-native",
		ProviderURL: openai.BaseURL,
		ProviderKey: "test-key",
	}

	// 清理全局状态，避免与其他测试互相影响
	sessions = map[string]*sessionObj{}
	sessLock = &sync.Mutex{}
	connCallMap = map[uint64]func(string, any, *string) error{}
	connCallLock = &sync.Mutex{}
	sessionConnMap = map[string][]uint64{}
	sessionConnLock = &sync.Mutex{}
	bindedSessionOnConn = map[uint64][]string{}

	tmpDir, err := os.MkdirTemp("", "alkaid0_toolstream_test_")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	calls2 := make(chan ReceivedCall, 300)
	sessionID := newTitleTestSession(t, tmpDir, calls2)

	// 发送任意 prompt；mock 原生 toolcall 模型第一次返回 tool_calls 流式响应，
	// 工具执行后返回普通文本以终止循环
	_, err = SessionPrompt(SessionPromptRequest{SessionID: sessionID, Prompt: []u.H{{"type": "text", "text": "please call a tool"}}}, nil, 1)
	if err != nil {
		t.Fatalf("SessionPrompt failed: %v", err)
	}

	// 等待收到 tool_call_streaming 事件（限流后仍至少一次）
	var gotStreaming bool
	var streamUpd SessionUpdateUpdate
	deadline := time.After(20 * time.Second)
	collected := make([]string, 0)
	for !gotStreaming {
		select {
		case v := <-calls2:
			if v.Name != "session/update" {
				continue
			}
			su, ok := v.Data.(SessionUpdate)
			if !ok {
				continue
			}
			upd, ok2 := su.Update.(SessionUpdateUpdate)
			if !ok2 {
				continue
			}
			collected = append(collected, upd.SessionUpdate)
			if upd.SessionUpdate == "tool_call_update" &&
				upd.Status == "streaming" && upd.ToolCallID != "" {
				gotStreaming = true
				streamUpd = upd
			}
		case <-deadline:
			t.Fatalf("timeout waiting for tool_call_streaming; collected events: %v", collected)
		}
	}
	if streamUpd.Content == nil {
		t.Fatal("streaming event content should not be nil")
	}
	// 协议不发送 rawInput：流式预览的参数同样只走 content。
	if wire := updateWireJSON(t, streamUpd); strings.Contains(wire, "\"rawInput\"") {
		t.Errorf("streaming tool_call_update 不应携带 rawInput: %s", wire)
	}
	t.Logf("received streaming event: toolCallId=%s kind=%s", streamUpd.ToolCallID, streamUpd.Kind)

	// 等待最终 tool_call（审批自动通过后 ExecuteToolCalls 完成触发），同时验证
	// "最后一个工具调用在执行前先收到 pending 状态包"：
	// auto-approve 时 ExecuteToolCalls 在 OnHook 写好完整内容后、真正执行前广播
	// tool_call_update(status=pending)。修复前流式最后预览被限流丢弃、ClearToolCalling
	// 清空后直接执行，客户端只能等执行完收到 completed——本断言即该 bug 的回归测试。
	parseSameToolUpdate := func(rc ReceivedCall) (SessionUpdateUpdate, bool) {
		if rc.Name != "session/update" {
			return SessionUpdateUpdate{}, false
		}
		su, ok := rc.Data.(SessionUpdate)
		if !ok {
			return SessionUpdateUpdate{}, false
		}
		upd, ok2 := su.Update.(SessionUpdateUpdate)
		if !ok2 || upd.SessionUpdate != "tool_call_update" || upd.ToolCallID != streamUpd.ToolCallID {
			return SessionUpdateUpdate{}, false
		}
		return upd, true
	}
	var (
		pendingUpd SessionUpdateUpdate
		sawPending bool
		finalUpd   SessionUpdateUpdate
	)
	finalDeadline := time.After(20 * time.Second)
	for {
		select {
		case v := <-calls2:
			upd, ok := parseSameToolUpdate(v)
			if !ok {
				continue
			}
			switch upd.Status {
			case "pending":
				if !sawPending {
					sawPending = true
					pendingUpd = upd
				}
			case "completed":
				finalUpd = upd
			}
			if upd.Status == "completed" {
				goto gotFinal
			}
		case <-finalDeadline:
			t.Fatalf("did not receive final tool_call_update event (sawPending=%v)", sawPending)
		}
	}
gotFinal:
	if !sawPending {
		t.Error("最后一个工具调用执行前缺少 tool_call_update(status=pending) 状态包")
	}
	if sawPending {
		// pending 状态包也必须携带完整参数（不是流式阶段的残缺预览）。
		pendingArgs := callingInfoArgs(pendingUpd.Content)
		if len(pendingArgs) == 0 {
			t.Errorf("pending content 缺少 calling_info: %#v", pendingUpd.Content)
		}
		for key, want := range map[string]string{"path": "a.txt", "target": "x", "text": "hello"} {
			if got, _ := pendingArgs[key].(string); got != want {
				t.Errorf("pending calling_info.args[%s] = %q, want %q", key, got, want)
			}
		}
	}
	if wire := updateWireJSON(t, finalUpd); strings.Contains(wire, "\"rawInput\"") {
		t.Errorf("最终 tool_call_update 不应携带 rawInput（参数经 content 给出）: %s", wire)
	}
	// 最终 content 必须是模型实际发出的完整参数（mock 分片流式给出 path/target/text）：
	// 文本块按完整参数渲染，calling_info.args 同样完整。
	contentJSON, err := json.Marshal(finalUpd.Content)
	if err != nil {
		t.Fatalf("marshal content failed: %v", err)
	}
	gotArgs := map[string]any{}
	for _, block := range finalUpd.Content.([]u.H) {
		if block["type"] != structs.ToolCallingInfoType {
			continue
		}
		args, ok := block["args"].(map[string]any)
		if !ok {
			t.Fatalf("calling_info.args 不是对象: %s", contentJSON)
		}
		gotArgs = args
	}
	if len(gotArgs) == 0 {
		t.Fatalf("最终 content 缺少 calling_info：%s", contentJSON)
	}
	for key, want := range map[string]string{"path": "a.txt", "target": "x", "text": "hello"} {
		if got, _ := gotArgs[key].(string); got != want {
			t.Errorf("最终 calling_info.args[%s] = %q, want %q（实际 %s）", key, got, want, contentJSON)
		}
	}

	// 最终展示内容应已随消息落库：session/resume 回放按工具调用 ID 从这里重放
	// content（含 alk.cxykevin.top/calling_info 参数与 edit 的 Diffs 段）。
	sessLock.Lock()
	obj := sessions[sessionID]
	sessLock.Unlock()
	if obj == nil || obj.session == nil || obj.session.DB == nil {
		t.Fatal("session not registered")
	}
	var stored structs.Messages
	if err := obj.session.DB.Where("chat_id = ? AND tool_calling_json_string != ''", obj.session.ID).
		Order("id DESC").First(&stored).Error; err != nil {
		t.Fatalf("load tool calling message failed: %v", err)
	}
	if !strings.Contains(stored.ToolCallingContent, "call_mock_1") {
		t.Errorf("最终工具调用展示内容应落库（key=call_mock_1），实际 %q", stored.ToolCallingContent)
	}
	if !strings.Contains(stored.ToolCallingContent, "calling_info") {
		t.Errorf("落库内容应包含 alk.cxykevin.top/calling_info，实际 %q", stored.ToolCallingContent)
	}

	closeSession(sessionID)
}

// TestToolCallStreamingMultiTool 回归"最后一个工具调用状态包在执行前未发出"：
// 两个并行工具调用的参数都分片流式给出；断言每个工具（尤其最后一个）在收到自己的
// completed 之前，都先收到 pending 状态包，且 pending 内容携带完整参数。
func TestToolCallStreamingMultiTool(t *testing.T) {
	if os.Getenv("ALKAID0_DEBUG_MOCKSERVER") != "true" {
		t.Skip("ALKAID0_DEBUG_MOCKSERVER not set, skipping test")
		return
	}
	openai.StartServerTask()
	setupConfigForTest()
	index.Load()
	config.GlobalConfig.Model.Models[1] = cfgStructs.ModelConfig{
		ModelName:   "toolcall-multi",
		ModelID:     "toolcall-multi",
		ProviderURL: openai.BaseURL,
		ProviderKey: "test-key",
	}

	// 清理全局状态，避免与其他测试互相影响
	sessions = map[string]*sessionObj{}
	sessLock = &sync.Mutex{}
	connCallMap = map[uint64]func(string, any, *string) error{}
	connCallLock = &sync.Mutex{}
	sessionConnMap = map[string][]uint64{}
	sessionConnLock = &sync.Mutex{}
	bindedSessionOnConn = map[uint64][]string{}

	tmpDir, err := os.MkdirTemp("", "alkaid0_toolstream_multi_test_")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	calls2 := make(chan ReceivedCall, 600)
	sessionID := newTitleTestSession(t, tmpDir, calls2)

	if _, err = SessionPrompt(SessionPromptRequest{SessionID: sessionID, Prompt: []u.H{{"type": "text", "text": "please call two tools"}}}, nil, 1); err != nil {
		t.Fatalf("SessionPrompt failed: %v", err)
	}

	want := []string{"call_mock_1", "call_mock_2"}
	pendingSeen := map[string]bool{}
	pendingArgs := map[string]map[string]any{}
	completedSeen := map[string]bool{}

	deadline := time.After(30 * time.Second)
	for !(completedSeen["call_mock_1"] && completedSeen["call_mock_2"]) {
		select {
		case v := <-calls2:
			if v.Name != "session/update" {
				continue
			}
			su, ok := v.Data.(SessionUpdate)
			if !ok {
				continue
			}
			upd, ok2 := su.Update.(SessionUpdateUpdate)
			if !ok2 || upd.SessionUpdate != "tool_call_update" {
				continue
			}
			id := ""
			for _, w := range want {
				if strings.HasSuffix(upd.ToolCallID, w) {
					id = w
					break
				}
			}
			if id == "" {
				continue
			}
			switch upd.Status {
			case "pending":
				if !pendingSeen[id] {
					pendingSeen[id] = true
					pendingArgs[id] = callingInfoArgs(upd.Content)
				}
			case "completed":
				if !pendingSeen[id] {
					t.Errorf("工具 %s 收到 completed 前没有 pending 状态包", id)
				}
				completedSeen[id] = true
			}
		case <-deadline:
			t.Fatalf("timeout waiting tool_call updates: pendingSeen=%v completedSeen=%v", pendingSeen, completedSeen)
		}
	}

	for _, id := range want {
		if !pendingSeen[id] {
			t.Errorf("工具 %s 执行前缺少 pending 状态包", id)
			continue
		}
		if len(pendingArgs[id]) == 0 {
			t.Errorf("工具 %s 的 pending content 缺少 calling_info", id)
		}
	}
	// 最后一个工具（call_mock_2）的 pending 参数必须完整（b.txt / y / world）。
	for key, wantVal := range map[string]string{"path": "b.txt", "target": "y", "text": "world"} {
		if got, _ := pendingArgs["call_mock_2"][key].(string); got != wantVal {
			t.Errorf("最后一个工具 pending calling_info.args[%s] = %q, want %q", key, got, wantVal)
		}
	}

	closeSession(sessionID)
}
