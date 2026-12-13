package actions

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cxykevin/alkaid0/storage/structs"
	runTool "github.com/cxykevin/alkaid0/tools/tools/run"
)

// 响应上限直接复用 workflowStatusFrameLimit：它是服务端 2 MiB 的单帧软预算
// （取客户端 4 MiB 读上限的一半留足包装余量，见 internal/acp/transport_desktop.go
// 的 defaultMaxRPCLine）；响应超过客户端上限会因 read limit exceeded 直接关闭连接。

// insertWorkflowWithEvents 写入一条 workflow 记录与 n 条事件；每条事件的
// payload/raw 都带一段 contentBytes 大小的消息，用于制造超大日志。
func insertWorkflowWithEvents(t *testing.T, cwd string, chatID uint32, runID string, n, contentBytes int) {
	t.Helper()
	db, err := loadDB(cwd)
	if err != nil {
		t.Fatalf("loadDB failed: %v", err)
	}
	defer closeDB(cwd)
	now := time.Now().UTC()
	if err := db.Create(&structs.Workflows{
		WorkflowID: runID, ChatID: chatID, RunID: workflowRunKey(chatID, runID), TerminalID: runID,
		Name: "demo", Status: "running", CurrentNode: "n1", CurrentAgent: "agent",
		GraphJSON:      `{"nodes":[{"id":"n1"}]}`,
		AgentStateJSON: `{"type":"agent","nodeId":"n1","state":"running"}`,
		LastSequence:   uint64(n), CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("insert workflow failed: %v", err)
	}
	if n == 0 {
		return
	}
	// 用大量 < 制造 JSON 转义膨胀（< 会被转义成 \u003c，6 字节/字符），
	// 按 payload/raw 原始长度估算预算的实现会在这里低估响应体积。
	content := strings.Repeat("<", contentBytes)
	events := make([]structs.WorkflowEvents, 0, n)
	for i := 1; i <= n; i++ {
		payload := fmt.Sprintf(`{"type":"node_log","nodeId":"n1","message":%q}`, content)
		events = append(events, structs.WorkflowEvents{
			WorkflowID:  workflowRunKey(chatID, runID),
			ChatID:      chatID,
			Sequence:    uint64(i),
			Type:        "node_log",
			NodeID:      "n1",
			PayloadJSON: payload,
			RawJSON:     payload,
			CreatedAt:   now,
		})
	}
	if err := db.CreateInBatches(&events, 100).Error; err != nil {
		t.Fatalf("insert workflow events failed: %v", err)
	}
}

// TestWorkflowStatusTrimsLogsToFrameLimit 验证事件日志超过预算时只返回最近的
// 一部分，且整个响应仍能装进客户端的单帧读上限（否则查看 workflow 信息会
// 把 ACP 连接打挂）。
func TestWorkflowStatusTrimsLogsToFrameLimit(t *testing.T) {
	cwd, chatID, _ := newWorkflowTestDB(t)
	db, err := loadDB(cwd)
	if err != nil {
		t.Fatalf("loadDB failed: %v", err)
	}
	defer closeDB(cwd)

	runID := runTool.NewRunID(cwd)
	const eventCount = 200
	insertWorkflowWithEvents(t, cwd, chatID, runID, eventCount, 16<<10)

	snap, err := workflowSnapshot(db, chatID, runID, "", true)
	if err != nil {
		t.Fatalf("workflowSnapshot failed: %v", err)
	}
	if !snap.LogsTruncated {
		t.Fatal("超预算日志应标记 LogsTruncated")
	}
	if len(snap.Logs) == 0 || len(snap.Logs) >= eventCount {
		t.Fatalf("logs = %d 条，期望 0 < len < %d", len(snap.Logs), eventCount)
	}
	last, ok := snap.Logs[len(snap.Logs)-1].(map[string]any)
	if !ok {
		t.Fatalf("log 条目类型 = %T", snap.Logs[len(snap.Logs)-1])
	}
	if got, _ := last["sequence"].(uint64); got != eventCount {
		t.Errorf("最后一条日志 sequence = %v，期望最新的 %d", last["sequence"], eventCount)
	}
	if snap.Workflow == nil || snap.Graph == nil || snap.AgentState == nil {
		t.Errorf("截断日志不应影响 workflow / graph / agentState: %+v", snap)
	}
	data, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snapshot failed: %v", err)
	}
	if len(data) >= workflowStatusFrameLimit {
		t.Fatalf("响应 %d 字节，超过客户端单帧读上限 %d", len(data), workflowStatusFrameLimit)
	}
	if got := workflowLastSequence(snap); got != eventCount {
		t.Errorf("lastSequence = %d，期望 %d", got, eventCount)
	}
}

// TestWorkflowStatusKeepsSmallLogs 验证小日志全量返回且不标记截断。
func TestWorkflowStatusKeepsSmallLogs(t *testing.T) {
	cwd, chatID, _ := newWorkflowTestDB(t)
	db, err := loadDB(cwd)
	if err != nil {
		t.Fatalf("loadDB failed: %v", err)
	}
	defer closeDB(cwd)

	runID := runTool.NewRunID(cwd)
	insertWorkflowWithEvents(t, cwd, chatID, runID, 3, 64)

	snap, err := workflowSnapshot(db, chatID, runID, "", true)
	if err != nil {
		t.Fatalf("workflowSnapshot failed: %v", err)
	}
	if snap.LogsTruncated {
		t.Error("小日志不应标记 LogsTruncated")
	}
	if len(snap.Logs) != 3 {
		t.Fatalf("logs = %d，期望 3", len(snap.Logs))
	}
}

// TestTrimWorkflowResponseDropsOversizedGraph 验证 graph 本身超过单帧预算时会被
// 省略（保留 workflow / agentState），并标记 graphTruncated，快照通知同样携带该标记。
func TestTrimWorkflowResponseDropsOversizedGraph(t *testing.T) {
	resp := SessionWorkflowStatusResponse{
		RunID: "r1", TerminalID: "r1", Status: "running",
		Workflow:   map[string]any{"runId": "r1"},
		Graph:      map[string]any{"nodes": strings.Repeat("n", 3<<20)},
		AgentState: map[string]any{"type": "agent", "state": "running"},
	}
	trimWorkflowResponse(&resp, workflowStatusFrameLimit)
	if resp.Graph != nil {
		t.Error("超大 graph 应被省略")
	}
	if !resp.GraphTruncated {
		t.Error("应标记 GraphTruncated")
	}
	if resp.AgentState == nil || resp.Workflow == nil {
		t.Error("省略 graph 不应影响 workflow / agentState")
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if len(raw) > workflowStatusFrameLimit {
		t.Fatalf("响应 %d 字节，超过单帧预算 %d", len(raw), workflowStatusFrameLimit)
	}
	note := workflowSnapshotNotification("sess_1", "r1", resp)
	if note["graphTruncated"] != true {
		t.Errorf("快照通知缺少 graphTruncated: %v", note["graphTruncated"])
	}
}

// TestWorkflowSnapshotTrimsOversizedGraph 验证持久化的超大 graph 在快照
// （withLogs=false）里也会被裁掉，保证运行中推送的 snapshot 帧不会超过客户端读上限。
func TestWorkflowSnapshotTrimsOversizedGraph(t *testing.T) {
	cwd, chatID, _ := newWorkflowTestDB(t)
	db, err := loadDB(cwd)
	if err != nil {
		t.Fatalf("loadDB failed: %v", err)
	}
	defer closeDB(cwd)

	runID := "run-big-graph"
	now := time.Now().UTC()
	graph := `{"nodes":[{"id":"` + strings.Repeat("x", 3<<20) + `"}]}`
	if err := db.Create(&structs.Workflows{
		WorkflowID: runID, ChatID: chatID, RunID: workflowRunKey(chatID, runID), TerminalID: runID,
		Name: "demo", Status: "running", CurrentNode: "n1",
		GraphJSON:      graph,
		AgentStateJSON: `{"type":"agent","nodeId":"n1","state":"running"}`,
		LastSequence:   1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("insert workflow failed: %v", err)
	}

	snap, err := workflowSnapshot(db, chatID, runID, "", false)
	if err != nil {
		t.Fatalf("workflowSnapshot failed: %v", err)
	}
	if !snap.GraphTruncated || snap.Graph != nil {
		t.Errorf("超大 graph 应被省略并标记，graph=%v truncated=%v", snap.Graph, snap.GraphTruncated)
	}
	if snap.Workflow == nil || snap.AgentState == nil {
		t.Error("省略 graph 不应影响 workflow / agentState")
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if len(raw) > workflowStatusFrameLimit {
		t.Fatalf("快照 %d 字节，超过单帧预算 %d", len(raw), workflowStatusFrameLimit)
	}
}
