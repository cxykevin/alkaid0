package actions

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cxykevin/alkaid0/config"
	cfgStructs "github.com/cxykevin/alkaid0/config/structs"
	"github.com/cxykevin/alkaid0/context/codebase"
	"github.com/cxykevin/alkaid0/storage"
	"github.com/cxykevin/alkaid0/storage/structs"
	runTool "github.com/cxykevin/alkaid0/tools/tools/run"
	"github.com/cxykevin/alkaid0/tools/tools/trace"
	"github.com/cxykevin/alkaid0/ui/funcs"
	u "github.com/cxykevin/alkaid0/utils"
)

func waitWorkflowEventCount(t *testing.T, cwdPath string, chatID uint32, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		db, err := storage.InitStorage(filepath.Join(cwdPath, ".alkaid0"), "")
		if err != nil {
			t.Fatalf("InitStorage: %v", err)
		}
		var n int64
		_ = db.Model(&structs.WorkflowEvents{}).Where("chat_id = ?", chatID).Count(&n).Error
		_ = u.Unwrap(db.DB()).Close()
		if int(n) >= want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timeout waiting workflow events=%d", want)
}

// TestViewWorkflowInfoDoesNotStopRunningWorkflow 回归：查看 workflow 信息
// （workflow/status、terminal list/status、read @temp）是纯只读路径，不得
// 停止正在运行的 workflow job，也不得关闭其事件队列；查看前后事件仍继续落库广播。
//
// 同时模拟「查看大快照后客户端因单帧读上限断开连接」触发的延迟释放：
// 有运行中的 workflow 时必须重新调度，不能 stopWorkflowQueue + closeDB。
func TestViewWorkflowInfoDoesNotStopRunningWorkflow(t *testing.T) {
	sessLock.Lock()
	oldSessions := sessions
	sessions = map[string]*sessionObj{}
	sessLock.Unlock()
	dbLock.Lock()
	oldDbs := dbs
	dbs = map[string]*dbObj{}
	dbLock.Unlock()
	t.Cleanup(func() {
		sessLock.Lock()
		sessions = oldSessions
		sessLock.Unlock()
		dbLock.Lock()
		dbs = oldDbs
		dbLock.Unlock()
	})

	if config.GlobalConfig == nil {
		config.GlobalConfigSwap(cfgStructs.Config{})
	}
	tmpDir := t.TempDir()
	t.Cleanup(func() { _ = codebase.CloseDirectory(tmpDir) })
	db, err := storage.InitStorage(filepath.Join(tmpDir, ".alkaid0"), "")
	if err != nil {
		t.Fatalf("InitStorage: %v", err)
	}
	defer u.Unwrap(db.DB()).Close()
	chatID, err := funcs.CreateChat(db, false)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	sessionID := cwd2SessionID(tmpDir, chatID)
	id := chatID
	sess, err := loadSession(tmpDir, &id, true)
	if err != nil {
		t.Fatalf("loadSession: %v", err)
	}
	sessLock.Lock()
	obj := sessions[sessionID]
	sessLock.Unlock()
	if obj == nil || obj.session == nil {
		t.Fatal("session not registered")
	}
	if obj.indexDone != nil {
		select {
		case <-obj.indexDone:
		case <-time.After(10 * time.Second):
			t.Fatal("timeout waiting index")
		}
	}
	t.Cleanup(func() { closeSession(sessionID) })

	runID := "@temp/run/1"
	job, err := runTool.Default.Submit(context.Background(), &runTool.Request{
		SessionID:      chatID,
		AgentID:        "probe",
		ToolID:         "probe",
		Program:        "sleep",
		Args:           []string{"25"},
		WorkDir:        tmpDir,
		Workspace:      tmpDir,
		RunID:          runID,
		BackgroundKind: "workflow",
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if job.Status() != runTool.JobRunning {
		t.Fatalf("job not running: %s", job.Status())
	}
	defer func() { _ = runTool.Default.Kill(tmpDir, runID) }()

	// 广播捕获：工作流事件仍应到达连接（workflow 事件是 map 载荷，不是 SessionUpdate）
	var mu sync.Mutex
	var updates int
	connCallLock.Lock()
	connCallMap[71] = func(method string, update any, _ *string) error {
		if method != "session/update" {
			return nil
		}
		outer, ok := update.(map[string]any)
		if !ok {
			return nil
		}
		inner, ok := outer["update"].(map[string]any)
		if !ok {
			return nil
		}
		if ev, _ := inner["eventType"].(string); ev == "node" {
			mu.Lock()
			updates++
			mu.Unlock()
		}
		return nil
	}
	connCallLock.Unlock()
	sessionConnLock.Lock()
	sessionConnMap[sessionID] = append(sessionConnMap[sessionID], 71)
	sessionConnLock.Unlock()
	t.Cleanup(func() {
		connCallLock.Lock()
		delete(connCallMap, 71)
		connCallLock.Unlock()
		sessionConnLock.Lock()
		list := sessionConnMap[sessionID]
		for i, cid := range list {
			if cid == 71 {
				sessionConnMap[sessionID] = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(sessionConnMap[sessionID]) == 0 {
			delete(sessionConnMap, sessionID)
		}
		sessionConnLock.Unlock()
	})

	// 查看前：事件落库并广播
	sess.PushWorkflowEvent(runID, runTool.WorkflowEvent{Type: "node", Data: map[string]any{"nodeId": "n1"}})
	waitWorkflowEventCount(t, tmpDir, chatID, 1)

	// 查看资产信息（全部纯只读）
	if _, err := SessionWorkflowStatus(SessionWorkflowRequest{SessionID: sessionID, RunID: runID}, nil, 0); err != nil {
		t.Errorf("SessionWorkflowStatus: %v", err)
	}
	if _, err := SessionTerminalList(SessionTerminalListRequest{SessionID: sessionID}, nil, 0); err != nil {
		t.Errorf("SessionTerminalList: %v", err)
	}
	if _, err := SessionTerminalStatus(SessionTerminalStatusRequest{SessionID: sessionID, TerminalID: runID}, nil, 0); err != nil {
		t.Errorf("SessionTerminalStatus: %v", err)
	}
	_, _ = trace.TempObjectContent(sess, "@temp/run/1")

	// 查看后：事件继续落库与广播（只看查看之后新增的广播）
	mu.Lock()
	updates = 0
	mu.Unlock()
	sess.PushWorkflowEvent(runID, runTool.WorkflowEvent{Type: "node", Data: map[string]any{"nodeId": "n2"}})
	waitWorkflowEventCount(t, tmpDir, chatID, 2)
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		now := updates
		mu.Unlock()
		if now > 0 || time.Now().After(deadline) {
			if now <= 0 {
				t.Fatal("workflow event broadcast stalled after viewing info")
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 模拟断开连接（先解绑广播连接，再触发延迟释放）
	sessionConnLock.Lock()
	delete(sessionConnMap, sessionID)
	sessionConnLock.Unlock()
	connCallLock.Lock()
	delete(connCallMap, 71)
	connCallLock.Unlock()

	oldTimeout := config.GlobalConfig.Server.SessionTimeout
	config.GlobalConfig.Server.SessionTimeout = 1
	defer func() { config.GlobalConfig.Server.SessionTimeout = oldTimeout }()
	scheduleSessionRelease(sessionID)
	time.Sleep(1600 * time.Millisecond)

	if job.Status() != runTool.JobRunning {
		t.Fatalf("view/release stopped workflow job: %s", job.Status())
	}
	sessLock.Lock()
	_, still := sessions[sessionID]
	sessLock.Unlock()
	if !still {
		t.Fatal("session was released while workflow still running")
	}
	sess.PushWorkflowEvent(runID, runTool.WorkflowEvent{Type: "node", Data: map[string]any{"nodeId": "n3"}})
	waitWorkflowEventCount(t, tmpDir, chatID, 3)
}
