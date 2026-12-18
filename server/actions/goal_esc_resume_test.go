package actions

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cxykevin/alkaid0/config"
	cfgStructs "github.com/cxykevin/alkaid0/config/structs"
	storageStructs "github.com/cxykevin/alkaid0/storage/structs"
	"github.com/cxykevin/alkaid0/ui/state"
	u "github.com/cxykevin/alkaid0/utils"
)

// goal 会话的服务端行为回归：
//   - goal-check 期间 ESC，下一条提示词必须由主 agent 处理（不触发子代理总结）；
//   - 进程在回合中途崩溃后 resume，未完成的 goal 交回主 agent 继续。

type goalServerMode int

const (
	// goalModeHangFirst 首个 goal-check 吐一段后挂住，直到客户端取消（模拟 ESC）。
	goalModeHangFirst goalServerMode = iota
	// goalModePass goal-check 直接通过。
	goalModePass
)

type goalTestServer struct {
	mode goalServerMode

	goalStarted chan struct{}

	mu         sync.Mutex
	mainReqs   int
	goalReqs   int
	mainBodies []string
}

func (s *goalTestServer) counts() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mainReqs, s.goalReqs
}

func (s *goalTestServer) firstMainBody() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.mainBodies) == 0 {
		return ""
	}
	return s.mainBodies[0]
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

func textChunks(text string) []map[string]any {
	return []map[string]any{
		{"id": "c", "object": "chat.completion.chunk", "created": 1, "model": "m", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": text}}}},
		{"id": "c", "object": "chat.completion.chunk", "created": 1, "model": "m", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}},
	}
}

func (s *goalTestServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(body, &req)
	system := ""
	if len(req.Messages) > 0 {
		if sv, ok := req.Messages[0].Content.(string); ok {
			system = sv
		}
	}
	isGoalCheck := strings.Contains(system, "internal goal checker")

	s.mu.Lock()
	if isGoalCheck {
		s.goalReqs++
	} else {
		s.mainReqs++
		s.mainBodies = append(s.mainBodies, string(body))
	}
	n := s.goalReqs
	mainN := s.mainReqs
	s.mu.Unlock()

	if isGoalCheck && s.mode == goalModeHangFirst && n == 1 {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		flusher, _ := w.(http.Flusher)
		data, _ := json.Marshal(map[string]any{"id": "c", "object": "chat.completion.chunk", "created": 1, "model": "m",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": "checking"}}}})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case s.goalStarted <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		return
	}
	if isGoalCheck {
		writeSSE(w, textChunks("PASS"))
		return
	}
	writeSSE(w, textChunks(fmt.Sprintf("done-%d", mainN)))
}

// goalTestEnv 一次 server 层测试的公共装配（全局状态重置 + 假 OpenAI 服务 + 会话）。
type goalTestEnv struct {
	t         *testing.T
	server    *goalTestServer
	sessionID string
	cwd       string
	connID    uint64
	obj       *sessionObj
	updates   chan map[string]any
}

func newGoalTestEnv(t *testing.T, mode goalServerMode) *goalTestEnv {
	t.Helper()
	setupConfigForTest()
	config.GlobalConfig.Agent.MaxCallCount = 100
	config.GlobalConfig.Agent.DisablePromptPreprocess = true

	// 清理全局状态，避免与其他测试互相影响。
	sessions = map[string]*sessionObj{}
	sessLock = &sync.Mutex{}
	connCallMap = map[uint64]func(string, any, *string) error{}
	connCallLock = &sync.Mutex{}
	sessionConnMap = map[string][]uint64{}
	sessionConnLock = &sync.Mutex{}
	bindedSessionOnConn = map[uint64][]string{}
	bindedSessionOnConnMu = &sync.Mutex{}
	agentCallList = map[string]map[string]func(){}

	const connID = uint64(9402)
	env := &goalTestEnv{
		t:       t,
		server:  &goalTestServer{mode: mode, goalStarted: make(chan struct{}, 1)},
		updates: make(chan map[string]any, 4096),
		connID:  connID,
	}
	call := func(method string, data any, id *string) error {
		if method == "session/update" {
			if m, ok := data.(SessionUpdate); ok {
				raw, _ := json.Marshal(m.Update)
				var got map[string]any
				_ = json.Unmarshal(raw, &got)
				select {
				case env.updates <- got:
				default:
				}
			}
		}
		return nil
	}
	connCallMap[connID] = call
	clientConnCapsMu.Lock()
	clientConnCaps[connID] = u.H{msgQueueCapability: map[string]any{}}
	clientConnCapsMu.Unlock()
	t.Cleanup(func() {
		clientConnCapsMu.Lock()
		delete(clientConnCaps, connID)
		clientConnCapsMu.Unlock()
	})

	httpSrv := httptest.NewServer(env.server)
	t.Cleanup(httpSrv.Close)
	config.GlobalConfig.Model.Models[1] = cfgStructs.ModelConfig{
		ModelName:   "test-chat",
		ModelID:     "test-chat",
		ProviderURL: httpSrv.URL,
		ProviderKey: "test-key",
	}

	tmpDir, err := os.MkdirTemp("", "alk_goal_test_")
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	resp, err := SessionNew(SessionNewRequest{Cwd: tmpDir}, call, connID)
	if err != nil {
		t.Fatalf("SessionNew: %v", err)
	}
	env.sessionID = resp.SessionID
	cwd, _, err := sessionID2Cwd(resp.SessionID)
	if err != nil {
		t.Fatalf("sessionID2Cwd: %v", err)
	}
	env.cwd = cwd
	obj, ok := lookupSession(resp.SessionID)
	if !ok {
		t.Fatal("session missing after SessionNew")
	}
	env.obj = obj
	if err := obj.session.SaveGoal("all tests pass"); err != nil {
		t.Fatalf("save goal: %v", err)
	}
	// 预置 AI 标题：end_turn 且标题为空时 loop 回调会启动异步 generateTitle，它在测试
	// 返回后仍在读全局配置，与下一个测试的 setupConfigForTest 写全局配置构成数据竞争
	// （macOS CI 的 -race 抓到这里）。标题非空即跳过该分支，与本测试关注的 goal 无关。
	if err := obj.session.DB.Model(&storageStructs.Chats{}).
		Where("id = ?", obj.session.ID).Update("ai_title", "goal test").Error; err != nil {
		t.Fatalf("seed ai_title: %v", err)
	}
	obj.session.AITitle = "goal test"
	t.Cleanup(func() {
		if _, ok := lookupSession(env.sessionID); ok {
			closeSession(env.sessionID)
		}
	})
	return env
}

// waitStop 等待指定 stopReason 的 idle 状态广播。
func (env *goalTestEnv) waitStop(reason string, timeout time.Duration) {
	env.t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-env.updates:
			if ev["sessionUpdate"] != "state_update" {
				continue
			}
			if ev["state"] == "idle" && ev["stopReason"] == reason {
				return
			}
		case <-deadline:
			env.t.Fatalf("no idle(%s) within %v; state=%v agent=%q",
				reason, timeout, env.obj.session.GetState(), env.obj.session.CurrentAgentID)
		}
	}
}

func (env *goalTestEnv) prompt(text string) {
	env.t.Helper()
	if _, err := SessionPrompt(SessionPromptRequest{
		SessionID: env.sessionID,
		Prompt:    []u.H{{"type": "text", "text": text}},
	}, connCallMap[env.connID], env.connID); err != nil {
		env.t.Fatalf("SessionPrompt(%q): %v", text, err)
	}
}

// truncateForLog 截断日志里的长文本（失败信息用）。
func truncateForLog(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

// TestGoalCheckEscThenPromptRunsAsMainAgent ESC 打断 goal-check 后输入新提示词：
// 不得再走子代理停用（不写回传消息、不发起总结），且新回合必须是主 agent。
func TestGoalCheckEscThenPromptRunsAsMainAgent(t *testing.T) {
	env := newGoalTestEnv(t, goalModeHangFirst)
	connID := env.connID
	call := connCallMap[connID]

	env.prompt("do the work")
	select {
	case <-env.server.goalStarted:
	case <-time.After(15 * time.Second):
		t.Fatal("goal-check never started")
	}

	if _, err := SessionCancel(SessionCancelRequest{SessionID: env.sessionID}, call, connID); err != nil {
		t.Fatalf("SessionCancel: %v", err)
	}
	env.waitStop("cancelled", 10*time.Second)
	if strings.TrimSpace(env.obj.session.Goal) == "" {
		t.Fatal("ESC must keep the goal")
	}

	mainBefore, _ := env.server.counts()
	env.prompt("any new prompt")
	env.waitStop("end_turn", 15*time.Second)
	mainAfter, _ := env.server.counts()
	if mainAfter != mainBefore+1 {
		t.Fatalf("main agent requests %d → %d: new prompt after ESC was not handled by the main agent (agent=%q)",
			mainBefore, mainAfter, env.obj.session.CurrentAgentID)
	}

	var handOff int64
	if err := env.obj.session.DB.Model(&storageStructs.Messages{}).
		Where("chat_id = ? AND delta = ?", env.obj.session.ID, "<| user stopped subagent |>").
		Count(&handOff).Error; err != nil {
		t.Fatalf("count hand-off messages: %v", err)
	}
	if handOff != 0 {
		t.Fatalf("ESC on an internal goal-check must not write a subagent hand-off message, got %d", handOff)
	}
}

// TestInterruptedGoalContinuesOnResume 模拟进程在回合中途被杀（状态停在 ToolCalling、
// goal 未完成），重启后 resume：主 agent 必须被自动唤醒继续该目标。
func TestInterruptedGoalContinuesOnResume(t *testing.T) {
	env := newGoalTestEnv(t, goalModePass)
	connID := env.connID
	call := connCallMap[connID]

	// 崩溃现场：回合停在工具执行中（该状态会落库），goal 未完成。
	if err := env.obj.session.SaveState(state.StateToolCalling); err != nil {
		t.Fatalf("seed stale state: %v", err)
	}
	// 正常释放会停掉 loop 与队列 worker，但不会改写持久化状态——正是崩溃后重启看到的现场。
	closeSession(env.sessionID)
	if _, ok := lookupSession(env.sessionID); ok {
		t.Fatal("session should be released to simulate a restarted process")
	}

	if _, err := SessionResume(SessionResumeRequest{Cwd: env.cwd, SessionID: env.sessionID}, call, connID); err != nil {
		t.Fatalf("SessionResume: %v", err)
	}
	reloaded, ok := lookupSession(env.sessionID)
	if !ok {
		t.Fatal("session should be registered after cold restore")
	}
	env.obj = reloaded

	env.waitStop("end_turn", 20*time.Second)

	if mainReqs, _ := env.server.counts(); mainReqs == 0 {
		t.Fatal("resume did not continue the interrupted goal: no main agent request")
	}
	body := env.server.firstMainBody()
	if !strings.Contains(body, "was interrupted before it finished") {
		t.Fatalf("continuation turn must tell the agent the previous turn was interrupted; body=%s",
			truncateForLog(body, 400))
	}
	// 续接之后目标校验通过 → goal 清空；关键是它确实跑完了一轮而不是停在陈旧状态。
	if got := reloaded.session.GetState(); got != state.StateIdle {
		t.Fatalf("state after continuation = %d, want idle", got)
	}
}
