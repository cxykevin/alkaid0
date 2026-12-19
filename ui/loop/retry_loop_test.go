package loop

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cxykevin/alkaid0/config"
	cfgStruct "github.com/cxykevin/alkaid0/config/structs"
	storageStructs "github.com/cxykevin/alkaid0/storage/structs"
	u "github.com/cxykevin/alkaid0/utils"
)

func waitLoopStopError(t *testing.T, events <-chan AIResponse, timeout time.Duration) []AIResponse {
	t.Helper()
	deadline := time.After(timeout)
	var got []AIResponse
	for {
		select {
		case resp := <-events:
			got = append(got, resp)
			switch resp.StopReason {
			case StopReasonError:
				return got
			case StopReasonModel:
				t.Fatal("loop finished successfully, want StopReasonError")
			}
		case <-deadline:
			t.Fatalf("timeout waiting for StopReasonError (events=%d)", len(got))
		}
	}
}

func countRetries(events []AIResponse) int {
	n := 0
	for _, resp := range events {
		if resp.Retry != nil {
			n++
		}
	}
	return n
}

// 未设置 goal 的会话必须保持 3 次重试上限（首次请求 + 3 次重试）。
func TestLoopRetryLimitedWithoutGoal(t *testing.T) {
	setupConfigForTest()
	ensureLoopTestTools(t)

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "temporary failure", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	config.GlobalConfig.Model.Models[1] = cfgStruct.ModelConfig{
		ModelName:   "test-chat",
		ModelID:     "test-chat",
		ProviderURL: srv.URL,
		ProviderKey: "test-key",
	}

	db := setupTestDB(t)
	t.Cleanup(func() { _ = u.Unwrap(db.DB()).Close() })
	// 请求构建时的全局 PreHook 会读 sub_agents / traces，补齐表结构避免刷错误日志。
	if err := db.AutoMigrate(&storageStructs.SubAgents{}, &storageStructs.Traces{}); err != nil {
		t.Fatalf("migrate loop test tables: %v", err)
	}
	chat := createTestChat(db, t)
	chat.Root = t.TempDir()

	events := make(chan AIResponse, 64)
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

	if err := loopObj.Chat("do the work", nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	got := waitLoopStopError(t, events, 20*time.Second)

	if n := requests.Load(); n != int32(maxRetries+1) {
		t.Fatalf("requests = %d, want %d", n, maxRetries+1)
	}
	retries := 0
	for _, resp := range got {
		if resp.Retry != nil {
			retries++
		}
	}
	if retries != maxRetries {
		t.Fatalf("retry events = %d, want %d", retries, maxRetries)
	}
}

// goal 会话虽然无限重试，但余额/额度类错误必须立刻终止，不能永久空转。
func TestLoopGoalFatalErrorStopsRetry(t *testing.T) {
	setupConfigForTest()
	ensureLoopTestTools(t)

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		if n == 1 {
			http.Error(w, "temporary failure", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = w.Write([]byte(`{"error":{"message":"Insufficient Balance"}}`))
	}))
	t.Cleanup(srv.Close)

	config.GlobalConfig.Model.Models[1] = cfgStruct.ModelConfig{
		ModelName:   "test-chat",
		ModelID:     "test-chat",
		ProviderURL: srv.URL,
		ProviderKey: "test-key",
	}

	db := setupTestDB(t)
	t.Cleanup(func() { _ = u.Unwrap(db.DB()).Close() })
	if err := db.AutoMigrate(&storageStructs.SubAgents{}, &storageStructs.Traces{}); err != nil {
		t.Fatalf("migrate loop test tables: %v", err)
	}
	chat := createTestChat(db, t)
	chat.Root = t.TempDir()
	if err := chat.SaveGoal("all tests pass"); err != nil {
		t.Fatalf("seed goal: %v", err)
	}

	events := make(chan AIResponse, 64)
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

	if err := loopObj.Chat("do the work", nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	got := waitLoopStopError(t, events, 20*time.Second)

	if n := requests.Load(); n != 2 {
		t.Fatalf("requests = %d, want 2 (one 500 retry, then fatal stop)", n)
	}
	retries := 0
	for _, resp := range got {
		if resp.Retry != nil {
			retries++
		}
	}
	if retries != 1 {
		t.Fatalf("retry events = %d, want 1", retries)
	}
	var lastErr string
	for _, resp := range got {
		if resp.StopReason == StopReasonError && resp.Error != nil {
			lastErr = resp.Error.Error()
		}
	}
	if !strings.Contains(lastErr, "Insufficient Balance") {
		t.Fatalf("final error = %q, want Insufficient Balance", lastErr)
	}
	// 未通过 goal-check（请求失败）不算任务完成，goal 必须保留供用户继续。
	if chat.Goal != "all tests pass" {
		t.Fatalf("goal must survive fatal error, got %q", chat.Goal)
	}
}

// thinking-only 分片已经到达后断流（unexpected EOF）属于可重试的运行时异常：
// 仍然进入重试循环，第二次成功即可正常收尾。
func TestLoopRetryThinkingOnlyUnexpectedEOF(t *testing.T) {
	setupConfigForTest()
	ensureLoopTestTools(t)

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = w.Write([]byte("data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"thinking...\"}}]}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			// 不发送 [DONE] 直接断流：SimpleOpenAIRequest 返回 unexpected EOF。
			return
		}
		_, _ = w.Write([]byte("data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	t.Cleanup(srv.Close)

	config.GlobalConfig.Model.Models[1] = cfgStruct.ModelConfig{
		ModelName:   "test-chat",
		ModelID:     "test-chat",
		ProviderURL: srv.URL,
		ProviderKey: "test-key",
	}

	db := setupTestDB(t)
	t.Cleanup(func() { _ = u.Unwrap(db.DB()).Close() })
	if err := db.AutoMigrate(&storageStructs.SubAgents{}, &storageStructs.Traces{}); err != nil {
		t.Fatalf("migrate loop test tables: %v", err)
	}
	chat := createTestChat(db, t)
	chat.Root = t.TempDir()

	events := make(chan AIResponse, 64)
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

	if err := loopObj.Chat("do the work", nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	got := waitLoopStop(t, events, 20*time.Second)

	if n := requests.Load(); n != 2 {
		t.Fatalf("requests = %d, want 2 (unexpected EOF should retry)", n)
	}
	if countRetries(got) != 1 {
		t.Fatalf("retry events = %d, want 1", countRetries(got))
	}
	if got[len(got)-1].StopReason != StopReasonModel {
		t.Fatalf("stop reason = %v, want StopReasonModel (err=%v)", got[len(got)-1].StopReason, got[len(got)-1].Error)
	}
}

// 流中收到正文后上游返回 SSE error：API error: Upstream stream interrupted before completion.
// 应重试而不是立即终止；已收到的部分消息保留不删除。
func TestLoopRetryUpstreamStreamInterrupted(t *testing.T) {
	setupConfigForTest()
	ensureLoopTestTools(t)

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = w.Write([]byte("data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"half\"}}]}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			_, _ = w.Write([]byte("data: {\"error\":{\"message\":\"Upstream stream interrupted before completion.\"}}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			return
		}
		_, _ = w.Write([]byte("data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	t.Cleanup(srv.Close)

	config.GlobalConfig.Model.Models[1] = cfgStruct.ModelConfig{
		ModelName:   "test-chat",
		ModelID:     "test-chat",
		ProviderURL: srv.URL,
		ProviderKey: "test-key",
	}

	db := setupTestDB(t)
	t.Cleanup(func() { _ = u.Unwrap(db.DB()).Close() })
	if err := db.AutoMigrate(&storageStructs.SubAgents{}, &storageStructs.Traces{}); err != nil {
		t.Fatalf("migrate loop test tables: %v", err)
	}
	chat := createTestChat(db, t)
	chat.Root = t.TempDir()

	events := make(chan AIResponse, 64)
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

	if err := loopObj.Chat("do the work", nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	got := waitLoopStop(t, events, 20*time.Second)

	if n := requests.Load(); n != 2 {
		t.Fatalf("requests = %d, want 2 (upstream interrupted should retry)", n)
	}
	if countRetries(got) != 1 {
		t.Fatalf("retry events = %d, want 1", countRetries(got))
	}
	if got[len(got)-1].StopReason != StopReasonModel {
		t.Fatalf("stop reason = %v, want StopReasonModel (err=%v)", got[len(got)-1].StopReason, got[len(got)-1].Error)
	}
	var partialRows int64
	if err := db.Model(&storageStructs.Messages{}).Where("chat_id = ? AND delta = ?", chat.ID, "half").Count(&partialRows).Error; err != nil {
		t.Fatalf("count partial messages: %v", err)
	}
	if partialRows == 0 {
		t.Fatal("partial response message should be kept after retry")
	}
}

// 模型声明 finish_reason=tool_calls 但没有可解析的完整工具调用：重试并恢复。
func TestLoopRetryIncompleteToolCalls(t *testing.T) {
	setupConfigForTest()
	ensureLoopTestTools(t)

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = w.Write([]byte("data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial-tool\"}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		_, _ = w.Write([]byte("data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"recovered\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	t.Cleanup(srv.Close)

	config.GlobalConfig.Model.Models[1] = cfgStruct.ModelConfig{
		ModelName:   "test-chat",
		ModelID:     "test-chat",
		ProviderURL: srv.URL,
		ProviderKey: "test-key",
	}

	db := setupTestDB(t)
	t.Cleanup(func() { _ = u.Unwrap(db.DB()).Close() })
	if err := db.AutoMigrate(&storageStructs.SubAgents{}, &storageStructs.Traces{}); err != nil {
		t.Fatalf("migrate loop test tables: %v", err)
	}
	chat := createTestChat(db, t)
	chat.Root = t.TempDir()

	events := make(chan AIResponse, 64)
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

	if err := loopObj.Chat("do the work", nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	got := waitLoopStop(t, events, 20*time.Second)

	if n := requests.Load(); n != 2 {
		t.Fatalf("requests = %d, want 2 (incomplete tool calls should retry)", n)
	}
	if countRetries(got) != 1 {
		t.Fatalf("retry events = %d, want 1", countRetries(got))
	}
	if got[len(got)-1].StopReason != StopReasonModel {
		t.Fatalf("stop reason = %v, want StopReasonModel (err=%v)", got[len(got)-1].StopReason, got[len(got)-1].Error)
	}
	var partialRows int64
	if err := db.Model(&storageStructs.Messages{}).Where("chat_id = ? AND delta = ?", chat.ID, "partial-tool").Count(&partialRows).Error; err != nil {
		t.Fatalf("count partial messages: %v", err)
	}
	if partialRows == 0 {
		t.Fatal("partial response message should be kept after retry")
	}
}

// 非 goal 会话空响应可重试并恢复。
func TestLoopEmptyResponseRetriesAndRecovers(t *testing.T) {
	setupConfigForTest()
	ensureLoopTestTools(t)

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = w.Write([]byte("data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		_, _ = w.Write([]byte("data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	t.Cleanup(srv.Close)

	config.GlobalConfig.Model.Models[1] = cfgStruct.ModelConfig{
		ModelName:   "test-chat",
		ModelID:     "test-chat",
		ProviderURL: srv.URL,
		ProviderKey: "test-key",
	}

	db := setupTestDB(t)
	t.Cleanup(func() { _ = u.Unwrap(db.DB()).Close() })
	if err := db.AutoMigrate(&storageStructs.SubAgents{}, &storageStructs.Traces{}); err != nil {
		t.Fatalf("migrate loop test tables: %v", err)
	}
	chat := createTestChat(db, t)
	chat.Root = t.TempDir()

	events := make(chan AIResponse, 64)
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

	if err := loopObj.Chat("do the work", nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	got := waitLoopStop(t, events, 20*time.Second)

	if n := requests.Load(); n != 2 {
		t.Fatalf("requests = %d, want 2 (empty response should retry)", n)
	}
	if countRetries(got) != 1 {
		t.Fatalf("retry events = %d, want 1", countRetries(got))
	}
	if got[len(got)-1].StopReason != StopReasonModel {
		t.Fatalf("stop reason = %v, want StopReasonModel (err=%v)", got[len(got)-1].StopReason, got[len(got)-1].Error)
	}
}

// 非 goal 会话连续空响应：最多连续重试 3 次（首次 + 3 次重试）后以错误终止。
func TestLoopEmptyResponseRetryLimitedWithoutGoal(t *testing.T) {
	setupConfigForTest()
	ensureLoopTestTools(t)

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	t.Cleanup(srv.Close)

	config.GlobalConfig.Model.Models[1] = cfgStruct.ModelConfig{
		ModelName:   "test-chat",
		ModelID:     "test-chat",
		ProviderURL: srv.URL,
		ProviderKey: "test-key",
	}

	db := setupTestDB(t)
	t.Cleanup(func() { _ = u.Unwrap(db.DB()).Close() })
	if err := db.AutoMigrate(&storageStructs.SubAgents{}, &storageStructs.Traces{}); err != nil {
		t.Fatalf("migrate loop test tables: %v", err)
	}
	chat := createTestChat(db, t)
	chat.Root = t.TempDir()

	events := make(chan AIResponse, 64)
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

	if err := loopObj.Chat("do the work", nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	got := waitLoopStopError(t, events, 20*time.Second)

	if n := requests.Load(); n != int32(maxRetries+1) {
		t.Fatalf("requests = %d, want %d", n, maxRetries+1)
	}
	if countRetries(got) != maxRetries {
		t.Fatalf("retry events = %d, want %d", countRetries(got), maxRetries)
	}
	last := got[len(got)-1]
	if last.Error == nil || !strings.Contains(last.Error.Error(), "no response") {
		t.Fatalf("final error = %v, want no response", last.Error)
	}
}

// 流已开始后遇到不可重试的错误（非更可重试白名单）仍立即终止，不进入重试。
func TestLoopMidStreamNonRetryableErrorStops(t *testing.T) {
	setupConfigForTest()
	ensureLoopTestTools(t)

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"half\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"error\":{\"message\":\"invalid request schema\"}}\n\n"))
	}))
	t.Cleanup(srv.Close)

	config.GlobalConfig.Model.Models[1] = cfgStruct.ModelConfig{
		ModelName:   "test-chat",
		ModelID:     "test-chat",
		ProviderURL: srv.URL,
		ProviderKey: "test-key",
	}

	db := setupTestDB(t)
	t.Cleanup(func() { _ = u.Unwrap(db.DB()).Close() })
	if err := db.AutoMigrate(&storageStructs.SubAgents{}, &storageStructs.Traces{}); err != nil {
		t.Fatalf("migrate loop test tables: %v", err)
	}
	chat := createTestChat(db, t)
	chat.Root = t.TempDir()

	events := make(chan AIResponse, 64)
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

	if err := loopObj.Chat("do the work", nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	got := waitLoopStopError(t, events, 20*time.Second)

	if n := requests.Load(); n != 1 {
		t.Fatalf("requests = %d, want 1 (non-retryable mid-stream error must not retry)", n)
	}
	if countRetries(got) != 0 {
		t.Fatalf("retry events = %d, want 0", countRetries(got))
	}
}
