package actions

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/cxykevin/alkaid0/storage/structs"
	"strings"
	"time"

	runTool "github.com/cxykevin/alkaid0/tools/tools/run"
	"gorm.io/gorm"
)

const workflowUpdatePrefix = "alk.cxykevin.top/session/terminal/workflow/update_"

// workflowSnapshotUpdate workflow 快照通知类型：与 workflow/status 响应同构，
// 在查询/推送 workflow 终端时附带推送（见 pushWorkflowSnapshot / broadcastWorkflowSnapshot）。
const workflowSnapshotUpdate = "alk.cxykevin.top/session/terminal/workflow/snapshot"

// workflowRunKey 生成 workflow 行/事件在库内的唯一键。
//
// run 序号按工作目录从 1 开始（@temp/run/1），不同项目/会话会重复，而
// workflows.run_id 有全局唯一索引、workflow_events 有 (workflow_id, sequence)
// 唯一索引。若直接以 run_id 落库：第二个项目的行会因 unique 冲突创建失败，
// 事件写入失败，随后按 run_id 的 Updates 还会改到第一个项目的行上（跨会话覆盖）。
// 因此库内统一存 "<chatID>:<runID>"，对外仍暴露原始 runID。
func workflowRunKey(chatID uint32, runID string) string {
	return strconv.FormatUint(uint64(chatID), 10) + ":" + runID
}

// workflowDisplayRunID 把库内存储键还原为对外暴露的 run ID；
// 兼容历史行（直接存原始 runID，没有会话前缀）。
func workflowDisplayRunID(chatID uint32, stored string) string {
	return strings.TrimPrefix(stored, strconv.FormatUint(uint64(chatID), 10)+":")
}

// workflowStoredRunIDs 返回某会话某 run 在库内可能使用的全部 run_id 值：
// 新格式的会话前缀键，以及历史裸 runID（冷升级兼容）。
func workflowStoredRunIDs(chatID uint32, runID string) []string {
	return []string{workflowRunKey(chatID, runID), runID}
}

func persistWorkflowEvent(sessionID, runID string, ev runTool.WorkflowEvent) {
	cwd, chatID, err := sessionID2Cwd(sessionID)
	if err != nil {
		return
	}
	db, err := loadDB(cwd)
	if err != nil {
		return
	}
	defer closeDB(cwd)
	// 行查询必须同时按 chat_id 过滤：run_id 在不同会话/项目间会重复。
	key := workflowRunKey(chatID, runID)
	var row structs.Workflows
	if db.Where("chat_id = ? AND run_id IN ?", chatID, workflowStoredRunIDs(chatID, runID)).First(&row).Error != nil {
		now := time.Now().UTC()
		row = structs.Workflows{WorkflowID: runID, ChatID: chatID, RunID: key, TerminalID: runID, Status: "running", CreatedAt: now, StartedAt: &now}
		_ = db.Create(&row).Error
	}
	row.LastSequence++
	payload, _ := json.Marshal(ev.Data)
	_ = db.Create(&structs.WorkflowEvents{WorkflowID: key, ChatID: chatID, Sequence: row.LastSequence, Type: ev.Type, NodeID: stringValue(ev.Data["nodeId"]), AgentIndex: intValue(ev.Data["agentIndex"]), PayloadJSON: string(payload), RawJSON: string(ev.Raw), CreatedAt: time.Now().UTC()}).Error
	updates := map[string]any{"last_sequence": row.LastSequence, "updated_at": time.Now().UTC()}
	if ev.Type == "graph" {
		updates["graph_json"] = string(payload)
	}
	if ev.Type == "node" || ev.Type == "agent" {
		updates["agent_state_json"] = string(payload)
		updates["current_node"] = stringValue(ev.Data["nodeId"])
	}
	if row.TerminalID == "" {
		// 历史行没有 terminal_id（该列此前从不写入，status 响应里的 terminalId
		// 因此恒为空）。run 与 terminal 使用同一个统一 ID（@temp/run/<n>），这里补齐。
		updates["terminal_id"] = runID
		row.TerminalID = runID
	}
	_ = db.Model(&structs.Workflows{}).Where("chat_id = ? AND run_id = ?", chatID, row.RunID).Updates(updates).Error
}

func stringValue(v any) string { s, _ := v.(string); return s }
func intValue(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case string:
		i, _ := strconv.Atoi(n)
		return i
	}
	return 0
}

// broadcastWorkflowEvent 落库并广播一条 workflow 事件（由会话队列的 worker 顺序调用）。
func broadcastWorkflowEvent(sessionID, runID string, ev runTool.WorkflowEvent) {
	if ev.Type == "" {
		return
	}
	persistWorkflowEvent(sessionID, runID, ev)
	method := workflowUpdatePrefix + ev.Type
	payload := map[string]any{
		"sessionUpdate": method,
		"sessionId":     sessionID,
		"runId":         runID,
		"eventType":     ev.Type,
		"time":          time.Now().UTC().Format(time.RFC3339Nano),
	}
	maps.Copy(payload, ev.Data)
	if _, exists := payload["workflow"]; !exists {
		payload["workflow"] = runID
	}
	// 单个事件也可能超大（graph 事件经常携带整张图，运行中每次结构变化都会推）。
	// 事件已落库，这里改为推一次受预算保护的快照（graph 过大时带 graphTruncated），
	// 绝不把超过客户端读上限的帧发出去。
	if raw, err := json.Marshal(map[string]any{"sessionId": sessionID, "update": payload}); err == nil && len(raw) > workflowStatusFrameLimit {
		logger.Warn("workflow event %s/%s too large (%d bytes), falling back to snapshot", sessionID, ev.Type, len(raw))
		if cwd, chatID, cerr := sessionID2Cwd(sessionID); cerr == nil {
			broadcastWorkflowSnapshot(sessionID, chatID, cwd, runID, nil)
		}
		return
	}
	if err := broadcastSessionUpdate(sessionID, map[string]any{"sessionId": sessionID, "update": payload}, 0); err != nil {
		logger.Warn("workflow event broadcast failed: %v", err)
	}
	_ = json.Valid(ev.Raw)
}

type SessionWorkflowRequest struct {
	SessionID string `json:"sessionId"`
	RunID     string `json:"runId"`
}
type SessionWorkflowStatusResponse struct {
	RunID      string `json:"runId"`
	TerminalID string `json:"terminalId"`
	Status     string `json:"status"`
	Workflow   any    `json:"workflow,omitempty"`
	Graph      any    `json:"graph,omitempty"`
	AgentState any    `json:"agentState,omitempty"`
	Logs       []any  `json:"logs,omitempty"`
	// LogsTruncated 表示事件日志超过单帧预算，只返回了最近的一部分
	// （更早的事件被省略，见 workflowStatusFrameLimit）。
	LogsTruncated bool `json:"logsTruncated,omitempty"`
	// GraphTruncated 表示 graph 本身过大、已从响应/快照通知中省略（其余字段
	// 仍完整），避免单帧超过客户端读上限把连接打断。
	GraphTruncated bool `json:"graphTruncated,omitempty"`
}
type SessionWorkflowInputRequest struct {
	SessionID string         `json:"sessionId"`
	RunID     string         `json:"runId"`
	Input     map[string]any `json:"input"`
}
type SessionWorkflowInputResponse struct {
	Accepted bool   `json:"accepted"`
	RunID    string `json:"runId"`
}

func workflowJob(req SessionWorkflowRequest) (*runTool.Job, error) {
	if req.RunID == "" {
		return nil, fmt.Errorf("runId is empty")
	}
	id, err := validateTerminalSession(req.SessionID)
	if err != nil {
		return nil, err
	}
	// run 序号按工作目录重置，因此按该会话的工作目录查询（runId 与 terminal id 统一为 @temp/run/<n>）。
	workspace, err := sessionWorkspaceOf(req.SessionID)
	if err != nil {
		return nil, err
	}
	job := runTool.Default.Status(workspace, req.RunID)
	if job == nil {
		return nil, fmt.Errorf("workflow run %s not found", req.RunID)
	}
	if job.SessionID != id || job.BackgroundKind != "workflow" {
		return nil, fmt.Errorf("run does not belong to session")
	}
	return job, nil
}

// activeWorkflowJob 校验 runId 指向该会话**正在运行**的 workflow 终端：
// workflow/input 与 workflow/stop 只允许活动 workflow（见 docs/acp/extension.md §3.2）。
func activeWorkflowJob(req SessionWorkflowRequest) (*runTool.Job, error) {
	job, err := workflowJob(req)
	if err != nil {
		return nil, err
	}
	if job.Status() != runTool.JobRunning {
		return nil, fmt.Errorf("workflow run %s is not active", req.RunID)
	}
	return job, nil
}

// workflowStatusFrameLimit 是服务端单帧的软预算：客户端（alcoh）对单个 JSON-RPC
// 帧的默认读上限是 4 MiB（internal/acp/transport_desktop.go 的 defaultMaxRPCLine），
// 这里取一半留足外层包装余量，避免「恰好卡在 4 MiB」的边缘帧把连接打断
// （ReadMessage 报 read limit exceeded 后直接关闭连接，表现为 ACP 连接挂掉）。
// workflow/status 响应与 workflow 快照通知都受它约束。
const workflowStatusFrameLimit = 2 << 20

// workflowStatusFrameMargin 预留给 JSON-RPC 外层包装、字段名与空白。
const workflowStatusFrameMargin = 192 << 10

// workflowLogEntry 构造响应里的一条事件日志（payload / raw 均为解码后的 JSON）。
func workflowLogEntry(event structs.WorkflowEvents) map[string]any {
	return map[string]any{"sequence": event.Sequence, "type": event.Type, "nodeId": event.NodeID, "agentIndex": event.AgentIndex, "payload": decodeWorkflowJSON(event.PayloadJSON), "raw": decodeWorkflowJSON(event.RawJSON), "createdAt": event.CreatedAt.UTC().Format(time.RFC3339Nano)}
}

// workflowLogEntryCost 返回一条日志在最终响应里实际占用的字节数：直接序列化
// 条目来量，而不是按 payload/raw 的长度估算——json.Marshal 会把 < > & 转义成
// \u003c 等形式（最多 6 字节/字符），日志里带代码或 HTML 时按原始长度估算会
// 明显偏低，仍可能把整帧顶过客户端的读上限。
func workflowLogEntryCost(entry any) int {
	data, err := json.Marshal(entry)
	if err != nil {
		// 无法序列化的条目不能进响应，按超预算处理让它被截掉。
		return workflowStatusFrameLimit
	}
	return len(data) + 1 // 数组元素之间的逗号
}

// workflowLogStart 返回事件列表中应当返回的第一条下标：从最新事件往前累计，
// 直到超出预算为止；最新的单条日志本身就超预算时返回 len(events)（日志全空，
// 由调用方置 logsTruncated）。
func workflowLogStart(events []structs.WorkflowEvents, budget int) int {
	total := 0
	for i, event := range slices.Backward(events) {
		cost := workflowLogEntryCost(workflowLogEntry(event))
		if total+cost > budget {
			return i + 1
		}
		total += cost
	}
	return 0
}

func decodeWorkflowJSON(raw string) any {
	if raw == "" {
		return nil
	}
	var value any
	if json.Unmarshal([]byte(raw), &value) != nil {
		return nil
	}
	return value
}

// trimWorkflowResponse 把响应裁进单帧预算：graph / agentState 过大时依次省略，
// 省略 graph 时标记 graphTruncated。workflow 元数据本身很小，裁掉这两个字段后
// 帧一定能送达；客户端看到 graphTruncated 可提示「图表过大」并继续展示状态。
func trimWorkflowResponse(resp *SessionWorkflowStatusResponse, limit int) {
	if limit <= 0 {
		return
	}
	if raw, err := json.Marshal(resp); err != nil || len(raw) <= limit {
		return
	}
	if resp.Graph != nil {
		resp.Graph = nil
		resp.GraphTruncated = true
		if raw, err := json.Marshal(resp); err != nil || len(raw) <= limit {
			return
		}
	}
	resp.AgentState = nil
}

func workflowSnapshot(db *gorm.DB, chatID uint32, runID, activeStatus string, withLogs bool) (SessionWorkflowStatusResponse, error) {
	var row structs.Workflows
	if err := db.Where("chat_id = ? AND run_id IN ?", chatID, workflowStoredRunIDs(chatID, runID)).First(&row).Error; err != nil {
		return SessionWorkflowStatusResponse{}, err
	}
	status := row.Status
	if activeStatus != "" {
		status = activeStatus
	}
	workflow := map[string]any{"workflowId": row.WorkflowID, "runId": workflowDisplayRunID(chatID, row.RunID), "terminalId": row.TerminalID, "name": row.Name, "status": status, "currentNode": row.CurrentNode, "currentAgent": row.CurrentAgent, "lastSequence": row.LastSequence, "createdAt": row.CreatedAt.UTC().Format(time.RFC3339Nano), "updatedAt": row.UpdatedAt.UTC().Format(time.RFC3339Nano)}
	if row.Error != "" {
		workflow["error"] = row.Error
	}
	if row.ResultPath != "" {
		workflow["resultPath"] = row.ResultPath
	}
	resp := SessionWorkflowStatusResponse{RunID: runID, TerminalID: row.TerminalID, Status: status, Workflow: workflow, Graph: decodeWorkflowJSON(row.GraphJSON), AgentState: decodeWorkflowJSON(row.AgentStateJSON)}
	// graph 随 workflow 规模增长可能达到数 MB：单帧装不下时只保留 workflow 元数据，
	// 否则推送/响应会超过客户端读上限，直接把连接打断。
	trimWorkflowResponse(&resp, workflowStatusFrameLimit-workflowStatusFrameMargin)
	if !withLogs {
		// 快照通知只带 workflow / graph / agentState，不必把全部事件读出来。
		return resp, nil
	}
	// 日志预算 = 单帧上限 - 包装余量 - 除日志外各字段的实际大小。graph 很大时
	// 预算自动收缩，保证整帧始终装进客户端的读上限。
	budget := workflowStatusFrameLimit - workflowStatusFrameMargin
	if base, err := json.Marshal(resp); err == nil {
		budget -= len(base) + len(`,"logs":[],"logsTruncated":true`)
	}
	if budget < 0 {
		budget = 0
	}
	var events []structs.WorkflowEvents
	if err := db.Where("chat_id = ? AND workflow_id IN ?", chatID, workflowStoredRunIDs(chatID, runID)).Order("sequence ASC").Find(&events).Error; err != nil {
		return SessionWorkflowStatusResponse{}, err
	}
	start := workflowLogStart(events, budget)
	if start < len(events) {
		resp.Logs = make([]any, 0, len(events)-start)
		for _, event := range events[start:] {
			resp.Logs = append(resp.Logs, workflowLogEntry(event))
		}
	}
	resp.LogsTruncated = start > 0
	// 极端情况下（workflow 元数据本身异常大）仍可能超预算：舍弃日志，保证帧送达。
	if raw, err := json.Marshal(resp); err == nil && len(raw) > workflowStatusFrameLimit-workflowStatusFrameMargin {
		resp.Logs = nil
		resp.LogsTruncated = true
	}
	return resp, nil
}

func SessionWorkflowStatus(req SessionWorkflowRequest, _ func(string, any, *string) error, _ uint64) (SessionWorkflowStatusResponse, error) {
	cwd, chatID, err := sessionID2Cwd(req.SessionID)
	if err != nil {
		return SessionWorkflowStatusResponse{}, err
	}
	if req.RunID == "" {
		return SessionWorkflowStatusResponse{}, fmt.Errorf("runId is empty")
	}
	db, err := loadDB(cwd)
	if err != nil {
		return SessionWorkflowStatusResponse{}, err
	}
	defer closeDB(cwd)
	activeStatus := ""
	if workspace, werr := sessionWorkspaceOf(req.SessionID); werr == nil {
		if job := runTool.Default.Status(workspace, req.RunID); job != nil && job.SessionID == chatID && job.BackgroundKind == "workflow" {
			activeStatus = job.Status().String()
		}
	}
	return workflowSnapshot(db, chatID, req.RunID, activeStatus, true)
}

func SessionWorkflowInput(req SessionWorkflowInputRequest, _ func(string, any, *string) error, _ uint64) (SessionWorkflowInputResponse, error) {
	job, err := activeWorkflowJob(SessionWorkflowRequest{SessionID: req.SessionID, RunID: req.RunID})
	if err != nil {
		return SessionWorkflowInputResponse{}, err
	}
	if len(req.Input) == 0 {
		return SessionWorkflowInputResponse{}, fmt.Errorf("input is empty")
	}
	cmd, ok := req.Input["cmd"].(string)
	if !ok {
		return SessionWorkflowInputResponse{}, fmt.Errorf("input.cmd must be string")
	}
	switch cmd {
	case "shutdown":
	case "node", "agent":
	default:
		return SessionWorkflowInputResponse{}, fmt.Errorf("unsupported workflow command: %s", cmd)
	}
	raw, err := json.Marshal(req.Input)
	if err != nil {
		return SessionWorkflowInputResponse{}, err
	}
	raw = append(raw, '\n')
	if err := job.WriteStdin(raw); err != nil {
		return SessionWorkflowInputResponse{}, err
	}
	return SessionWorkflowInputResponse{Accepted: true, RunID: req.RunID}, nil
}

func SessionWorkflowStop(req SessionWorkflowRequest, _ func(string, any, *string) error, _ uint64) (SessionWorkflowInputResponse, error) {
	job, err := activeWorkflowJob(req)
	if err != nil {
		return SessionWorkflowInputResponse{}, err
	}
	raw := []byte("{\"cmd\":\"shutdown\"}\n")
	if err := job.WriteStdin(raw); err != nil {
		// 优雅关闭写不进 stdin（管道已关闭/写失败）时复用 terminal 的 kill 路径
		// 强制终止，与终端强制终止语义一致；kill 失败（例如任务刚好结束）返回该错误。
		id, verr := validateTerminalSession(req.SessionID)
		if verr != nil {
			return SessionWorkflowInputResponse{}, verr
		}
		workspace, werr := sessionWorkspaceOf(req.SessionID)
		if werr != nil {
			return SessionWorkflowInputResponse{}, werr
		}
		if kerr := runTool.Default.Stop(id, workspace, req.RunID); kerr != nil {
			return SessionWorkflowInputResponse{}, workflowError(req.RunID, kerr)
		}
	}
	return SessionWorkflowInputResponse{Accepted: true, RunID: req.RunID}, nil
}

// workflowJob 校验 runId 指向的 job 确为该会话的 workflow 终端。
func isWorkflowTerminal(job *runTool.Job) bool {
	return job != nil && job.BackgroundKind == "workflow"
}

// workflowLastSequence 取快照中的最后事件序号（用于去重推送）。
func workflowLastSequence(snap SessionWorkflowStatusResponse) uint64 {
	workflow, ok := snap.Workflow.(map[string]any)
	if !ok {
		return 0
	}
	switch v := workflow["lastSequence"].(type) {
	case uint64:
		return v
	case uint:
		return uint64(v)
	case int:
		return uint64(v)
	case int64:
		return uint64(v)
	case float64:
		return uint64(v)
	}
	return 0
}

// workflowSnapshotNotification 构造 workflow 快照通知（推送用，不含事件日志——
// 客户端需要完整日志时再调用 alk.cxykevin.top/session/terminal/workflow/status）。
// 字段与 workflow/status 响应同构，直接置于 update 顶层。
func workflowSnapshotNotification(sessionID, runID string, snap SessionWorkflowStatusResponse) map[string]any {
	payload := map[string]any{
		"sessionUpdate": workflowSnapshotUpdate,
		"sessionId":     sessionID,
		"runId":         runID,
		"terminalId":    runID,
		"time":          time.Now().UTC().Format(time.RFC3339Nano),
	}
	if snap.Workflow != nil {
		payload["workflow"] = snap.Workflow
	}
	if snap.Graph != nil {
		payload["graph"] = snap.Graph
	}
	if snap.AgentState != nil {
		payload["agentState"] = snap.AgentState
	}
	if snap.GraphTruncated {
		payload["graphTruncated"] = true
	}
	return payload
}

// loadWorkflowSnapshot 读取 workflow 的持久化快照（含当前 graph 与 agent 状态）。
// 活动 job 的实时状态覆盖持久化状态；事件尚未落库时以 job 状态合成最小快照，
// 保证「该终端是 workflow」这件事本身也能通知到前端。
func loadWorkflowSnapshot(sessionID, cwd string, chatID uint32, runID string, job *runTool.Job) (SessionWorkflowStatusResponse, bool) {
	activeStatus := ""
	if isWorkflowTerminal(job) && job.SessionID == chatID {
		activeStatus = job.Status().String()
	}
	db, err := loadDB(cwd)
	if err != nil {
		return SessionWorkflowStatusResponse{}, false
	}
	defer closeDB(cwd)
	snap, err := workflowSnapshot(db, chatID, runID, activeStatus, false)
	if err != nil {
		if activeStatus == "" {
			// 既没有 workflow 记录、内存中也不是 workflow 终端
			return SessionWorkflowStatusResponse{}, false
		}
		return SessionWorkflowStatusResponse{
			RunID:      runID,
			TerminalID: runID,
			Status:     activeStatus,
			Workflow:   map[string]any{"workflowId": runID, "runId": runID, "terminalId": runID, "status": activeStatus, "lastSequence": 0},
		}, true
	}
	return snap, true
}

// pushWorkflowSnapshot 向单个连接推送一条 workflow 快照通知
// （terminal/status、terminal/history 返回 workflow 终端时附带）。
func pushWorkflowSnapshot(call func(string, any, *string) error, sessionID, cwd string, chatID uint32, runID string, job *runTool.Job) {
	if call == nil {
		return
	}
	snap, ok := loadWorkflowSnapshot(sessionID, cwd, chatID, runID, job)
	if !ok {
		return
	}
	if err := call("session/update", SessionUpdate{SessionID: sessionID, Update: workflowSnapshotNotification(sessionID, runID, snap)}, nil); err != nil {
		logger.Warn("push workflow snapshot failed: %v", err)
	}
}

// markWorkflowSnapshotPushed 记录已推送的 workflow 事件序号，返回是否应当推送。
// 同一序号（最后一次事件未变化）不重复广播：终端周期刷新（60s ticker）会反复触发推送。
func markWorkflowSnapshotPushed(obj *sessionObj, runID string, seq uint64) bool {
	if obj == nil {
		return true
	}
	obj.workflowSnapMu.Lock()
	defer obj.workflowSnapMu.Unlock()
	if obj.workflowSnapSeq == nil {
		obj.workflowSnapSeq = make(map[string]uint64)
	}
	if last, ok := obj.workflowSnapSeq[runID]; ok && last == seq {
		return false
	}
	obj.workflowSnapSeq[runID] = seq
	return true
}

// broadcastWorkflowSnapshot 向会话所有连接广播 workflow 快照通知
// （终端全量/增量推送里出现 workflow 终端时附带；同一事件序号只推一次）。
func broadcastWorkflowSnapshot(sessionID string, chatID uint32, cwd, runID string, job *runTool.Job) {
	sessLock.Lock()
	obj := sessions[sessionID]
	sessLock.Unlock()
	if obj == nil {
		return
	}
	snap, ok := loadWorkflowSnapshot(sessionID, cwd, chatID, runID, job)
	if !ok {
		return
	}
	if !markWorkflowSnapshotPushed(obj, runID, workflowLastSequence(snap)) {
		return
	}
	if err := broadcastSessionUpdate(sessionID, SessionUpdate{SessionID: sessionID, Update: workflowSnapshotNotification(sessionID, runID, snap)}, 0); err != nil {
		logger.Warn("broadcast workflow snapshot failed: %v", err)
	}
}

// applyWorkflowFinalize 把 workflow 终态实时写入持久化记录：status 与终端状态
// 同源（running/finished/killed），同时落 finished_at；失败时写 error，结果按
// 统一的终端内容路径（@temp/run/<n>）写 result_path。由会话队列的 worker 顺序
// 调用，保证排在全部事件之后。
func applyWorkflowFinalize(sessionID, runID string, fin *workflowFinalize) {
	if fin == nil || fin.status == "" {
		return
	}
	cwd, chatID, err := sessionID2Cwd(sessionID)
	if err != nil {
		return
	}
	db, err := loadDB(cwd)
	if err != nil {
		return
	}
	defer closeDB(cwd)
	now := time.Now().UTC()
	updates := map[string]any{
		"status":      fin.status,
		"finished_at": now,
		"updated_at":  now,
		"result_path": runID,
	}
	if fin.result != nil && !fin.result.Success {
		msg := strings.TrimSpace(fin.result.ErrString)
		if msg == "" {
			msg = "workflow failed"
		}
		updates["error"] = msg
	}
	if err := db.Model(&structs.Workflows{}).Where("chat_id = ? AND run_id IN ?", chatID, workflowStoredRunIDs(chatID, runID)).Updates(updates).Error; err != nil {
		logger.Warn("persist workflow final state failed: %v", err)
		return
	}
	broadcastWorkflowFinalSnapshot(sessionID, cwd, chatID, runID)
}

// broadcastWorkflowFinalSnapshot 终态落库后广播一次快照。终态变化不改变
// lastSequence，序号去重会把它挡掉，因此这里强制推送。
func broadcastWorkflowFinalSnapshot(sessionID, cwd string, chatID uint32, runID string) {
	sessLock.Lock()
	obj := sessions[sessionID]
	sessLock.Unlock()
	if obj == nil {
		return
	}
	workspace, err := sessionWorkspaceOf(sessionID)
	if err != nil {
		return
	}
	job := runTool.Default.Status(workspace, runID)
	snap, ok := loadWorkflowSnapshot(sessionID, cwd, chatID, runID, job)
	if !ok {
		return
	}
	if err := broadcastSessionUpdate(sessionID, SessionUpdate{SessionID: sessionID, Update: workflowSnapshotNotification(sessionID, runID, snap)}, 0); err != nil {
		logger.Warn("broadcast workflow final snapshot failed: %v", err)
	}
}

func workflowError(runID string, err error) error { return fmt.Errorf("workflow %s: %w", runID, err) }
