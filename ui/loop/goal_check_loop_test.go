package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cxykevin/alkaid0/config"
	cfgStruct "github.com/cxykevin/alkaid0/config/structs"
	storageStructs "github.com/cxykevin/alkaid0/storage/structs"
	toolsindex "github.com/cxykevin/alkaid0/tools/index"
	u "github.com/cxykevin/alkaid0/utils"
)

// === goal-check loop 集成测试 ===
//
// 用 httptest 假 OpenAI 服务完整跑「主 agent → goal-check → 打回 → 主 agent → 校验通过」，
// 断言 goal-check 每轮只请求一次（旧实现会在 deactivate 工具执行后再请求一轮），
// 并检查打回理由确实进入主 agent 的下一轮上下文。

type goalCheckTestMode int

const (
	goalCheckRejectThenPass goalCheckTestMode = iota
	goalCheckPassFirst
	goalCheckEmptyThenPass
	// goalCheckHangFirst 首个 goal-check 响应吐一段后挂住，直到客户端取消（模拟 ESC）。
	goalCheckHangFirst
	// goalCheckRejectAlways 每次 goal-check 都打回（目标永远无法通过）。
	goalCheckRejectAlways
)

var loadLoopTestTools sync.Once

// 与生产启动链路一致：加载内置工具（deactivate_agent 的拦截逻辑在 PostHook 里）。
func ensureLoopTestTools(t *testing.T) {
	t.Helper()
	loadLoopTestTools.Do(toolsindex.Load)
}

type goalCheckTestServer struct {
	mode goalCheckTestMode

	// hangStarted goalCheckHangFirst 模式下首个 goal-check 请求吐完首块内容后关闭的信号。
	hangStarted chan struct{}

	mu         sync.Mutex
	mainReqs   int
	goalReqs   int
	mainBodies []string
	goalBodies []string
}

func (s *goalCheckTestServer) counts() (main, goal int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mainReqs, s.goalReqs
}

func (s *goalCheckTestServer) bodies() (main, goal []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.mainBodies...), append([]string(nil), s.goalBodies...)
}

func (s *goalCheckTestServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(body, &req)
	system := ""
	if len(req.Messages) > 0 {
		system = req.Messages[0].Content
	}
	isGoalCheck := strings.Contains(system, "internal goal checker")

	s.mu.Lock()
	var idx int
	if isGoalCheck {
		idx = s.goalReqs
		s.goalReqs++
		s.goalBodies = append(s.goalBodies, string(body))
	} else {
		idx = s.mainReqs
		s.mainReqs++
		s.mainBodies = append(s.mainBodies, string(body))
	}
	s.mu.Unlock()

	model := "test-chat"
	if isGoalCheck {
		switch {
		case s.mode == goalCheckRejectAlways:
			writeGoalCheckRejection(w, model)
			return
		case s.mode == goalCheckRejectThenPass && idx == 0:
			writeGoalCheckRejection(w, model)
			return
		case s.mode == goalCheckHangFirst && idx == 0:
			writeHangingResponse(w, r, s.hangStarted)
			return
		}
		writeTextResponse(w, model, "PASS")
		return
	}
	if s.mode == goalCheckEmptyThenPass && idx == 0 {
		// 空最终响应：loop 必须按异常处理并退避重试，而不是直接结束。
		writeTextResponse(w, model, "")
		return
	}
	writeTextResponse(w, model, fmt.Sprintf("attempt %d", idx+1))
}

func chatChunk(model string, delta map[string]any, finish string) map[string]any {
	choice := map[string]any{"index": 0, "delta": delta}
	if finish != "" {
		choice["finish_reason"] = finish
	}
	return map[string]any{
		"id":      "chatcmpl-test",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   model,
		"choices": []any{choice},
	}
}

func writeSSE(w http.ResponseWriter, chunks []map[string]any) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	for _, c := range chunks {
		data, _ := json.Marshal(c)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		if flusher != nil {
			flusher.Flush()
		}
	}
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func writeTextResponse(w http.ResponseWriter, model, text string) {
	writeSSE(w, []map[string]any{
		chatChunk(model, map[string]any{"role": "assistant", "content": text}, ""),
		chatChunk(model, map[string]any{}, "stop"),
	})
}

// writeHangingResponse 先吐一块内容，然后挂住直到客户端取消：模拟目标校验进行中用户按 ESC。
func writeHangingResponse(w http.ResponseWriter, r *http.Request, started chan struct{}) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	data, _ := json.Marshal(chatChunk("test-chat", map[string]any{"role": "assistant", "content": "checking"}, ""))
	_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
	if flusher != nil {
		flusher.Flush()
	}
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	<-r.Context().Done()
}

func writeGoalCheckRejection(w http.ResponseWriter, model string) {
	writeSSE(w, []map[string]any{
		chatChunk(model, map[string]any{
			"role": "assistant",
			"tool_calls": []any{map[string]any{
				"index": 0, "id": "call_goal_reject", "type": "function",
				"function": map[string]any{"name": "deactivate_agent", "arguments": ""},
			}},
		}, ""),
		chatChunk(model, map[string]any{
			"tool_calls": []any{map[string]any{
				"index": 0,
				"function": map[string]any{
					"arguments": `{"prompt":"tests still failing"}`,
				},
			}},
		}, ""),
		chatChunk(model, map[string]any{}, "tool_calls"),
	})
}

func setupGoalCheckLoopTest(t *testing.T, mode goalCheckTestMode) (*goalCheckTestServer, *storageStructs.Chats, <-chan AIResponse, *Object) {
	t.Helper()
	setupConfigForTest()
	ensureLoopTestTools(t)

	srv := &goalCheckTestServer{mode: mode, hangStarted: make(chan struct{}, 1)}
	httpSrv := httptest.NewServer(srv)
	t.Cleanup(httpSrv.Close)

	config.GlobalConfig.Model.Models[1] = cfgStruct.ModelConfig{
		ModelName:   "test-chat",
		ModelID:     "test-chat",
		ProviderURL: httpSrv.URL,
		ProviderKey: "test-key",
	}

	db := setupTestDB(t)
	t.Cleanup(func() { _ = u.Unwrap(db.DB()).Close() })
	// goal-check 的全局 PreHook 会读 sub_agents / traces；补齐表结构，避免测试日志刷错误。
	if err := db.AutoMigrate(&storageStructs.SubAgents{}, &storageStructs.Traces{}); err != nil {
		t.Fatalf("migrate goal-check tables: %v", err)
	}
	chat := createTestChat(db, t)
	chat.Root = t.TempDir()
	if err := chat.SaveGoal("all tests pass"); err != nil {
		t.Fatalf("seed goal: %v", err)
	}

	events := make(chan AIResponse, 256)
	loopObj := New(chat)
	loopObj.SetCallback(func(resp AIResponse) {
		select {
		case events <- resp:
		case <-loopObj.Done():
		}
	})
	go loopObj.Start(context.Background())
	t.Cleanup(loopObj.Cancel)
	time.Sleep(100 * time.Millisecond)
	return srv, chat, events, loopObj
}

// waitLoopStop 等待本轮真正结束（StopReasonModel），返回期间收到的全部事件。
func waitLoopStop(t *testing.T, events <-chan AIResponse, timeout time.Duration) []AIResponse {
	t.Helper()
	deadline := time.After(timeout)
	var got []AIResponse
	for {
		select {
		case resp := <-events:
			got = append(got, resp)
			switch resp.StopReason {
			case StopReasonModel:
				return got
			case StopReasonError:
				t.Fatalf("loop error: %v", resp.Error)
			}
		case <-deadline:
			t.Fatalf("timeout waiting for StopReasonModel (events=%d)", len(got))
		}
	}
}

func TestLoopGoalCheckRejectThenPass(t *testing.T) {
	srv, chat, events, loopObj := setupGoalCheckLoopTest(t, goalCheckRejectThenPass)

	if err := loopObj.Chat("do the work", nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	waitLoopStop(t, events, 15*time.Second)

	mainReqs, goalReqs := srv.counts()
	if mainReqs != 2 {
		t.Fatalf("main agent requests = %d, want 2", mainReqs)
	}
	// 打回后必须直接回到主 agent：旧实现会带着校验代理再请求一轮。
	if goalReqs != 2 {
		t.Fatalf("goal-check requests = %d, want 2", goalReqs)
	}
	if _, ok := chat.TemporyDataOfSession[storageStructs.TempKeyGoalCheckRejected]; ok {
		t.Fatal("rejection marker must be consumed")
	}
	if chat.CurrentAgentID != "" {
		t.Fatalf("goal-check agent must be cleared, got %q", chat.CurrentAgentID)
	}
	// 校验通过 = 任务完成：goal 必须清空（内存 + DB）。
	if chat.Goal != "" {
		t.Fatalf("goal must be cleared after task completion, got %q", chat.Goal)
	}
	var persistedGoal string
	if err := chat.DB.Model(&storageStructs.Chats{}).Where("id = ?", chat.ID).
		Pluck("goal", &persistedGoal).Error; err != nil {
		t.Fatalf("query persisted goal: %v", err)
	}
	if persistedGoal != "" {
		t.Fatalf("persisted goal must be cleared after task completion, got %q", persistedGoal)
	}

	mainBodies, goalBodies := srv.bodies()
	if len(goalBodies) < 1 || !strings.Contains(goalBodies[0], "attempt 1") {
		t.Fatalf("goal-check did not receive the main agent's final message: %s", goalBodies)
	}
	// 第二轮主 agent 请求必须带上打回理由（SystemPrompt 末尾注入）。
	if len(mainBodies) < 2 ||
		!strings.Contains(mainBodies[1], "[goal-check rejected]") ||
		!strings.Contains(mainBodies[1], "tests still failing") {
		t.Fatalf("rejection reason not injected into the next main agent request: %s", mainBodies)
	}
}

func TestLoopGoalCheckPassFirstTry(t *testing.T) {
	srv, chat, events, loopObj := setupGoalCheckLoopTest(t, goalCheckPassFirst)

	// 记录 goal 清空广播：任务完成后必须推送空快照，客户端才能清掉旧 goal。
	pushed := make(chan string, 4)
	chat.SetGoalPushFn(func(goal string) {
		select {
		case pushed <- goal:
		default:
		}
	})

	if err := loopObj.Chat("do the work", nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	waitLoopStop(t, events, 15*time.Second)

	mainReqs, goalReqs := srv.counts()
	if mainReqs != 1 || goalReqs != 1 {
		t.Fatalf("requests main=%d goal=%d, want 1/1", mainReqs, goalReqs)
	}
	if chat.CurrentAgentID != "" {
		t.Fatalf("goal-check agent must be cleared after pass, got %q", chat.CurrentAgentID)
	}
	if chat.SystemPrompt != "" {
		t.Fatalf("pass must not inject a rejection notice: %q", chat.SystemPrompt)
	}
	if chat.Goal != "" {
		t.Fatalf("goal must be cleared after pass, got %q", chat.Goal)
	}
	select {
	case goal := <-pushed:
		if goal != "" {
			t.Fatalf("cleared goal push = %q, want empty", goal)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("goal clear must be pushed to clients")
	}
}

func TestLoopGoalSessionEmptyResponseRetries(t *testing.T) {
	srv, chat, events, loopObj := setupGoalCheckLoopTest(t, goalCheckEmptyThenPass)

	if err := loopObj.Chat("do the work", nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	got := waitLoopStop(t, events, 15*time.Second)

	gotRetry := false
	for _, resp := range got {
		if resp.Retry != nil && resp.Retry.ErrorText == "empty response" {
			gotRetry = true
		}
	}
	if !gotRetry {
		t.Fatal("empty final response must emit a retry event")
	}
	mainReqs, goalReqs := srv.counts()
	if mainReqs != 2 {
		t.Fatalf("main agent requests = %d, want 2 (empty response retried)", mainReqs)
	}
	if goalReqs != 1 {
		t.Fatalf("goal-check requests = %d, want 1", goalReqs)
	}
	if chat.Goal != "" {
		t.Fatalf("goal must be cleared after retry + pass, got %q", chat.Goal)
	}
}

// waitLoopStopReason 等待本轮以指定原因结束（ESC 场景要接受 StopReasonUser）。
func waitLoopStopReason(t *testing.T, events <-chan AIResponse, timeout time.Duration, want StopReason) []AIResponse {
	t.Helper()
	deadline := time.After(timeout)
	var got []AIResponse
	for {
		select {
		case resp := <-events:
			got = append(got, resp)
			if resp.StopReason == want {
				return got
			}
			if resp.StopReason == StopReasonError {
				t.Fatalf("loop error: %v", resp.Error)
			}
		case <-deadline:
			t.Fatalf("timeout waiting for stop reason %v (events=%d)", want, len(got))
		}
	}
}

// TestLoopGoalCheckEscKeepsGoalAndReturnsToMain 目标校验请求进行中按 ESC：
// goal 必须保留，下一条用户消息必须由主 agent 处理（残留校验代理会让它变成校验轮），
// 之后目标校验通过才清空 goal。
func TestLoopGoalCheckEscKeepsGoalAndReturnsToMain(t *testing.T) {
	srv, chat, events, loopObj := setupGoalCheckLoopTest(t, goalCheckHangFirst)

	if err := loopObj.Chat("do the work", nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	select {
	case <-srv.hangStarted:
	case <-time.After(15 * time.Second):
		t.Fatal("goal-check request never started")
	}

	loopObj.Stop()
	waitLoopStopReason(t, events, 10*time.Second, StopReasonUser)
	if strings.TrimSpace(chat.Goal) == "" {
		t.Fatal("ESC must keep the goal")
	}

	mainBefore, goalBefore := srv.counts()
	if err := loopObj.Chat("any new prompt", nil); err != nil {
		t.Fatalf("Chat 2: %v", err)
	}
	waitLoopStop(t, events, 15*time.Second)

	mainAfter, goalAfter := srv.counts()
	// 关键断言：新提示词必须产生一次主 agent 请求。修复前残留的校验代理会让这一轮
	// 直接以校验代理身份请求，main 计数不变。
	if mainAfter != mainBefore+1 {
		t.Fatalf("main agent requests %d → %d, want exactly one main request for the new prompt (goal %d → %d, agent=%q)",
			mainBefore, mainAfter, goalBefore, goalAfter, chat.CurrentAgentID)
	}
	// 主 agent 完成后重新校验并通过 → goal 被清空。
	if goalAfter != goalBefore+1 {
		t.Fatalf("goal-check requests %d → %d, want exactly one re-check", goalBefore, goalAfter)
	}
	if chat.CurrentAgentID != "" {
		t.Fatalf("agent must be back to main after the pass, got %q", chat.CurrentAgentID)
	}
	if chat.Goal != "" {
		t.Fatalf("goal must be cleared once the check passes, got %q", chat.Goal)
	}
}

// TestLoopGoalCheckRejectionsKeepExecuting 目标永远无法通过时，每次打回都必须真正执行
// deactivate_agent（切回主 agent 并继续）。修复前相同的 deactivate_agent 调用在连续
// 16 次后被工具调用循环检测跳过，校验代理再也不会被清除，goal 会话又不受
// MaxCallCount 限制 → 无限重启校验轮、主 agent 计数原地不动。
func TestLoopGoalCheckRejectionsKeepExecuting(t *testing.T) {
	srv, chat, events, loopObj := setupGoalCheckLoopTest(t, goalCheckRejectAlways)

	if err := loopObj.Chat("do the work", nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}

	// 超过循环检测阈值（16）两轮，确保「打回 → 主 agent → 再打回」一直推进。
	const wantRounds = 18
	deadline := time.Now().Add(60 * time.Second)
	for {
		mainReqs, goalReqs := srv.counts()
		if mainReqs >= wantRounds && goalReqs >= wantRounds {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("goal-check rejections stopped making progress: main=%d goal=%d state=%v agent=%q",
				mainReqs, goalReqs, chat.GetState(), chat.CurrentAgentID)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 进度本身就是判据：一旦 deactivate_agent 被判为循环（跳过执行），校验代理再也
	// 清不掉，主 agent 计数会停在上面的阈值处，旧实现即在此超时（见上面的 deadline）。

	loopObj.Stop()
	waitLoopStopReason(t, events, 30*time.Second, StopReasonUser)
	if strings.TrimSpace(chat.Goal) == "" {
		t.Fatal("ESC must keep the goal")
	}
}
