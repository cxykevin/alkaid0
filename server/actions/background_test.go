package actions

import (
	"sync"
	"testing"

	"github.com/cxykevin/alkaid0/storage/structs"
	u "github.com/cxykevin/alkaid0/utils"
)

// captureBackgroundEvent 从一条 session/update 中取出 background 快照事件。
func captureBackgroundEvent(su SessionUpdate) (bool, bool) {
	h, ok := su.Update.(u.H)
	if !ok {
		return false, false
	}
	if h["sessionUpdate"] != backgroundUpdateName {
		return false, false
	}
	background, ok := h["background"].(bool)
	return background, ok
}

// TestBackgroundCommandPushesUpdate /background on|off 修改标志后应主动推送快照。
func TestBackgroundCommandPushesUpdate(t *testing.T) {
	obj := &sessionObj{cwd: "/tmp/test_background_push", id: 88882}
	sessionID := cwd2SessionID(obj.cwd, obj.id)

	var mu sync.Mutex
	var events []bool
	registerCaptureConn(t, 7712, sessionID, func(su SessionUpdate) {
		if background, ok := captureBackgroundEvent(su); ok {
			mu.Lock()
			events = append(events, background)
			mu.Unlock()
		}
	})

	cmd, ok := commandMaps["/background"]
	if !ok {
		t.Fatal("/background command not registered")
	}

	if _, err := cmd.Function(obj, "on"); err != nil {
		t.Fatalf("/background on error = %v", err)
	}
	if !obj.background.Load() {
		t.Error("background should be true after /background on")
	}

	// 幂等：再次 on 仍推一次当前状态，客户端可据此纠正丢失的快照。
	if _, err := cmd.Function(obj, "on"); err != nil {
		t.Fatalf("/background on error = %v", err)
	}

	if _, err := cmd.Function(obj, "off"); err != nil {
		t.Fatalf("/background off error = %v", err)
	}
	if obj.background.Load() {
		t.Error("background should be false after /background off")
	}

	mu.Lock()
	got := append([]bool(nil), events...)
	mu.Unlock()
	want := []bool{true, true, false}
	if len(got) != len(want) {
		t.Fatalf("pushed background events = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("event[%d] = %v, want %v", i, got[i], want[i])
		}
	}
}

// TestBackgroundPushToConn 建连补推使用连接级 call，且会话不存在时安全跳过。
func TestBackgroundPushToConn(t *testing.T) {
	sessLock.Lock()
	oldSessions := sessions
	sessions = map[string]*sessionObj{}
	sessLock.Unlock()
	t.Cleanup(func() {
		sessLock.Lock()
		sessions = oldSessions
		sessLock.Unlock()
	})

	obj := &sessionObj{cwd: "/tmp/test_background_conn", id: 88883}
	obj.background.Store(true)
	sessionID := cwd2SessionID(obj.cwd, obj.id)
	sessLock.Lock()
	sessions[sessionID] = obj
	sessLock.Unlock()

	var mu sync.Mutex
	var got []bool
	call := func(method string, params any, _ *string) error {
		if method != "session/update" {
			return nil
		}
		su, ok := params.(SessionUpdate)
		if !ok {
			return nil
		}
		if background, ok := captureBackgroundEvent(su); ok {
			mu.Lock()
			got = append(got, background)
			mu.Unlock()
		}
		return nil
	}

	sess := &structs.Chats{}
	pushBackgroundToConn(sessionID, call, sess)
	// 会话不存在（冷加载失败等）时不应 panic 或发送任何事件。
	pushBackgroundToConn("sess_99999:/nonexistent", call, sess)
	// call 为 nil 时直接跳过。
	pushBackgroundToConn(sessionID, nil, sess)

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || !got[0] {
		t.Fatalf("pushed background events = %v, want [true]", got)
	}
}

// TestBackgroundCapabilityDeclared 服务端应在 initialize 能力中声明后台模式推送。
func TestBackgroundCapabilityDeclared(t *testing.T) {
	if _, ok := AgentCapabilities["alk.cxykevin.top/background"]; !ok {
		t.Error("AgentCapabilities 缺少 alk.cxykevin.top/background")
	}
}

// TestBackgroundFlagConcurrentAccess 验证 background 标志的并发读写安全
// （回归普通 bool 字段被多个 goroutine 同时读写的数据竞争）。
func TestBackgroundFlagConcurrentAccess(t *testing.T) {
	obj := &sessionObj{}
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Add(2)
		go func(v bool) {
			defer wg.Done()
			obj.background.Store(v)
		}(i%2 == 0)
		go func() {
			defer wg.Done()
			_ = obj.background.Load()
		}()
	}
	wg.Wait()
}
