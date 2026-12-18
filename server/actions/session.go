package actions

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/cxykevin/alkaid0/config"
	cfgStructs "github.com/cxykevin/alkaid0/config/structs"
	"github.com/cxykevin/alkaid0/context/codebase"
	"github.com/cxykevin/alkaid0/hooks"
	"github.com/cxykevin/alkaid0/provider/mask"
	"github.com/cxykevin/alkaid0/provider/request"
	"github.com/cxykevin/alkaid0/provider/request/agents"
	"github.com/cxykevin/alkaid0/storage"
	"github.com/cxykevin/alkaid0/storage/structs"
	runTool "github.com/cxykevin/alkaid0/tools/tools/run"
	task "github.com/cxykevin/alkaid0/tools/tools/task"
	"github.com/cxykevin/alkaid0/ui/funcs"
	"github.com/cxykevin/alkaid0/ui/loop"
	"github.com/cxykevin/alkaid0/ui/state"
	u "github.com/cxykevin/alkaid0/utils"
	"gorm.io/gorm"
)

// SessionNewRequest 创建新会话的请求
type SessionNewRequest struct {
	Cwd  string                     `json:"cwd"`
	Args map[string]json.RawMessage `json:"args,omitempty"`
	// Hidden 根级扩展参数：按 alkaid0 扩展约定（docs/acp/extension.md §0），
	// dynworkflow 等客户端把 dyn.cxykevin.top/hidden 直接放在 params 顶层。
	// 用 RawMessage 承接，类型不符时按未设置处理，避免整个 session/new 解码失败。
	Hidden json.RawMessage `json:"dyn.cxykevin.top/hidden,omitempty"`
	// Role 根级扩展参数：新建会话时直接指定会话角色（agent tag）。
	// 同样接受 params.args 内位置；非字符串按未设置处理。
	Role json.RawMessage `json:"alk.cxykevin.top/session/role,omitempty"`
}

const sessionNewHiddenArg = "dyn.cxykevin.top/hidden"
const sessionNewRoleArg = "alk.cxykevin.top/session/role"

// sessionNewRole 读取 alk.cxykevin.top/session/role：同时接受 params 根级
// （扩展约定）与 params.args 内（历史形状）；非字符串/空白按未设置处理。
func sessionNewRole(root json.RawMessage, args map[string]json.RawMessage) string {
	if role, ok := sessionNewRoleValue(root); ok {
		return role
	}
	if role, ok := sessionNewRoleValue(args[sessionNewRoleArg]); ok {
		return role
	}
	return ""
}

func sessionNewRoleValue(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var role string
	if json.Unmarshal(raw, &role) != nil {
		return "", false
	}
	return strings.TrimSpace(role), true
}

// sessionNewHidden 读取 dyn.cxykevin.top/hidden：同时接受 params 根级（扩展约定）
// 与 params.args 内（历史形状）两种位置；值必须是布尔 true，其余类型按未设置处理。
func sessionNewHidden(root json.RawMessage, args map[string]json.RawMessage) bool {
	if sessionNewHiddenFlag(root) {
		return true
	}
	return sessionNewHiddenFlag(args[sessionNewHiddenArg])
}

func sessionNewHiddenFlag(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var hidden bool
	return json.Unmarshal(raw, &hidden) == nil && hidden
}

// ConfigOptionValue 配置选项值
type ConfigOptionValue struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// ConfigOption 配置选项（ACP v2：configId 命名）
type ConfigOption struct {
	ConfigID     string              `json:"configId"`
	Name         string              `json:"name"`
	Description  string              `json:"description,omitempty"`
	Category     string              `json:"category,omitempty"`
	Type         string              `json:"type"`
	CurrentValue string              `json:"currentValue"`
	Options      []ConfigOptionValue `json:"options"`
}

// SessionNewResponse 创建新会话的响应（ACP v2：无 models，模型经 configOptions 暴露）
type SessionNewResponse struct {
	SessionID     string         `json:"sessionId"`
	ConfigOptions []ConfigOption `json:"configOptions"`
}

// ReplayFrom session/resume 的历史回放参数（ACP v2）
type ReplayFrom struct {
	Type string `json:"type"` // "start"
}

// SessionResumeRequest 恢复会话的请求（ACP v2）
type SessionResumeRequest struct {
	SessionID  string      `json:"sessionId"`
	Cwd        string      `json:"cwd"`
	ReplayFrom *ReplayFrom `json:"replayFrom,omitempty"`
	// Cursor 历史回放分页游标（扩展字段，按 alk.cxykevin.top/ 扩展约定置于 params 顶层，
	// 见 docs/acp/extension.md §3.3）：把上一页响应返回的游标原样传入即可继续回放更早的一页；
	// 省略时从活跃分支最新（末端）的消息开始往更早方向回放。仅在 replayFrom={type:"start"} 时有意义。
	Cursor string `json:"alk.cxykevin.top/session/cursor,omitempty"`
}

// SessionResumeResponse 恢复会话的响应（ACP v2：无 models）
type SessionResumeResponse struct {
	ConfigOptions []ConfigOption `json:"configOptions"`
	// Cursor 下一页历史回放游标（扩展字段，见 docs/acp/extension.md §3.3）：
	// 仅当请求了回放（replayFrom={type:"start"}）且更早的消息尚未回放时返回；
	// 省略表示已回放到活跃分支最早一条消息。
	Cursor string `json:"alk.cxykevin.top/session/cursor,omitempty"`
}

// sessionObj 会话对象，包含会话的核心信息和生命周期管理
// toolStreamInterval 工具调用增量流式广播的限流间隔。
// 每 0.1s 最多向前端推送一次完整快照，避免每 token 一次广播导致前端渲染抖动。
// 内网/127 回环部署，100ms 粒度足够实时且开销极小。
const toolStreamInterval = 100 * time.Millisecond

type activeAgentMessage struct {
	Thinking string
	Content  string
	AgentID  *string
}

type sessionObj struct {
	cwd      string
	id       uint32
	session  *structs.Chats
	loop     *loop.Object
	ctx      context.Context
	referCnt int
	// permMu 保护 permChan 的并发读写
	permMu sync.Mutex
	// permChan 等待中的 request_permission 响应通道（nil 表示无等待）
	permChan chan bool
	// permDone 会话释放信号；释放时 close，解除权限 goroutine 的无限等待
	permDone     chan struct{}
	permDoneOnce sync.Once
	// releaseTimer 连接断开后延迟释放的定时器
	// 当连接断开时启动，超时后若仍无连接则释放会话资源
	releaseTimer *time.Timer
	// background 后台运行模式
	// 为 true 时，断连后若 loop 正在活跃处理则保持运行，空闲时才释放
	// 通过 /background on 启用，重启 loop 后自动重置为 false
	background atomic.Bool
	// cronHold cron 触发回合的保活标记（见 server/actions/cronjob.go）。
	// cron 投递提示词时置位，回合结束（loop 回调 idle）时清除；期间延迟释放
	// 不会回收会话，因此无人连接的 cron 回合（包括停在等待审批上）不会被中途打断。
	cronHold bool
	// resumeGoalPending 冷加载发现「回合中途退出（崩溃/被 kill）且 goal 未完成」
	// 时置位，SessionResume 在连接注册后据此把工作交回主 agent 继续
	// （见 maybeContinueInterruptedGoal）。
	resumeGoalPending atomic.Bool
	// lastToolStreamTime 工具调用增量流式广播的上次推送时间（限流用）
	lastToolStreamTime time.Time
	// clientMask 客户端展示脱敏器（DataMask.MaskClientMessages 开启时惰性创建）。
	// 只作用于发往客户端的内容，不影响落库与模型输入。
	clientMaskMu sync.Mutex
	clientMask   *mask.ClientMasker
	// clientMaskMsgID 当前正在流式脱敏的消息 ID（见 flushClientMaskStreams）。
	// loop 回调单 goroutine 串行执行，无需额外加锁。
	clientMaskMsgID uint64
	// indexDone 异步索引 goroutine（loadSession 启动）的完成信号。
	// goroutine 完成后 close 该 channel；测试等它完成后再清理 TempDir，
	// 避免异步索引在目录清理期间重新打开 codebase.sqlite 导致 Windows 删除失败。
	indexDone    chan struct{}
	loopCallback func(loop.AIResponse)
	// msgQueue 会话级消息队列（待处理 prompt 与参与 loop 的命令）。
	// 入队只写 MsgQueueItems，出队时才写入 Messages 并交给 loop。
	msgQueue *msgQueue
	// workflowSnapMu 保护 workflowSnapSeq：workflow 快照通知的已推送事件序号
	// （同一序号不重复广播，避免终端周期刷新重复推送未变化的 workflow 状态）。
	workflowSnapMu  sync.Mutex
	workflowSnapSeq map[string]uint64
	// workflowQueue workflow 事件/终态的会话级有序队列（loadSession 创建，
	// 会话释放时排空停止）。
	workflowQueue *workflowQueue
	streamMu      sync.Mutex
	// activeAgentMessages 保存正在流式输出的消息，供中途加入的连接补齐。
	activeAgentMessages map[uint64]*activeAgentMessage
	// loopLifecycleMu 保护 loopWG/loopReleasing：启动 loop 与释放会话互斥，
	// 保证释放时的 Wait 不会再遇到并发的 Add（WaitGroup 误用会 panic）。
	loopLifecycleMu sync.Mutex
	loopReleasing   bool
	// loopWG 跟踪本会话启动的 loop goroutine。释放/删除会话前必须 join：
	// Cancel 只是异步信号，loop 仍可能在使用 sess.DB，closeDB 后即 use-after-close。
	loopWG sync.WaitGroup
}

// dbObj 数据库对象，包含引用计数用于生命周期管理
type dbObj struct {
	db       *gorm.DB
	referCnt int
}

var sessions = map[string]*sessionObj{}
var sessLock = &sync.Mutex{}
var dbs = map[string]*dbObj{}
var dbLock = &sync.Mutex{}

// 连接ID到会话ID列表的映射
var bindedSessionOnConn = map[uint64][]string{}
var bindedSessionOnConnMu = &sync.Mutex{}

// 连接ID到call函数的映射，用于发送跨conn通知
var connCallMap = map[uint64]func(string, any, *string) error{}
var connCallLock = &sync.Mutex{}

// 会话ID到连接ID列表的反向映射，用于广播更新
var sessionConnMap = map[string][]uint64{}
var sessionConnLock = &sync.Mutex{}

var agentCallList = map[string]map[string]func(){}

// cwd2SessionID 将工作目录和会话ID转换为规范化的会话ID格式
func cwd2SessionID(cwd string, id uint32) string {
	return fmt.Sprintf("sess_%d:%s", id, cwd)
}

func getMinValueByKey[K cmp.Ordered, T any](m map[K]T) (K, *T, bool) {
	if len(m) == 0 {
		return *new(K), new(T), false // map 为空
	}

	// 初始化最小键（假设键可以比较）
	var minKey K
	var minValue *T
	first := true

	for k, v := range m {
		if first || k < minKey {
			minKey = k
			minValue = &v
			first = false
		}
	}

	return minKey, minValue, true
}

// firstVisibleModel 返回键最小的可见（未被 Hide）模型。
// 若 map 为空或所有模型均被 Hide 则返回 ok=false。
func firstVisibleModel(cfg map[int32]cfgStructs.ModelConfig) (int32, cfgStructs.ModelConfig, bool) {
	var minKey int32
	var minVal cfgStructs.ModelConfig
	first := true
	for k, v := range cfg {
		if v.Hide {
			continue
		}
		if first || k < minKey {
			minKey = k
			minVal = v
			first = false
		}
	}
	if first {
		return 0, cfgStructs.ModelConfig{}, false
	}
	return minKey, minVal, true
}

// resolveNewSessionModel 解析新会话的模型 ID：
//   - LastModelID 非零且未被 Hide 时优先使用；
//   - 否则回退到可见的默认模型；
//   - 默认模型被 Hide/不存在时回退到键最小的可见模型；
//   - 全部不可见或为空时返回 0。
func resolveNewSessionModel(root string, lastModelID uint32) uint32 {
	cfg := config.For(root).Model.Models
	if lastModelID != 0 {
		if mc, ok := cfg[int32(lastModelID)]; ok && !mc.Hide {
			return lastModelID
		}
	}
	defaultID := uint32(config.For(root).Model.DefaultModelID)
	if mc, ok := cfg[int32(defaultID)]; ok && !mc.Hide {
		return defaultID
	}
	if id, _, ok := firstVisibleModel(cfg); ok {
		return uint32(id)
	}
	return 0
}

func getDefaultModel(root string) string {
	cfg := config.For(root).Model.Models
	defaultID := config.For(root).Model.DefaultModelID
	// 默认模型被 Hide 时回退到第一个可见模型
	if obj, ok := cfg[defaultID]; ok && !obj.Hide {
		return fmt.Sprintf("%d/%s", defaultID, obj.ModelID)
	}
	if len(cfg) == 0 {
		return "0/UnconfiguredAnyModel"
	}
	if id, obj, ok := firstVisibleModel(cfg); ok {
		logger.Debug("default model: %s", fmt.Sprintf("%d/%s", id, obj.ModelID))
		return fmt.Sprintf("%d/%s", id, obj.ModelID)
	}
	id, obj, _ := getMinValueByKey(cfg)
	logger.Debug("default model: %s", fmt.Sprintf("%d/%s", id, obj.ModelID))
	return fmt.Sprintf("%d/%s", id, obj.ModelID)
}

// buildConfigOptions 生成配置选项列表（ACP v2：model 经 configOptions 暴露，
// 含 role（会话角色/agent tag）与 thought_level 选项）。
// currentModelID 应传 EffectiveModelID：role 覆盖模型时下拉展示的是实际生效的模型。
// role 传会话当前角色 tag（空串 = 默认主 agent）。
func buildConfigOptions(root string, currentModelID uint32, role string, reasoningEffort string) []ConfigOption {
	cfg := config.For(root).Model.Models
	options := make([]ConfigOptionValue, 0, len(cfg))

	for i, model := range cfg {
		if model.Hide {
			continue
		}
		options = append(options, ConfigOptionValue{
			Value:       fmt.Sprintf("%d/%s", i, model.ModelID),
			Name:        model.ModelName,
			Description: "",
		})
	}

	slices.SortFunc(options, func(a, b ConfigOptionValue) int {
		// 值形如 "<index>/<modelID>"，按 index 排序
		ia, _ := strconv.ParseInt(strings.SplitN(a.Value, "/", 2)[0], 10, 32)
		ib, _ := strconv.ParseInt(strings.SplitN(b.Value, "/", 2)[0], 10, 32)
		return int(ia - ib)
	})

	// 确保当前模型值格式正确；若当前模型被 Hide 或不存在，回退到第一个可见模型，
	// 避免隐藏模型以"当前选中模型"的形式泄漏到客户端界面。
	currentValue := fmt.Sprintf("%d/%s", currentModelID, u.Default(cfg, int32(currentModelID), cfgStructs.ModelConfig{
		ModelID: fmt.Sprintf("UnknownModel(%d)", currentModelID),
	}).ModelID)
	if mc, ok := cfg[int32(currentModelID)]; !ok || mc.Hide {
		if id, obj, ok := firstVisibleModel(cfg); ok {
			currentValue = fmt.Sprintf("%d/%s", id, obj.ModelID)
		}
	}

	// 会话角色（agent tag）选项：空值 = 默认主 agent（Internal 代理不可选）。
	roleOptions := make([]ConfigOptionValue, 0, len(agents.RoleOptionsFor(root))+1)
	roleOptions = append(roleOptions, ConfigOptionValue{
		Value:       "",
		Name:        "Default",
		Description: "Default main agent",
	})
	for _, ro := range agents.RoleOptionsFor(root) {
		name := ro.DisplayName
		if name == "" {
			name = ro.Name
		}
		roleOptions = append(roleOptions, ConfigOptionValue{
			Value:       ro.Name,
			Name:        name,
			Description: ro.Description,
		})
	}

	// 推理强度（thought_level）选项
	effort := reasoningEffort
	if effort == "" {
		effort = "unset"
	}

	return []ConfigOption{
		{
			ConfigID:     "model",
			Name:         "Model",
			Category:     "model",
			Type:         "select",
			CurrentValue: currentValue,
			Options:      options,
		},
		{
			ConfigID:     "role",
			Name:         "Role",
			Description:  "Session role (agent tag)",
			Category:     "role",
			Type:         "select",
			CurrentValue: role,
			Options:      roleOptions,
		},
		{
			ConfigID:     "thought_level",
			Name:         "Thought Level",
			Category:     "thought_level",
			Type:         "select",
			CurrentValue: effort,
			Options: []ConfigOptionValue{
				{Value: "unset", Name: "Unset"},
				{Value: "low", Name: "Low"},
				{Value: "medium", Name: "Medium"},
				{Value: "high", Name: "High"},
				{Value: "max", Name: "Max"},
				{Value: "xhigh", Name: "XHigh"},
			},
		},
	}
}

// sessionID2Cwd 解析会话ID，返回工作目录和会话ID。
// 以服务器会话注册表为准返回会话的真实工作目录：
//   - 防止客户端伪造 sessionId 中的 cwd 部分绕过沙箱（任意文件读写/递归删除）；
//   - 防止畸形 sessionId（如 "abcd:x"）触发 s[0][5:] 越界 panic（远程 DoS）。
func sessionID2Cwd(sessionID string) (string, uint32, error) {
	if sessionID == "" {
		return "", 0, fmt.Errorf("session id is empty")
	}
	sessLock.Lock()
	defer sessLock.Unlock()
	obj, ok := sessions[sessionID]
	if !ok {
		return "", 0, fmt.Errorf("session not found")
	}
	return obj.cwd, obj.id, nil
}

// lookupSession 在锁保护下从全局会话注册表读取一个会话。
//
// sessions 的所有写入都持 sessLock（loadSession 插入、closeSession/releaseFunc 删除），
// 因此任何读取也必须持锁：Go 运行时的 map 写标志是整表级的，一次无锁读与任意键的
// 写入并发就会 fatal("concurrent map read and map write")，直接终止整个进程且无法
// recover。返回的 *sessionObj 由 GC 保活，解锁后继续读其字段是安全的。
func lookupSession(sessionID string) (*sessionObj, bool) {
	sessLock.Lock()
	obj, ok := sessions[sessionID]
	sessLock.Unlock()
	return obj, ok
}

// parseSessionID 从会话ID字符串中安全解析出工作目录和会话ID（纯字符串解析，不查内存注册表）。
// 仅供 session/resume 冷还原使用：服务器重启后内存注册表为空，需从客户端提供的 sessionId 恢复
// cwd+id，再交由 loadSession 打开对应数据库并 QueryChat 验证会话真实存在，验证通过后才注册进
// 内存注册表。与 sessionID2Cwd 的区别：后者以内存注册表为准（防止伪造 cwd 绕过沙箱），
// parseSessionID 本身不授权任何操作，其解析结果必须经过数据库校验后方可使用。
func parseSessionID(sessionID string) (string, uint32, error) {
	if sessionID == "" {
		return "", 0, fmt.Errorf("session id is empty")
	}
	s := strings.SplitN(sessionID, ":", 2)
	if len(s) != 2 || !strings.HasPrefix(s[0], "sess_") {
		return "", 0, fmt.Errorf("invalid session id")
	}
	idStr := strings.TrimPrefix(s[0], "sess_")
	if idStr == "" {
		return "", 0, fmt.Errorf("invalid session id")
	}
	num, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		return "", 0, fmt.Errorf("invalid session id")
	}
	cwd := s[1]
	if cwd == "" {
		return "", 0, fmt.Errorf("invalid session id")
	}
	return cwd, uint32(num), nil
}

// resolveSessionTarget 解析 sessionId → (cwd, chatID)。
//
// 与 sessionID2Cwd 的区别：允许冷会话（服务器重启后内存注册表为空）。
// 冷路径绝不相信客户端携带的 cwd：
//   - 只接受绝对路径且已规范化（cwd2SessionID 生成的就是规范形式），拒绝
//     "/a/./b"、相对路径、尾随分隔符等伪造形式；
//   - 目标目录下必须已存在 .alkaid0（会话库），否则 loadDB 会在任意可写目录里
//     创建 .alkaid0/config.db —— 仅凭一个字符串就能让服务端在宿主机任意位置落盘。
func resolveSessionTarget(sessionID string) (string, uint32, error) {
	if cwd, id, err := sessionID2Cwd(sessionID); err == nil {
		return cwd, id, nil
	}
	cwd, id, err := parseSessionID(sessionID)
	if err != nil {
		return "", 0, err
	}
	if !filepath.IsAbs(cwd) || filepath.Clean(cwd) != cwd {
		return "", 0, fmt.Errorf("invalid session id: cwd must be an absolute clean path")
	}
	if info, statErr := os.Stat(filepath.Join(cwd, ".alkaid0")); statErr != nil || !info.IsDir() {
		return "", 0, fmt.Errorf("session not found")
	}
	return cwd, id, nil
}

// sessionBoundToConn 判断连接是否通过 session/new 或 session/resume 绑定过该会话。
// sessionId 由客户端提供，prompt/cancel/close 之前必须以本映射校验，
// 否则任一连接都能操作或释放其他连接持有的会话。
func sessionBoundToConn(connID uint64, sessionID string) bool {
	bindedSessionOnConnMu.Lock()
	defer bindedSessionOnConnMu.Unlock()
	return slices.Contains(bindedSessionOnConn[connID], sessionID)
}

// registerConnCall 注册连接的call函数和会话绑定
// 新连接绑定到会话时，会自动取消任何待处理的延迟释放定时器
func registerConnCall(connID uint64, sessionID string, callFunc func(string, any, *string) error) {
	connCallLock.Lock()
	defer connCallLock.Unlock()
	connCallMap[connID] = callFunc

	sessionConnLock.Lock()
	defer sessionConnLock.Unlock()
	// 检查是否已存在，防止重复添加
	if slices.Contains(sessionConnMap[sessionID], connID) {
		return
	}
	sessionConnMap[sessionID] = append(sessionConnMap[sessionID], connID)

	// 新连接绑定到此会话，取消任何待处理的延迟释放定时器
	cancelSessionRelease(sessionID)
}

// unregisterConnCall 注销连接和会话的绑定
func unregisterConnCall(connID uint64, sessionID string) {
	sessionConnLock.Lock()
	conns := sessionConnMap[sessionID]
	for i, cid := range conns {
		if cid == connID {
			sessionConnMap[sessionID] = append(conns[:i], conns[i+1:]...)
			break
		}
	}
	if len(sessionConnMap[sessionID]) == 0 {
		delete(sessionConnMap, sessionID)
	}
	// connCallMap 是**连接级**的：一个连接可以绑定多个会话。只有该连接不再绑定
	// 任何会话时才删除它的 call，否则解绑会话 A 会把仍在服务会话 B 的连接回调
	// 一起删掉，此后发往会话 B 的所有广播都会静默丢失。
	stillBound := false
	for _, list := range sessionConnMap {
		if slices.Contains(list, connID) {
			stillBound = true
			break
		}
	}
	sessionConnLock.Unlock()

	if stillBound {
		return
	}
	connCallLock.Lock()
	delete(connCallMap, connID)
	connCallLock.Unlock()
}

// broadcastSessionUpdate 向所有连接到该会话的客户端广播更新
// 如果broadcastConnID != 0，则排除该连接（不向自己发送）
func broadcastSessionUpdate(sessionID string, update any, excludeConnID uint64) error {

	logger.Debug("broadcast \"%#v\" in session %s exclude %d", update, sessionID, excludeConnID)

	// 客户端展示脱敏（DataMask.MaskClientMessages）：在广播前把对话文本
	// 替换为假值；关闭时不做任何转换。
	update = maskClientUpdate(sessionID, update)

	sessionConnLock.Lock()
	connIDs := make([]uint64, len(sessionConnMap[sessionID]))
	copy(connIDs, sessionConnMap[sessionID])
	sessionConnLock.Unlock()

	connCallLock.Lock()
	callFuncs := make(map[uint64]func(string, any, *string) error)
	for _, cid := range connIDs {
		if cid != excludeConnID {
			if fn, ok := connCallMap[cid]; ok {
				callFuncs[cid] = fn
			}
		}
	}
	connCallLock.Unlock()

	var lastErr error
	for _, fn := range callFuncs {
		err := fn("session/update", update, nil)
		if err != nil {
			lastErr = err
		}
	}
	return lastErr
}

// flushClientMaskStreams 刷出指定消息在客户端脱敏流中被扣留的尾部。
//
// AC 自动机为了等待可能跨 chunk 的已知敏感值，会扣留末尾若干字节；
// 消息流结束时必须刷出并作为 chunk 广播，否则消息末尾会少几个字。
func flushClientMaskStreams(obj *sessionObj, cm *mask.ClientMasker, sessionID string, dbMsgID uint64) {
	if obj == nil || cm == nil || dbMsgID == 0 {
		return
	}
	reasoningKey := mask.StreamKey{Choice: int(dbMsgID), Kind: mask.StreamKindReasoning}
	if tail := cm.FinishStream(reasoningKey); tail != "" {
		if active := obj.activeAgentMessages[dbMsgID]; active != nil {
			active.Thinking += tail
		}
		if err := broadcastSessionUpdate(sessionID, SessionUpdate{
			SessionID: sessionID,
			Update: SessionUpdateUpdate{
				SessionUpdate: "agent_thought_chunk",
				MessageID:     msgID(dbMsgID),
				Content:       u.H{"type": "text", "text": tail},
			},
		}, 0); err != nil {
			logger.Warn("failed to broadcast masked reasoning tail: %v", err)
		}
	}
	contentKey := mask.StreamKey{Choice: int(dbMsgID), Kind: mask.StreamKindContent}
	if tail := cm.FinishStream(contentKey); tail != "" {
		if active := obj.activeAgentMessages[dbMsgID]; active != nil {
			active.Content += tail
		}
		if err := broadcastSessionUpdate(sessionID, SessionUpdate{
			SessionID: sessionID,
			Update: SessionUpdateUpdate{
				SessionUpdate: "agent_message_chunk",
				MessageID:     msgID(dbMsgID),
				Content:       u.H{"type": "text", "text": tail},
			},
		}, 0); err != nil {
			logger.Warn("failed to broadcast masked content tail: %v", err)
		}
	}
}

// acpStateOf 把会话内部状态映射为 ACP v2 state_update 的 state 值。
// 客户端用该值判断"当前是否有一轮在工作"（如 alcoh 的 Esc 只在 state 为
// running/requires_action 时才发送 session/cancel）。
func acpStateOf(st state.State) string {
	switch st {
	case state.StateIdle:
		return "idle"
	case state.StateWaitApprove:
		return "requires_action"
	default:
		return "running"
	}
}

// syncSessionStateToConn 把会话当前状态单独推送给刚绑定会话的连接
// （session/new、session/resume）。
//
// state_update 是纯事件，不会随重连或 resume 重放：一轮由旧连接发起时广播的
// running 只有当时的连接收得到，之后 resume 的新连接只会看到默认的空闲状态。
// 若此时服务端仍在跑（旧连接断了但回合继续、/background、cron 回合等），
// 客户端就会显示"已结束"，停止键（Esc → session/cancel）也发不出去。
// 因此建连后必须补发一次当前状态，让两端对齐。
func syncSessionStateToConn(sessionID string, call func(string, any, *string) error, sess *structs.Chats) {
	if call == nil || sess == nil {
		return
	}
	stateName := acpStateOf(sess.GetState())
	if err := call("session/update", SessionUpdate{
		SessionID: sessionID,
		Update: SessionUpdateUpdate{
			SessionUpdate: "state_update",
			State:         stateName,
		},
	}, nil); err != nil {
		logger.Warn("failed to sync state %q for session %s: %v", stateName, sessionID, err)
	}
}

// broadcastStateUpdate 广播 ACP v2 state_update（state/stopReason 置于 update 顶层）
func broadcastStateUpdate(sessionID, state, stopReason, errMsg string) {
	if err := broadcastSessionUpdate(sessionID, SessionUpdate{
		SessionID: sessionID,
		Update: SessionUpdateUpdate{
			SessionUpdate:  "state_update",
			State:          state,
			StopReason:     stopReason,
			ExpandErrorMsg: errMsg,
		},
	}, 0); err != nil {
		logger.Warn("failed to broadcast state_update: %v", err)
	}
}

// broadcastRewindResult 广播 rewind 操作结果（alk.cxykevin.top/session/rewind，见
// docs/acp/extension.md §2.7）。成功与失败都报告：失败时客户端以 error 字段获知原因，
// 另有命令轮 idle + refusal 的 alk.cxykevin.top/error_msg 收尾（见 §2.6）。
func broadcastRewindResult(sessionID string, result *loop.RewindResult) {
	if result == nil {
		return
	}
	content := u.H{
		"sessionUpdate": "alk.cxykevin.top/session/rewind",
		"messageId":     msgID(result.MsgID),
		"success":       result.Err == nil,
	}
	if result.Err != nil {
		content["error"] = result.Err.Error()
	}
	if err := broadcastSessionUpdate(sessionID, SessionUpdate{
		SessionID: sessionID,
		Update:    content,
	}, 0); err != nil {
		logger.Warn("failed to broadcast rewind update: %v", err)
	}
}

// broadcastToolCallCancelled 拒绝时把待审批工具标记为 cancelled
func broadcastToolCallCancelled(sessionID string, pending *[]funcs.ToolCall) {
	if pending == nil {
		return
	}
	obj, ok := lookupSession(sessionID)
	if !ok {
		return
	}
	for _, tool := range *pending {
		toolCallID := fmt.Sprintf("call_%d_%d_%s", obj.session.ID, obj.session.GetCurrentMessageID(), tool.ID)
		// 与直播最终状态、session/resume 回放共用同一份规范化 content/参数渲染。
		_ = broadcastSessionUpdate(sessionID, SessionUpdate{
			SessionID: sessionID,
			Update: SessionUpdateUpdate{
				SessionUpdate: "tool_call_update",
				ToolCallID:    toolCallID,
				Title:         fmt.Sprintf("[Call %s]%s", tool.Name, tool.ID),
				Kind:          u.Default(ToolNameToTypeMap, tool.Name, "other"),
				Status:        "cancelled",
				Content:       structs.BuildToolCallingContent(tool.Name, obj.session.GetCurrentMessageID(), tool.Parameters),
			},
		}, 0)
	}
}

// connCallFuncsFor 快照会话所有连接的 call 函数（用于向客户端发起请求）
func connCallFuncsFor(obj *sessionObj) []func(string, any, *string) error {
	sessionID := cwd2SessionID(obj.cwd, obj.id)
	sessionConnLock.Lock()
	connIDs := make([]uint64, len(sessionConnMap[sessionID]))
	copy(connIDs, sessionConnMap[sessionID])
	sessionConnLock.Unlock()

	connCallLock.Lock()
	callFuncs := make([]func(string, any, *string) error, 0, len(connIDs))
	for _, cid := range connIDs {
		if fn, ok := connCallMap[cid]; ok {
			callFuncs = append(callFuncs, fn)
		}
	}
	connCallLock.Unlock()
	return callFuncs
}

// signalPermission 非阻塞唤醒等待中的权限 goroutine（session/cancel 时使用）
func signalPermission(obj *sessionObj, approved bool) {
	if obj == nil {
		return
	}
	obj.permMu.Lock()
	ch := obj.permChan
	obj.permMu.Unlock()
	if ch != nil {
		select {
		case ch <- approved:
		default:
		}
	}
}

// requestPermission 发送 session/request_permission 并等待首个响应。
// 无超时：仅在回包到达或会话释放（permDone 关闭）时解除。
func requestPermission(obj *sessionObj, pending *[]funcs.ToolCall) (bool, error) {
	if obj == nil || obj.session == nil || pending == nil || len(*pending) == 0 {
		return false, fmt.Errorf("invalid permission request")
	}
	tool := (*pending)[0]
	toolCallID := fmt.Sprintf("call_%d_%d_%s", obj.session.ID, obj.session.GetCurrentMessageID(), tool.ID)
	params := RequestPermissionParams{
		SessionID: cwd2SessionID(obj.cwd, obj.id),
		Title:     fmt.Sprintf("Approve tool call: %s", tool.Name),
		Subject: &PermissionSubject{
			Type: "tool_call",
			ToolCall: &ToolCallInfo{
				ToolCallID: toolCallID,
				Title:      fmt.Sprintf("[Call %s]%s", tool.Name, tool.ID),
				Kind:       u.Default(ToolNameToTypeMap, tool.Name, "other"),
				Status:     "pending",
				Content:    structs.BuildToolCallingContent(tool.Name, obj.session.GetCurrentMessageID(), tool.Parameters),
			},
		},
		Options: []PermissionOption{
			{OptionID: "allow_once", Name: "Allow once", Kind: "allow_once"},
			{OptionID: "reject_once", Name: "Reject once", Kind: "reject_once"},
		},
	}

	id := fmt.Sprintf("perm_%d", rpcSrv.NextReqSeq())
	ch := make(chan bool, 1)
	rpcSrv.AddPending(id, func(resp u.H) {
		if err, ok := resp["error"]; ok && err != nil {
			ch <- false
			return
		}
		// 回包形状：{outcome: selected|cancelled, optionId}。结果可能为 map，序列化再解析。
		raw, merr := json.Marshal(resp["result"])
		if merr != nil {
			ch <- false
			return
		}
		var result RequestPermissionResult
		if json.Unmarshal(raw, &result) != nil {
			ch <- false
			return
		}
		ch <- (result.Outcome == "selected" && result.OptionID == "allow_once")
	})
	defer rpcSrv.RemovePending(id)

	obj.permMu.Lock()
	obj.permChan = ch
	obj.permMu.Unlock()
	defer func() {
		obj.permMu.Lock()
		obj.permChan = nil
		obj.permMu.Unlock()
	}()

	// 向会话所有连接发起请求（首个响应生效）。
	// 审批界面会展示工具参数，客户端脱敏开启时同样替换为假值。
	payload := any(params)
	if cm := obj.clientMasker(); cm != nil {
		payload = maskClientPayload(cm, params)
	}
	for _, fn := range connCallFuncsFor(obj) {
		_ = fn("session/request_permission", payload, &id)
	}

	select {
	case approved := <-ch:
		return approved, nil
	case <-obj.permDone:
		return false, fmt.Errorf("session released")
	}
}

// // broadcastCallRequest 向所有连接到该会话的客户端广播更新
// func broadcastCallRequest(sessionID string, funcName string, update any) error {
// 	logger.Debug("broadcast call \"%s\" in session %s", funcName, sessionID)

// 	sessionConnLock.Lock()
// 	connIDs := make([]uint64, len(sessionConnMap[sessionID]))
// 	copy(connIDs, sessionConnMap[sessionID])
// 	sessionConnLock.Unlock()

// 	connCallLock.Lock()
// 	callFuncs := make(map[uint64]func(string, any, *string) error)
// 	for _, cid := range connIDs {
// 		if fn, ok := connCallMap[cid]; ok {
// 			callFuncs[cid] = fn
// 		}
// 	}
// 	connCallLock.Unlock()

// 	var lastErr error
// 	for _, fn := range callFuncs {
// 		err := fn(funcName, update, nil)
// 		if err != nil {
// 			lastErr = err
// 		}
// 	}
// 	return lastErr
// }

// dbKey 规范化数据库缓存键。
//
// loadDB 过去在命中缓存之后才 filepath.Clean(pathx)，closeDB 则从不 Clean：
// 以 "/a/b/" 与 "/a/b" 两种写法访问会各建一个连接（旧连接泄漏、引用计数错乱），
// 而 closeDB 用另一种写法时永远找不到条目，连接永不关闭。
func dbKey(p string) string { return filepath.Clean(p) }

// loadDB 加载数据库连接，支持连接复用和引用计数
func loadDB(pathx string) (*gorm.DB, error) {
	if pathx == "" {
		return nil, fmt.Errorf("cwd is empty")
	}
	pathx = dbKey(pathx)
	dbLock.Lock()
	defer dbLock.Unlock()
	if obj, ok := dbs[pathx]; ok {
		obj.referCnt++
	} else {
		info, err := os.Stat(pathx)
		if err != nil || !info.IsDir() {
			return nil, fmt.Errorf("cwd not found or not a directory")
		}
		db, err := storage.InitStorage(filepath.Join(pathx, ".alkaid0"), "")
		if err != nil {
			return nil, err
		}
		dbs[pathx] = &dbObj{
			db:       db,
			referCnt: 1,
		}
	}
	return dbs[pathx].db, nil
}

// closeDB 关闭数据库连接，引用计数递减，处理资源清理
func closeDB(path string) {
	logger.Debug("close db %s", path)
	if path == "" {
		return
	}
	// 与 loadDB 使用同一规范化键，保证 "/a/b/" 也能命中 "/a/b" 的缓存条目。
	path = dbKey(path)
	dbLock.Lock()
	defer dbLock.Unlock()
	if obj, ok := dbs[path]; ok {
		obj.referCnt--
		if obj.referCnt <= 0 {
			logger.Info("release db %s", path)
			delete(dbs, path)
			db, _ := obj.db.DB()
			db.Close()
		}
	}
}

// loadSession 加载或创建会话，支持引用计数生命周期管理
// knowID为true时表示使用已知的会话ID，否则创建新会话。
// hidden 仅用于新建会话，恢复已有会话时不会改变持久化标志。
func loadSession(cwd string, id *uint32, knowID bool, hidden ...bool) (*structs.Chats, error) {
	isHidden := len(hidden) > 0 && hidden[0]
	logger.Info("load session cwd=%s id=%d knowID=%t", cwd, *id, knowID)
	sessID := ""
	if knowID {
		sessID = cwd2SessionID(cwd, *id)
	}
	sessLock.Lock()
	defer sessLock.Unlock()
	if _, ok := sessions[sessID]; !ok {
		obj := &sessionObj{
			cwd:       cwd,
			id:        0,
			ctx:       context.Background(),
			referCnt:  1,
			indexDone: make(chan struct{}),
		}

		db, err := loadDB(cwd)
		if err != nil {
			return nil, err
		}

		// Codebase 初始化（懒初始化，首次使用时自动连接）
		if err := codebase.Initialize(); err != nil {
			logger.Warn("codebase init: %v (continuing without codebase)", err)
		}

		if !knowID {
			idv, err := funcs.CreateChat(db, isHidden)
			*id = idv
			if err != nil {
				closeDB(cwd)
				return nil, err
			}
			obj.id = idv
			sessID = cwd2SessionID(cwd, idv)
		} else {
			obj.id = *id
		}

		chTemp, err := funcs.QueryChat(db, obj.id)
		if err != nil {
			closeDB(obj.cwd)
			return nil, err
		}

		chTemp.Root = cwd
		sess, err := funcs.InitChat(db, chTemp)
		if err != nil {
			closeDB(obj.cwd)
			return nil, err
		}
		sess.Root = cwd

		// 会话状态 ch.state 是持久化列，但进程内的在途回合（loop goroutine、
		// 审批等待 channel）不会跨进程存活：服务端异常退出（崩溃/被 kill）或会话
		// 在 WaitApprove/ToolCalling 期间被延迟释放后重新加载时，读到的非空闲状态
		// 都是上一个会话实例的残留。这个状态不会再有任何回调把它改回 Idle，而
		// msgQueue 的 worker 只在该状态为 Idle 时出队（见 newMsgQueue 的 isIdle），
		// 于是一旦冷加载拿到这种陈旧状态，队列里的消息与新入队的消息都会永久卡住
		// （服务端异常停止后重启会话、消息队列不再自动投递即此问题）。
		// 冷加载 = 本进程第一次见到该会话，不存在活着的回合，因此一律复位为 Idle；
		// 与 cronjob.dispatchCronPrompt 对冷加载会话的处理保持一致。
		if stale := sess.GetState(); stale != state.StateIdle {
			logger.Info("session %s: reset stale state %d to idle on cold load", sessID, stale)
			if err := sess.SaveState(state.StateIdle); err != nil {
				logger.Warn("session %s: persist reset state: %v", sessID, err)
				// 落库失败也要复位内存态：否则整个会话的消息队列会一直卡死。
				sess.SetState(state.StateIdle)
			}
			// goal 未完成却停在非空闲状态 = 进程在回合中途没了（崩溃/被 kill）。
			// 记下来，等连接 resume 上来把工作交回主 agent 继续（见
			// maybeContinueInterruptedGoal）：goal 保留，不当作任务完成。
			if strings.TrimSpace(sess.Goal) != "" {
				obj.resumeGoalPending.Store(true)
				logger.Info("session %s: detected interrupted goal turn, will continue on resume", sessID)
			}
		}

		// 注册 ACP plan 推送回调：task 工具修改 @task 后触发，向会话所有客户端广播完整 plan。
		sess.SetTerminalPushFn(func(terminalID, status, content string) {
			if err := broadcastTerminalUpdate(sessID, terminalID, status, content, "incremental", sess); err != nil {
				logger.Warn("failed to broadcast terminal update: %v", err)
			}
		})
		// workflow 事件与终态走会话级有序队列：落库与广播移出 Python stdout
		// 拷贝协程，事件与终态之间保持先后顺序（见 workflow_queue.go）。
		wfQueue := newWorkflowQueue(processWorkflowQueueItem)
		obj.workflowQueue = wfQueue
		sess.SetWorkflowEventFn(func(runID string, event any) {
			enqueueWorkflowEvent(wfQueue, sessID, runID, event)
		})
		sess.SetWorkflowStopFn(func(runID, status string, result any) {
			enqueueWorkflowFinalize(wfQueue, sessID, runID, status, result)
		})
		sess.SetShellStopFn(func(runID, command string, result any) {
			r, ok := result.(*runTool.Result)
			if !ok || r == nil {
				return
			}
			if err := broadcastSessionUpdate(sessID, SessionUpdate{
				SessionID: sessID,
				Update: SessionUpdateUpdate{
					SessionUpdate: "alk.cxykevin.top/shell_stop",
					// runId 与 terminalId 统一为同一个 @temp/run/<n>。
					RunID:      runID,
					TerminalID: runID,
					Command:    command,
					Status:     "stop",
					Success:    r.Success,
					Killed:     r.Killed,
				},
			}, 0); err != nil {
				logger.Warn("failed to broadcast shell stop: %v", err)
			}
			// 终端停止（被终止或自行结束）只广播事件，不再作为内部运行时通知注入 loop：
			// 不会自动触发新一轮模型请求。模型只在下一次用户输入、或主动查询
			// （run 的 wait / 读取 @temp/run/<n>）时才会看到命令结果
			// （见 docs/acp/extension.md §2.3）。
		})
		// 工具执行进度（file 复制等长任务）：直接广播 tool_call_update(status=in_progress)，
		// 不写库；工具结束后的最终状态广播会覆盖这一条内容。
		sess.SetToolProgressFn(func(toolCallID, toolName, content string) {
			if err := broadcastSessionUpdate(sessID, SessionUpdate{
				SessionID: sessID,
				Update: SessionUpdateUpdate{
					SessionUpdate: "tool_call_update",
					ToolCallID:    toolCallID,
					Kind:          ToolNameToTypeMap[toolName],
					Status:        "in_progress",
					Content:       []u.H{{"type": "text", "text": content}},
				},
			}, 0); err != nil {
				logger.Warn("failed to broadcast tool progress: %v", err)
			}
		})
		// 工具即将执行前的状态包（ExecuteToolCalls 在 OnHook 写好完整展示内容后、真正执行前
		// 调用）：广播 tool_call_update(status=pending)。流式预览按 100ms 限流、且进 WaitApprove
		// 前会被 ClearToolCalling 清空，自动审批直接执行时客户端可能收不到最后一个工具调用的
		// 状态包；这里补一条 pending，执行结束后最终状态会再覆盖为 completed/cancelled。
		sess.SetToolCallPendingFn(func(toolCallID, toolName string, content any) {
			toolID := ""
			if stx := strings.SplitN(toolCallID, "_", 4); len(stx) == 4 {
				toolID = stx[3]
			}
			title := fmt.Sprintf("[Call %s]%s", toolName, toolID)
			if err := broadcastSessionUpdate(sessID, SessionUpdate{
				SessionID: sessID,
				Update: SessionUpdateUpdate{
					SessionUpdate: "tool_call_update",
					ToolCallID:    toolCallID,
					Kind:          u.Default(ToolNameToTypeMap, toolName, "other"),
					Status:        "pending",
					Title:         title,
					Content:       content,
				},
			}, 0); err != nil {
				logger.Warn("failed to broadcast tool pending: %v", err)
			}
		})
		sess.SetPlanPushFn(func(entries []structs.PlanEntry) {
			err := broadcastSessionUpdate(sessID, SessionUpdate{
				SessionID: sessID,
				Update: SessionUpdateUpdate{
					SessionUpdate: "plan_update",
					Plan: &PlanItems{
						Type:    "items",
						PlanID:  fmt.Sprintf("plan_%d", sess.ID),
						Entries: entries,
					},
				},
			}, 0)
			if err != nil {
				logger.Warn("failed to broadcast plan update: %v", err)
			}
		})

		// 会话 goal 变更（@goal 编辑 / /goal 命令 / goal/set RPC）统一广播快照。
		sess.SetGoalPushFn(func(goal string) {
			broadcastGoalUpdate(sess, sessID)
		})

		// 后台启动 codebase 索引。
		// 必须在 QueryChat/InitChat 验证会话真实存在并成功之后再启动：
		// 若过早启动，会话无效（QueryChat/InitChat 失败）时 goroutine 仍会 loadDB
		// 打开 db.sqlite，且无人负责关闭，导致连接泄漏——Windows 上 TempDir 清理
		// 无法删除被占用文件（TestSessionLoadColdRestore 子测试2 曾触发）。
		// 无 embedding 模型时 RunIndex 自动降级为 BM25-only（仅建立全文索引，不嵌向量），
		// 因此这里不再以 IsEmbeddingConfigured 守卫。
		// indexDone 在 goroutine 完成后关闭，供测试等待异步索引结束（见 TestSessionLoadColdRestore）。
		go func() {
			defer close(obj.indexDone)
			if err := codebase.RunIndex(context.Background(), cwd, nil); err != nil {
				// 索引被拒绝（根目录/家目录/系统目录）或扫描失败时不再补 tempfs：
				// 否则会为该目录打开（甚至创建）codebase 库，对本来不该索引的位置
				// 留下副作用。会话历史索引与会话库绑定，照常执行。
				logger.Debug("auto index: %v", err)
			} else {
				indexTempfs(cwd)
			}
			// 历史索引：只补当前会话（其它会话由 /index history 或释放兜底处理）。
			indexSessionHistory(sess, cwd)
		}()

		obj.loop = loop.New(sess)
		obj.activeAgentMessages = make(map[uint64]*activeAgentMessage)
		obj.permDone = make(chan struct{})
		// 设置回调接收流式响应
		obj.loopCallback = func(resp loop.AIResponse) {
			logger.Debug("callback respose ID=%d", resp.MsgID)
			// 请求重试通知：只广播 retry 事件，不进入消息/状态流。
			if resp.Retry != nil {
				broadcastRetryEvent(sessID, resp.Retry)
				return
			}
			// 客户端展示脱敏（DataMask.MaskClientMessages）：正文/思考按流式 AC
			// 替换已知敏感值，跨 chunk 被切开的值也能完整命中。
			cm := obj.clientMasker()
			// 串行化快照和广播：新连接要么先看到本次广播，要么从快照补齐，不能出现空档。
			obj.streamMu.Lock()
			if cm != nil {
				// 消息切换时先刷出上一条消息被扣留的敏感值前缀。
				if obj.clientMaskMsgID != 0 && resp.MsgID != obj.clientMaskMsgID {
					flushClientMaskStreams(obj, cm, sessID, obj.clientMaskMsgID)
					obj.clientMaskMsgID = 0
				}
				if resp.MsgID != 0 && (resp.ThinkingContext != "" || resp.Content != "") {
					obj.clientMaskMsgID = resp.MsgID
					resp.ThinkingContext = cm.Stream(mask.StreamKey{
						Choice: int(resp.MsgID), Kind: mask.StreamKindReasoning,
					}, resp.ThinkingContext)
					resp.Content = cm.Stream(mask.StreamKey{
						Choice: int(resp.MsgID), Kind: mask.StreamKindContent,
					}, resp.Content)
				}
			}
			if resp.MsgID != 0 && (resp.ThinkingContext != "" || resp.Content != "") {
				active := obj.activeAgentMessages[resp.MsgID]
				if active == nil {
					active = &activeAgentMessage{}
					// 兜底：数据库里若已有本轮更早的内容（历史库、崩溃恢复合并过的残留），
					// 先纳入快照再追加本次 delta。正常流式过程中内容列是空的——正文只在
					// 收尾事务里写一次（见 provider/request 的 stream_chunks 追加日志）。
					var persisted structs.Messages
					if err := sess.DB.Where("id = ? AND chat_id = ?", resp.MsgID, sess.ID).First(&persisted).Error; err == nil {
						active.Content = persisted.Delta
						active.Thinking = persisted.ThinkingDelta
					}
					// 快照同样必须脱敏：数据库里是原文，直接拼进去会让中途加入的
					// 客户端先看到一段原文、再接着看假值。
					if cm != nil {
						active.Content = cm.Text(active.Content)
						active.Thinking = cm.Text(active.Thinking)
					}
					obj.activeAgentMessages[resp.MsgID] = active
				}
				active.Thinking += resp.ThinkingContext
				active.Content += resp.Content
				active.AgentID = resp.AgentID
			}
			// 处理thinking内容（ACP v2：messageId 必填）
			if resp.ThinkingContext != "" {
				err = broadcastSessionUpdate(sessID, SessionUpdate{
					SessionID: sessID,
					Update: SessionUpdateUpdate{
						SessionUpdate: "agent_thought_chunk",
						MessageID:     msgID(resp.MsgID),
						Content:       u.H{"type": "text", "text": resp.ThinkingContext},
						AgentStatus:   new(u.ValDefault(resp.AgentID, "")),
					},
				}, 0)
				if err != nil {
					logger.Warn("failed to broadcast session update: %v", err)
				}
			}
			// 处理内容delta（ACP v2：messageId 必填）
			if resp.Content != "" {
				err = broadcastSessionUpdate(sessID, SessionUpdate{
					SessionID: sessID,
					Update: SessionUpdateUpdate{
						SessionUpdate: "agent_message_chunk",
						MessageID:     msgID(resp.MsgID),
						Content:       u.H{"type": "text", "text": resp.Content},
						AgentStatus:   new(u.ValDefault(resp.AgentID, "")),
					},
				}, 0)
				if err != nil {
					logger.Warn("failed to broadcast session update: %v", err)
				}
			}
			obj.streamMu.Unlock()

			if resp.SummaryFlag {
				err = broadcastSessionUpdate(sessID, SessionUpdate{
					SessionID: sessID,
					Update: SessionUpdateUpdate{
						SessionUpdate: "alk.cxykevin.top/summary",
						Content: u.H{
							"type": "text",
							"text": resp.SummaryText,
						},
					},
				}, 0)
				if err != nil {
					logger.Warn("failed to broadcast session update: %v", err)
				}
				// compress 完成后重生成 AI 标题（用户已设置手动标题则跳过）。
				// 自动 compress（doAutoSummary）与 /compress 命令都汇聚于此分支。
				if resp.SummaryText != "" && sess.Title == "" {
					generateTitle(sess, sessID, true)
				}
			}

			// rewind 操作结果（成功/失败）报告给会话所有客户端（见 docs/acp/extension.md §2.7）。
			if resp.Rewind != nil {
				broadcastRewindResult(sessID, resp.Rewind)
			}

			// 最终工具调用状态（ACP v2 tool_call_update）：streaming=false 标记的条目
			// （审批后 ExecuteToolCalls 阶段 OnHook 写入，session.State=StateToolCalling）。
			// 任意回调到达时立即广播——不能依赖 session.State 判断（审批后空 AIResponse 与
			// 新一轮流式存在 State 竞态），按标记最可靠。
			if finalCtx, finalTyp, finalRunIDs, finalTerminalIDs := sess.TakeFinalToolCallingWithIDs(); len(finalCtx) != 0 {
				toolStatus := "pending"
				if sess.GetToolState() == 1 {
					toolStatus = "completed"
				} else if sess.GetToolState() == 2 {
					toolStatus = "cancelled"
				}
				for id, val := range finalCtx {
					stx := strings.SplitN(id, "_", 4)
					s := ""
					if len(stx) == 4 {
						s = stx[3]
					}
					err = broadcastSessionUpdate(sessID, SessionUpdate{
						SessionID: sessID,
						Update: SessionUpdateUpdate{
							SessionUpdate:  "tool_call_update",
							ToolCallID:     id,
							Kind:           ToolNameToTypeMap[finalTyp[id]],
							Status:         toolStatus,
							Title:          fmt.Sprintf("[Call %s]%s", finalTyp[id], s),
							Content:        val,
							RunID:          finalRunIDs[id],
							ToolTerminalID: finalTerminalIDs[id],
						},
					}, 0)
					if err != nil {
						logger.Warn("failed to broadcast session update: %v", err)
					}
				}
				sess.SetLatest(finalCtx, finalTyp)
			}

			// 流式增量工具调用预览（ACP v2 tool_call_update status=streaming，0.1s 限流）：
			// streaming=true 标记的条目（AI 正在生成工具调用，session.State=StateReciving 时
			// OnHook 写入）。限流推送完整快照，客户端按 toolCallId patch（覆盖）渲染；
			// 限流未通过时跳过广播但不清空，保留供下个 chunk。
			if sess.HasToolCalling() {
				now := time.Now()
				if obj.lastToolStreamTime.IsZero() || now.Sub(obj.lastToolStreamTime) >= toolStreamInterval {
					obj.lastToolStreamTime = now
					ctx, typ := sess.TakeStreamingToolCalling()
					for id, val := range ctx {
						stx := strings.SplitN(id, "_", 4)
						s := ""
						if len(stx) == 4 {
							s = stx[3]
						}
						// 流式预览同样用完整参数规范化：预览、最终状态与 session/resume
						// 回放的 content 一致，客户端不会在完成时看到内容跳变。
						rawParams := sess.TakeToolCallingRawParams(id)
						err = broadcastSessionUpdate(sessID, SessionUpdate{
							SessionID: sessID,
							Update: SessionUpdateUpdate{
								SessionUpdate: "tool_call_update",
								ToolCallID:    id,
								Kind:          ToolNameToTypeMap[typ[id]],
								Status:        "streaming",
								Title:         fmt.Sprintf("[Call %s]%s", typ[id], s),
								Content:       structs.NormalizeToolCallingContent(val, rawParams),
							},
						}, 0)
						if err != nil {
							logger.Warn("failed to broadcast session update: %v", err)
						}
					}
				}
			}

			// usage → ACP v2 usage_update（used/size）
			if resp.Usage != nil {
				if resp.Usage.TotalTokens != 0 || resp.Usage.PromptTokens != 0 || resp.Usage.CompletionTokens != 0 || resp.Usage.CachedTokens != 0 {
					err = broadcastSessionUpdate(sessID, SessionUpdate{
						SessionID: sessID,
						Update: SessionUpdateUpdate{
							SessionUpdate: "usage_update",
							Used:          uint64(resp.Usage.TotalTokens),
							Size:          currentTokenLimit(sess),
						},
					}, 0)
				}
			}

			// 本轮内容流已结束（结束 / 取消 / 等待审批）：刷出脱敏替换器
			// 扣留的尾巴，否则消息末尾的少许字节会丢失。
			if cm != nil && resp.StopReason != loop.StopReasonNone && obj.clientMaskMsgID != 0 {
				obj.streamMu.Lock()
				flushClientMaskStreams(obj, cm, sessID, obj.clientMaskMsgID)
				obj.clientMaskMsgID = 0
				obj.streamMu.Unlock()
			}

			// 停止分支：广播 idle state_update（stopReason）并结束本轮。
			// 错误也并入 idle（stopReason=refusal + 私有 error_msg）。
			if resp.StopReason != loop.StopReasonNone && resp.StopReason != loop.StopReasonPendingTool {
				// 本轮结束后不再把消息视为活跃流，后续 resume 应从持久化历史回放。
				// 必须清空整张表而不是只删 resp.MsgID：取消（StopReasonUser 回调的
				// MsgID 为 0）、等待审批后重启的新消息、子代理消息等都会留下永远
				// 不会被停止事件命中的条目，导致 map 只增不减，且重连时补发早已
				// 结束轮次的陈旧内容。
				obj.streamMu.Lock()
				clear(obj.activeAgentMessages)
				obj.streamMu.Unlock()
				// cron 触发回合结束：解除保活标记，延迟释放随后按空闲语义回收会话。
				sessLock.Lock()
				obj.cronHold = false
				sessLock.Unlock()
				var errMsg string
				if resp.Error != nil {
					errMsg = resp.Error.Error()
					logger.Warn("callback respose error in Session=%d, ID=%d error=%s", sess.ID, resp.MsgID, errMsg)
				}
				broadcastStateUpdate(sessID, "idle", ReasonMap[resp.StopReason], errMsg)
				// 本轮结束：唤醒消息队列，空闲时派发下一条排队输入。
				if obj.msgQueue != nil {
					obj.msgQueue.wakeup()
				}
				// 自动标题：首次正常请求 end_turn 且无错误（原 SessionPrompt 触发逻辑迁到此处）
				if resp.StopReason == loop.StopReasonModel && resp.Error == nil &&
					sess.Title == "" && sess.AITitle == "" {
					generateTitle(sess, sessID, false)
				}
				// 回合结束：把本轮（user + 最后一条 assistant 正文）写入会话历史索引。
				// 同步落 BM25，向量嵌入由 codebase 队列异步完成；本回调随后返回，
				// 会话释放的 WaitCallback 会等它结束，避免释放后仍写索引库。
				indexLastHistoryTurn(sess, sess.Root)
				// 回合结束（end_turn / cancelled / refusal）：同步执行 OnTaskFinish 钩子
				// （阻塞到命令退出），钩子拿到 SESSION_ID / SESSION_PATH。
				hooks.Run(hooks.EventTaskFinish, sess.ID, sess.Root)
				return
			}

			// 待审批分支：requires_action + 发起 session/request_permission
			if resp.StopReason == loop.StopReasonPendingTool {
				logger.Info("request pending tool call to Session=%d, ID=%d", sess.ID, resp.MsgID)
				broadcastStateUpdate(sessID, "requires_action", "", "")
				pending := resp.PendingTool
				pendingMsgID := resp.MsgID
				go func() {
					approved, perr := requestPermission(obj, pending)
					if perr != nil {
						return // 会话释放
					}
					// 守卫：会话须仍在 WaitApprove 且当前待审批消息未被新的工具调用替换
					// （权限未决时第二个 prompt 到达会拒绝旧的工具并可能产生新的 WaitApprove）
					if obj.session.GetState() != state.StateWaitApprove || obj.session.GetCurrentMessageID() != pendingMsgID {
						return
					}
					if approved {
						broadcastStateUpdate(sessID, "running", "", "")
						// 审批身份绑定：把用户批准的那条消息 ID 一并传入，执行前再校验一次，
						// 避免"校验通过后、执行前"待审批消息被并发替换时误执行新消息的工具。
						if err := obj.loop.ApproveWithID(pendingMsgID); err != nil {
							logger.Warn("approve error: %v", err)
						}
					} else {
						// reject_once == cancel：结束本轮，不执行、不踢 loop
						broadcastToolCallCancelled(sessID, pending)
						broadcastStateUpdate(sessID, "idle", "cancelled", "")
						if err := request.RejectToolCallsNoDeactivate(obj.session, "rejected by user", nil); err != nil {
							logger.Warn("reject error: %v", err)
						}
					}
				}()
			}

		}
		obj.loop.SetCallback(obj.loopCallback)
		obj.startSessionLoop(obj.loop)

		obj.session = sess
		sess.ReferCount = 1
		sessions[sessID] = obj
		agentCallList[sessID] = make(map[string]func())

		// 会话级消息队列：从 MsgQueueItems 恢复未处理项，启动 dispatcher。
		// 队列项不写入 Messages，只有出队时才落主消息库。
		obj.msgQueue = newMsgQueue(
			sess.ID,
			sess.DB,
			func() bool { return sess.GetState() == state.StateIdle },
			obj.dispatchMsgQueueItem,
			func(ev msgQueueEvent) { broadcastMsgQueueEvent(sessID, ev) },
		)
		if err := obj.msgQueue.load(); err != nil {
			logger.Warn("load message queue for session %s: %v", sessID, err)
		}
		obj.msgQueue.start()
		// 不在这里 wakeup：冷加载时本会话还没有连接绑定（conn 注册发生在
		// loadSession 之后），此刻 wakeup 会让 worker 立刻派发队列项并广播
		// user_message/running，但那些广播没有任何接收者；随后 resume 的客户端
		// 只看到默认空闲状态，而服务端已经跑起来了，停止键因此失效（实测于 alcoh）。
		// 改由调用方在连接注册后唤醒：SessionNew / SessionResume 见各自函数，
		// cron 投递见 dispatchCronPrompt。worker 本身仍在此启动，保持队列可用。

		// 会话加载是一个天然的空闲时刻：顺手淘汰过期的脱敏映射
		// （见 maskevict.go，节流 + 有活跃流时跳过）。
		maybeEvictKeyMappings(cwd, sess.DB)
		return sess, nil
	}
	// 会话已存在，递增引用计数（在锁保护下）
	obj := sessions[sessID]
	obj.referCnt++
	return obj.session, nil
}

// closePermDone 关闭会话的权限等待信号（防重复关闭；permDone 未初始化时为 no-op）
func (obj *sessionObj) closePermDone() {
	if obj == nil || obj.permDone == nil {
		return
	}
	obj.permDoneOnce.Do(func() { close(obj.permDone) })
}

// stopMsgQueue 停止会话的消息队列 dispatcher；必须在 closeDB 之前调用，
// 避免 worker 在数据库关闭后仍在写队列表或主消息表。
func (obj *sessionObj) stopMsgQueue() {
	if obj == nil || obj.msgQueue == nil {
		return
	}
	obj.msgQueue.stop()
}

// goalResumeNotice 续接被中断的 goal 回合时注入给主 agent 的运行时通知。
// 走 NotifySystem（不落库用户消息），因此客户端只会看到 agent 继续工作。
const goalResumeNotice = "The previous turn was interrupted before it finished: the alkaid0 process stopped " +
	"mid-turn (crash or kill), so nothing was lost from the conversation history, but the turn itself was cut off. " +
	"The session goal is still active. Continue working toward it from where you left off, " +
	"re-check the current state of the workspace before acting, and do not redo work that is already done."

// maybeContinueInterruptedGoal 处理「回合中途退出（崩溃/被 kill）且 goal 未完成」的续接。
//
// 冷加载已经把陈旧的运行状态复位为 Idle（见 loadSession），goal 也不会被动清空，
// 但没有任何东西会把那一轮接着跑完。这里在连接 resume 之后把工作交回主 agent：
//   - 先切回主 agent：崩溃可能停在子代理或 goal-check 里，续接轮不该被当成校验轮；
//   - 有排队消息时不插入通知——排队消息本身就会继续任务，避免多跑一轮；
//   - 用 NotifySystem 触发（不落库用户消息），并先补一条 running 广播，
//     因为这条路径不经过 msgqueue 的 running 广播。
func (obj *sessionObj) maybeContinueInterruptedGoal() {
	if obj == nil || obj.loop == nil || obj.session == nil {
		return
	}
	if !obj.resumeGoalPending.Swap(false) {
		return
	}
	sess := obj.session
	if strings.TrimSpace(sess.Goal) == "" || sess.GetState() != state.StateIdle {
		return
	}
	if err := agents.ResetToMainAgent(sess); err != nil {
		logger.Warn("session %d: failed to reset agent before continuing goal: %v", sess.ID, err)
	}
	if obj.msgQueue != nil {
		if _, items := obj.msgQueue.snapshot(); len(items) > 0 {
			return
		}
	}
	broadcastStateUpdate(cwd2SessionID(obj.cwd, sess.ID), "running", "", "")
	if err := obj.loop.NotifySystem(goalResumeNotice); err != nil {
		logger.Warn("session %d: failed to continue interrupted goal: %v", sess.ID, err)
	}
}

// loopJoinTimeout 释放会话时等待 loop goroutine 退出的上限；超时只告警，不阻塞释放。
var loopJoinTimeout = 5 * time.Second

// startSessionLoop 启动 loop goroutine 并纳入 loopWG 跟踪。
func (obj *sessionObj) startSessionLoop(lp *loop.Object) {
	if obj == nil || lp == nil {
		return
	}
	obj.loopLifecycleMu.Lock()
	defer obj.loopLifecycleMu.Unlock()
	if obj.loopReleasing {
		return
	}
	obj.loopWG.Go(func() {
		lp.Start(context.Background())
	})
}

// releaseSessionLoop 阻止新的 loop 启动，并等待已启动的 loop goroutine 退出。
// 必须在 closeDB 之前调用：Cancel 只是异步信号，loop 仍可能在使用 sess.DB。
func (obj *sessionObj) releaseSessionLoop() {
	if obj == nil {
		return
	}
	obj.loopLifecycleMu.Lock()
	obj.loopReleasing = true
	obj.loopLifecycleMu.Unlock()
	done := make(chan struct{})
	go func() {
		obj.loopWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(loopJoinTimeout):
		logger.Warn("session %d: loop did not exit within %v, closing db anyway", obj.id, loopJoinTimeout)
	}
}

// stopWorkflowQueue 停止会话的 workflow 事件队列：排空已入队的事件与终态后返回。
func (obj *sessionObj) stopWorkflowQueue() {
	if obj == nil || obj.workflowQueue == nil {
		return
	}
	obj.workflowQueue.stop()
}

// releaseSessionResources 释放一个已从会话注册表摘除的会话的全部运行态资源。
//
// 调用方必须先持 sessLock 执行 delete(sessions, sessionID)（并停止 releaseTimer），
// 本函数在锁外执行，可能阻塞（join loop goroutine、等待索引 goroutine）。
// closeSession、延迟释放与强制 GC（ForceGC）共用同一条清理序列，
// 避免各路径遗漏步骤或在顺序上出现 use-after-close。
func releaseSessionResources(obj *sessionObj, sessionID string) {
	if obj == nil {
		return
	}
	if obj.loop != nil {
		obj.loop.Cancel()
	}
	obj.closePermDone()
	// 先停消息队列 worker，再 join loop / 关 DB：worker 可能仍在写主消息库。
	obj.stopMsgQueue()
	// join loop 后再关 DB：否则 loop 仍可能在使用 sess.DB（use-after-close）。
	obj.releaseSessionLoop()
	// SetCallback 的回调 goroutine 不属于 loop 主 goroutine，releaseSessionLoop
	// 无法 join 它；它可能仍在向客户端广播并访问 sess.DB，这里显式等待。
	if obj.loop != nil && !obj.loop.WaitCallback(5*time.Second) {
		logger.Warn("session %s: callback goroutine still running after 5s, closing DB anyway", sessionID)
	}
	waitIndex := indexChatHistoryIncremental(obj.session, obj.cwd)
	obj.stopWorkflowQueue()
	closeDB(obj.cwd)
	// 等后台索引收尾后再返回：它可能重新打开该目录的索引库，与释放后的目录清理相互踩踏。
	if !waitIndex(5 * time.Second) {
		logger.Warn("session %s: chat history index goroutine still running after 5s", sessionID)
	}
}

// closeSession 关闭会话，引用计数递减，处理资源清理
func closeSession(sessionID string) {
	var released *sessionObj
	sessLock.Lock()
	if obj, ok := sessions[sessionID]; ok {
		obj.session.ReferCount--
		logger.Debug("close session ID=%s count=%d", sessionID, obj.session.ReferCount)
		if obj.session.ReferCount <= int32(0) {
			logger.Info("release session ID=%s", sessionID)
			// 停止延迟释放定时器，防止 timer 泄漏
			if obj.releaseTimer != nil {
				obj.releaseTimer.Stop()
				obj.releaseTimer = nil
			}
			// 先摘除注册表，再在锁外 cancel/join/关库：等待 loop 退出可能耗时，
			// 不能持 sessLock 阻塞其他会话的操作。
			delete(sessions, sessionID)
			delete(agentCallList, sessionID)
			released = obj
		}
	}
	sessLock.Unlock()
	if released == nil {
		return
	}
	releaseSessionResources(released, sessionID)
}

// cancelSessionRelease 取消会话的延迟释放定时器
// 在客户端重新连接时调用，防止会话被错误释放
func cancelSessionRelease(sessionID string) {
	sessLock.Lock()
	defer sessLock.Unlock()
	if obj, ok := sessions[sessionID]; ok && obj.releaseTimer != nil {
		obj.releaseTimer.Stop()
		obj.releaseTimer = nil
	}
}

// SessionGetBackgroundRequest 获取后台模式状态的请求
type SessionGetBackgroundRequest struct {
	SessionID string `json:"sessionId"`
}

// SessionGetBackgroundResponse 获取后台模式状态的响应
type SessionGetBackgroundResponse struct {
	Background bool `json:"background"`
}

// SessionGetBackground 获取会话的后台运行模式状态
func SessionGetBackground(req SessionGetBackgroundRequest, call func(string, any, *string) error, connID uint64) (SessionGetBackgroundResponse, error) {
	if req.SessionID == "" {
		return SessionGetBackgroundResponse{}, fmt.Errorf("sessionId is empty")
	}
	_, _, err := sessionID2Cwd(req.SessionID)
	if err != nil {
		return SessionGetBackgroundResponse{}, fmt.Errorf("invalid sessionId: %v", err)
	}

	sessLock.Lock()
	obj, ok := sessions[req.SessionID]
	sessLock.Unlock()
	if !ok {
		return SessionGetBackgroundResponse{}, fmt.Errorf("session not found")
	}
	return SessionGetBackgroundResponse{Background: obj.background.Load()}, nil
}

// broadcastActiveTerminals sends a complete active-terminal snapshot to every client.
func broadcastActiveTerminals(sessionID string, sess *structs.Chats) error {
	return broadcastTerminalUpdate(sessionID, "", "", "", "full", sess)
}

func broadcastTerminalUpdate(sessionID, terminalID, status, content, updateType string, sess *structs.Chats) error {
	if sess == nil {
		return nil
	}
	resp, err := SessionTerminalList(SessionTerminalListRequest{SessionID: sessionID}, nil, 0)
	if err != nil {
		return err
	}
	// 终端 ID 在工作目录内唯一：按该会话的工作目录取内容快照。
	if workspace, werr := sessionWorkspaceOf(sessionID); werr == nil {
		for i := range resp.Terminals {
			job := runTool.Default.Status(workspace, resp.Terminals[i].TerminalID)
			if job == nil {
				continue
			}
			resp.Terminals[i].Content = job.Content()
			// 该终端是 workflow（或已变为 workflow）时，随推送附带 workflow 快照通知。
			if isWorkflowTerminal(job) {
				resp.Terminals[i].Workflow = true
				broadcastWorkflowSnapshot(sessionID, sess.ID, sess.Root, resp.Terminals[i].TerminalID, job)
			}
		}
	}
	// 活动终端帧不能拆分（客户端把 full 快照当作活动列表整体替换）：内容总量裁到
	// 单帧预算；顶层增量内容同样限制在单终端上限以内，避免大输出把连接打断。
	resp.Terminals = capTerminalContentBudget(resp.Terminals, terminalFrameContentLimit)
	update := SessionUpdateUpdate{SessionUpdate: "alk.cxykevin.top/terminal_update", Terminals: resp.Terminals, TerminalUpdateType: updateType}
	if terminalID != "" {
		update.TerminalID = terminalID
		update.Status = status
		update.Content = truncateTerminalContent(content, terminalHistoryFrameItemLimit)
	}
	return broadcastSessionUpdate(sessionID, SessionUpdate{SessionID: sessionID, Update: update}, 0)
}

// SessionTerminalListRequest lists active runtime terminals for one session.
type SessionTerminalListRequest struct {
	SessionID string `json:"sessionId"`
}

type SessionTerminalInfo struct {
	TerminalID string `json:"terminalId"`
	SessionID  string `json:"sessionId"`
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	Command    string `json:"command"`
	Reason     string `json:"reason,omitempty"`
	AgentID    string `json:"agentId,omitempty"`
	ToolID     string `json:"toolId,omitempty"`
	Content    string `json:"content,omitempty"`
	CreatedAt  string `json:"createdAt"`
	// Restored 标记该条目来自持久化副本（服务端重启后内存中已无该终端），
	// 此时只有 content 可信，kind/command/时间等元数据为空。
	Restored bool `json:"restored,omitempty"`
	// Workflow 标记该终端是 workflow（run type=python 且 import dynworkflow）：
	// terminalId 即该 workflow 的 runId，可用 workflow/status 取完整 graph 与事件日志。
	// 服务端在返回/推送该终端时还会附带一条 workflow 快照通知（见 §3.2）。
	Workflow bool `json:"workflow,omitempty"`
}

type SessionTerminalListResponse struct {
	Terminals []SessionTerminalInfo `json:"terminals"`
}

type SessionTerminalStatusRequest struct {
	SessionID  string `json:"sessionId"`
	TerminalID string `json:"terminalId"`
}

type SessionTerminalStatusResponse struct {
	Terminal SessionTerminalInfo `json:"terminal"`
}

type SessionTerminalStopRequest struct {
	SessionID  string `json:"sessionId"`
	TerminalID string `json:"terminalId"`
}
type SessionTerminalStopResponse struct {
	TerminalID string `json:"terminalId"`
	Status     string `json:"status"`
}

// sessionWorkspaceOf 返回会话的**工作目录**（终端 ID 的命名空间）。
// workspace 是一个工作目录而不是会话：同一目录下可以有多个会话，共享同一序号空间，
// 因此终端 ID 在工作目录内唯一；服务端按会话解析出其工作目录后在该目录内匹配终端。
func sessionWorkspaceOf(sessionID string) (string, error) {
	// 会话的工作目录即其 sessionId 中的 cwd（session.Root）。
	workspace, _, err := sessionID2Cwd(sessionID)
	if err != nil {
		return "", fmt.Errorf("invalid sessionId: %v", err)
	}
	return workspace, nil
}

// validateTerminalID 校验并规范化终端 ID：必须是统一格式 @temp/run/<n>
// （也接受 temp obj 内部路径 run/<n>），前缀不符即拒绝。
func validateTerminalID(terminalID string) (string, error) {
	if terminalID == "" {
		return "", fmt.Errorf("terminalId is empty")
	}
	id, ok := runTool.NormalizeID(terminalID)
	if !ok {
		return "", fmt.Errorf("invalid terminalId %q: expected %s<n>", terminalID, runTool.RunIDPrefix)
	}
	return id, nil
}

func validateTerminalSession(sessionID string) (uint32, error) {
	if sessionID == "" {
		return 0, fmt.Errorf("sessionId is empty")
	}
	_, id, err := sessionID2Cwd(sessionID)
	if err != nil {
		return 0, fmt.Errorf("invalid sessionId: %v", err)
	}
	return id, nil
}

// terminalInfo 把一次 run 任务转换为终端信息（list / status / history 共用同一份描述，
// 内容取自任务的内容快照，即终端全量推送所使用的数据）。
func terminalInfo(job *runTool.Job, sessionID string) SessionTerminalInfo {
	kind := job.BackgroundKind
	if kind == "" {
		kind = "foreground"
	}
	return SessionTerminalInfo{TerminalID: job.ID, SessionID: sessionID, Kind: kind, Status: job.Status().String(), Command: job.DisplayCommand, Reason: job.Reason, AgentID: job.AgentID, ToolID: job.ToolID, Content: job.Content(), CreatedAt: job.CreatedAt.UTC().Format(time.RFC3339), Workflow: isWorkflowTerminal(job)}
}

// sortTerminalInfos 按创建时间（再按终端 ID）排序，保证同一会话的返回顺序稳定。
func sortTerminalInfos(items []SessionTerminalInfo) {
	slices.SortFunc(items, func(a, b SessionTerminalInfo) int {
		return strings.Compare(a.CreatedAt+"\x00"+a.TerminalID, b.CreatedAt+"\x00"+b.TerminalID)
	})
}

func SessionTerminalList(req SessionTerminalListRequest, call func(string, any, *string) error, _ uint64) (SessionTerminalListResponse, error) {
	id, err := validateTerminalSession(req.SessionID)
	if err != nil {
		return SessionTerminalListResponse{}, err
	}
	workspace, err := sessionWorkspaceOf(req.SessionID)
	if err != nil {
		return SessionTerminalListResponse{}, err
	}
	jobs := runTool.Default.ListActive(workspace, id)
	items := make([]SessionTerminalInfo, 0, len(jobs))
	for _, job := range jobs {
		items = append(items, terminalInfo(job, req.SessionID))
	}
	sortTerminalInfos(items)
	// 活动终端列表不能拆帧：限制条目数与内容总量，内容裁到单帧预算。
	items = capTerminalInfos(items, terminalListMaxCount, terminalListContentLimit)
	items = capTerminalContentBudget(items, terminalFrameContentLimit)
	// 列表中的 workflow 终端同样附推快照通知，客户端无需再逐个调用 workflow/status。
	if call != nil {
		for i := range items {
			if !items[i].Workflow {
				continue
			}
			pushWorkflowSnapshot(call, req.SessionID, workspace, id, items[i].TerminalID, runTool.Default.Status(workspace, items[i].TerminalID))
		}
	}
	return SessionTerminalListResponse{Terminals: items}, nil
}

func SessionTerminalStatus(req SessionTerminalStatusRequest, call func(string, any, *string) error, connID uint64) (SessionTerminalStatusResponse, error) {
	id, err := validateTerminalSession(req.SessionID)
	if err != nil {
		return SessionTerminalStatusResponse{}, err
	}
	terminalID, err := validateTerminalID(req.TerminalID)
	if err != nil {
		return SessionTerminalStatusResponse{}, err
	}
	workspace, err := sessionWorkspaceOf(req.SessionID)
	if err != nil {
		return SessionTerminalStatusResponse{}, err
	}
	job := runTool.Default.Status(workspace, terminalID)
	if job == nil {
		return SessionTerminalStatusResponse{}, fmt.Errorf("terminal %s not found", terminalID)
	}
	if job.SessionID != id {
		return SessionTerminalStatusResponse{}, fmt.Errorf("terminal %s does not belong to session %s", terminalID, req.SessionID)
	}
	terminal := terminalInfo(job, req.SessionID)
	// 单终端内容也必须留在单帧上限内（完整内容可按 terminalId 重新调用，
	// 仍受同样约束；更早的完整输出见终端自身的日志/输出文件）。
	terminal.Content = truncateTerminalContent(terminal.Content, terminalHistoryFrameItemLimit)
	// Status also immediately sends the complete current terminal content to the caller.
	if call != nil {
		if err := callSessionUpdate(req.SessionID, call, SessionUpdate{SessionID: req.SessionID, Update: SessionUpdateUpdate{SessionUpdate: "alk.cxykevin.top/terminal_update", Terminals: []SessionTerminalInfo{terminal}, TerminalID: terminal.TerminalID, Status: terminal.Status, Content: terminal.Content, TerminalUpdateType: "full"}}); err != nil {
			return SessionTerminalStatusResponse{}, err
		}
		// workflow 终端：附带 workflow 快照，客户端无需再单独请求即可渲染 workflow 视图。
		if terminal.Workflow {
			pushWorkflowSnapshot(call, req.SessionID, workspace, id, terminal.TerminalID, job)
		}
	}
	return SessionTerminalStatusResponse{Terminal: terminal}, nil
}

// runToolName 是 run 工具在工具调用记录中的名称（见 maps.go 的 ToolNameToTypeMap）。
const runToolName = "run"

// terminalIDFromRunResult 从持久化的 run 工具结果 JSON（run_id / path，形如
// @temp/run/<n>）推导终端 ID，用于历史回放时为工具调用补上 terminal id。
func terminalIDFromRunResult(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	var res map[string]any
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		return ""
	}
	for _, key := range []string{"run_id", "path"} {
		value, ok := res[key].(string)
		if !ok {
			continue
		}
		// 校验前缀：只接受统一的 @temp/run/<n>（兼容内部路径 run/<n>）
		if terminalID, ok := runTool.NormalizeID(value); ok {
			return terminalID
		}
	}
	return ""
}

// replayRunTerminalIDs 解析持久化的工具结果（MessagesRoleTool.Delta，格式
// [{"name","id","return"}]），返回 run 工具调用 ID → 终端 ID 的映射。
// 直播时 terminal id 由 ToolCallingTerminalID（内存）随工具调用广播；回放时没有该内存
// 状态，因此从结果里的 @temp/run/<n> 反推，保证回放的每个 run 调用同样携带 terminal id。
func replayRunTerminalIDs(delta string) map[string]string {
	out := map[string]string{}
	if strings.TrimSpace(delta) == "" {
		return out
	}
	var items []struct {
		Name   string `json:"name"`
		ID     string `json:"id"`
		Return string `json:"return"`
	}
	if err := json.Unmarshal([]byte(delta), &items); err != nil {
		logger.Warn("error when replay session unmarshal tool results: %v", err)
		return out
	}
	for _, item := range items {
		if item.Name != runToolName || item.ID == "" {
			continue
		}
		if terminalID := terminalIDFromRunResult(item.Return); terminalID != "" {
			out[item.ID] = terminalID
		}
	}
	return out
}

// SessionTerminalHistoryRequest 查询已结束终端内容的请求。
// TerminalID 省略（或为空）时返回该会话全部已结束终端。
type SessionTerminalHistoryRequest struct {
	SessionID  string `json:"sessionId"`
	TerminalID string `json:"terminalId,omitempty"`
}

// SessionTerminalHistoryResponse 已结束终端列表（含最终完整内容）。
type SessionTerminalHistoryResponse struct {
	Terminals []SessionTerminalInfo `json:"terminals"`
}

// terminalHistory 分帧预算：客户端（alcoh）WebSocket 单帧读上限为 4 MiB，
// terminal/history 一次返回全部已结束终端时很容易超过该值（客户端会以
// close 1009 "message too big" 断开，随后会话被延迟释放）。因此推送按 JSON
// 字节预算拆成多条 terminal_update，每条最多 1 MiB。
const terminalHistoryFrameBudget = 1 << 20

// terminalHistoryFrameItemLimit 单个终端在推送帧中的内容上限：单个超大终端
// 独占一帧时也不能超过客户端读上限，截断时保留尾部（终端输出最关心尾部）。
const terminalHistoryFrameItemLimit = 3 << 20

// terminalListMaxCount 单次返回/推送的终端条目上限：超过时只保留最新的一部分
// （调用方已按时间升序排序，因此取末尾）。
const terminalListMaxCount = 1000

// terminalListContentLimit 单次返回/推送的终端内容总量上限（20 MiB）：
// 超出后其余终端只保留元数据。
const terminalListContentLimit = 20 << 20

// terminalFrameContentLimit 活动终端全量/增量推送与 terminal/list 响应的内容总预算。
// 这些帧不能像历史回放那样拆帧（客户端把 full 快照当作活动列表整体替换），
// 因此必须在单帧内裁到客户端 WebSocket 读上限（4 MiB）以下。
const terminalFrameContentLimit = 2 << 20

// terminalTruncatedPrefix 终端内容截断时添加的前缀（保留尾部）。
const terminalTruncatedPrefix = "...(truncated)\n"

// terminalHistoryResponseItemLimit / terminalHistoryResponseBudget 控制 RPC
// 响应里的内容总量：完整内容已随分帧推送送达，响应只做兜底，超过总预算时
// 后面的终端只保留元数据（客户端仍可用 terminalId 单独查询）。
const (
	terminalHistoryResponseItemLimit = 64 << 10
	terminalHistoryResponseBudget    = 2 << 20
)

// terminalInfoJSONLen 估算一条终端信息在 JSON 帧里的字节数。
func terminalInfoJSONLen(item SessionTerminalInfo) int {
	if raw, err := json.Marshal(item); err == nil {
		return len(raw)
	}
	return len(item.Content) + 512
}

// truncateTerminalContent 保留内容末尾 limit 字节，截断时加前缀标记，
// 并按 UTF-8 边界对齐避免劈开多字节字符。
func truncateTerminalContent(content string, limit int) string {
	if limit <= 0 || len(content) <= limit {
		return content
	}
	start := len(content) - limit
	for start < len(content) && !utf8.RuneStart(content[start]) {
		start++
	}
	return terminalTruncatedPrefix + content[start:]
}

// splitTerminalHistoryFrames 按 JSON 字节预算把已结束终端分成多条推送帧。
// 每帧的 terminals 仍然全部是已结束（finished/killed）条目，客户端逐帧并入
// 历史段，不会清空活动终端列表；单个终端超过预算时独占一帧。
func splitTerminalHistoryFrames(items []SessionTerminalInfo, budget int) [][]SessionTerminalInfo {
	frames := make([][]SessionTerminalInfo, 0, 1)
	current := make([]SessionTerminalInfo, 0, 4)
	currentSize := 0
	for _, item := range items {
		item.Content = truncateTerminalContent(item.Content, terminalHistoryFrameItemLimit)
		size := terminalInfoJSONLen(item)
		if len(current) > 0 && currentSize+size > budget {
			frames = append(frames, current)
			current = make([]SessionTerminalInfo, 0, 4)
			currentSize = 0
		}
		current = append(current, item)
		currentSize += size
	}
	if len(current) > 0 {
		frames = append(frames, current)
	}
	return frames
}

// budgetTerminalHistoryResponse 控制 RPC 响应里的内容总量：总量不超预算时
// 原样返回；超出时逐条把 content 限制到 itemLimit 并按 totalBudget 依次分配，
// 后面的终端只留元数据。
func budgetTerminalHistoryResponse(items []SessionTerminalInfo, itemLimit, totalBudget int) []SessionTerminalInfo {
	total := 0
	for _, item := range items {
		total += terminalInfoJSONLen(item)
	}
	if total <= totalBudget {
		return items
	}
	out := make([]SessionTerminalInfo, len(items))
	used := 0
	for i, item := range items {
		item.Content = truncateTerminalContent(item.Content, itemLimit)
		if item.Content != "" {
			if used+len(item.Content) > totalBudget {
				item.Content = ""
			} else {
				used += len(item.Content)
			}
		}
		out[i] = item
	}
	return out
}

// capTerminalInfos 限制一次返回/推送的终端条目数与内容总量：超过 maxCount 时
// 只保留最新的 maxCount 个（调用方已按时间升序排序，因此取末尾）；单条内容先按
// terminalHistoryFrameItemLimit 截断，再按 maxTotalContent 依次分配剩余预算，
// 装不下的条目只保留元数据。
func capTerminalInfos(items []SessionTerminalInfo, maxCount, maxTotalContent int) []SessionTerminalInfo {
	if maxCount > 0 && len(items) > maxCount {
		items = items[len(items)-maxCount:]
	}
	return capTerminalContentBudget(items, maxTotalContent)
}

// capTerminalContentBudget 把一组终端的内容总量裁到 budget 字节以内，元数据全部
// 保留。用于不能拆帧的活动终端快照与 terminal/list 响应。
func capTerminalContentBudget(items []SessionTerminalInfo, budget int) []SessionTerminalInfo {
	out := make([]SessionTerminalInfo, len(items))
	used := 0
	for i, item := range items {
		item.Content = truncateTerminalContent(item.Content, terminalHistoryFrameItemLimit)
		if item.Content != "" {
			remaining := budget - used
			switch {
			case remaining <= 0:
				item.Content = ""
			case len(item.Content) <= remaining:
				// 剩余预算装得下，完整保留（不能因为剩余空间小于截断前缀就丢掉）。
			case remaining <= len(terminalTruncatedPrefix):
				item.Content = ""
			default:
				item.Content = truncateTerminalContent(item.Content, remaining-len(terminalTruncatedPrefix))
			}
			used += len(item.Content)
		}
		out[i] = item
	}
	return out
}

// terminalStoredContent 读取终端内容的持久化副本（run 工具写入的 @temp/<runPath> temp obj），
// 并按持久化 Workflows 记录判断该终端是否为 workflow（内存 job 已不在时也能识别）。
// 终端结束后内存中的任务仍在（未截断内容优先），服务端重启后则由该副本提供内容。
// 返回值：内容、是否为 workflow、是否找到。
func terminalStoredContent(cwd string, chatID uint32, terminalID string) (string, bool, bool) {
	// TempPath 同时校验 @temp/run/<n> 前缀，只允许查该前缀下的持久化副本。
	runPath, ok := runTool.TempPath(terminalID)
	if !ok {
		return "", false, false
	}
	db, err := loadDB(cwd)
	if err != nil {
		return "", false, false
	}
	defer closeDB(cwd)
	var file structs.ReferFiles
	if err := db.Where("chat_id = ? AND path = ?", chatID, runPath).First(&file).Error; err != nil {
		return "", false, false
	}
	var workflowCount int64
	if err := db.Model(&structs.Workflows{}).Where("chat_id = ? AND run_id IN ?", chatID, workflowStoredRunIDs(chatID, terminalID)).Count(&workflowCount).Error; err != nil {
		logger.Warn("check workflow record failed: %v", err)
	}
	return file.Content, workflowCount > 0, true
}

// listStoredTerminals 列出会话已持久化内容的终端（按写入顺序），用于服务端重启后恢复历史。
func listStoredTerminals(cwd, sessionID string, chatID uint32) []SessionTerminalInfo {
	db, err := loadDB(cwd)
	if err != nil {
		return nil
	}
	defer closeDB(cwd)
	var files []structs.ReferFiles
	// rowid 即写入顺序：run 序号的字典序（run/10 < run/2）与时间序不一致，不能按 path 排序。
	if err := db.Where("chat_id = ? AND path LIKE ?", chatID, "run/%").Order("rowid ASC").Find(&files).Error; err != nil {
		logger.Warn("list stored terminals failed: %v", err)
		return nil
	}
	// 持久化记录里能查到 workflow 行的终端就是 workflow（内存 job 已不在时也能识别）。
	workflowRuns := map[string]struct{}{}
	var workflows []structs.Workflows
	if err := db.Where("chat_id = ?", chatID).Find(&workflows).Error; err == nil {
		for i := range workflows {
			// 库内 RunID 可能带会话前缀（见 workflowRunKey），展示/匹配用原始 runID。
			displayRunID := workflowDisplayRunID(workflows[i].ChatID, workflows[i].RunID)
			if terminalID, ok := runTool.NormalizeID(displayRunID); ok {
				workflowRuns[terminalID] = struct{}{}
			}
		}
	}
	out := make([]SessionTerminalInfo, 0, len(files))
	for i := range files {
		terminalID, ok := runTool.NormalizeID(files[i].Path)
		if !ok {
			continue
		}
		_, isWorkflow := workflowRuns[terminalID]
		out = append(out, SessionTerminalInfo{TerminalID: terminalID, SessionID: sessionID, Status: "finished", Content: files[i].Content, Restored: true, Workflow: isWorkflow})
	}
	return out
}

// SessionTerminalHistory 返回已结束（finished / killed）终端会话的完整内容。
// 终端结束后会从活动终端列表移除，增量推送只带最后一次内容；客户端在错过推送、
// 重连或想回看已结束终端时，用本方法按 sessionId（可再按 terminalId）取回内容。
// 内容优先取内存中未截断的内容快照（与终端全量推送同一份数据）；服务端重启后内存
// 中已无该终端，则回退到终端结束时持久化的 temp obj 副本（@temp/run/<n>）。
// 成功时除 RPC 响应外，还会通过该请求的 callback 推送 updateType=full 的
// alk.cxykevin.top/terminal_update：按字节预算拆成多帧（每帧最多 1 MiB，
// 每帧只带一部分已结束终端），响应中的 content 也按总预算裁剪，避免一次
// 返回全部内容导致单帧超过客户端 WebSocket 读上限而断连。
func SessionTerminalHistory(req SessionTerminalHistoryRequest, call func(string, any, *string) error, _ uint64) (SessionTerminalHistoryResponse, error) {
	if req.SessionID == "" {
		return SessionTerminalHistoryResponse{}, fmt.Errorf("sessionId is empty")
	}
	cwd, chatID, err := sessionID2Cwd(req.SessionID)
	if err != nil {
		return SessionTerminalHistoryResponse{}, fmt.Errorf("invalid sessionId: %v", err)
	}
	terminals := make([]SessionTerminalInfo, 0, 1)
	if req.TerminalID != "" {
		terminalID, err := validateTerminalID(req.TerminalID)
		if err != nil {
			return SessionTerminalHistoryResponse{}, err
		}
		workspace, werr := sessionWorkspaceOf(req.SessionID)
		if werr != nil {
			return SessionTerminalHistoryResponse{}, werr
		}
		if job := runTool.Default.Status(workspace, terminalID); job != nil {
			if job.SessionID != chatID {
				return SessionTerminalHistoryResponse{}, fmt.Errorf("terminal %s does not belong to session %s", terminalID, req.SessionID)
			}
			if job.Status() == runTool.JobRunning {
				return SessionTerminalHistoryResponse{}, fmt.Errorf("terminal %s is still running", terminalID)
			}
			terminals = append(terminals, terminalInfo(job, req.SessionID))
		} else {
			content, isWorkflow, ok := terminalStoredContent(cwd, chatID, terminalID)
			if !ok {
				return SessionTerminalHistoryResponse{}, fmt.Errorf("terminal %s not found", terminalID)
			}
			terminals = append(terminals, SessionTerminalInfo{TerminalID: terminalID, SessionID: req.SessionID, Status: "finished", Content: content, Restored: true, Workflow: isWorkflow})
		}
	} else {
		// 内存中的终端优先（元数据齐全），再补齐只剩持久化副本的终端。
		seen := make(map[string]struct{})
		for _, job := range runTool.Default.ListEnded(cwd, chatID) {
			terminals = append(terminals, terminalInfo(job, req.SessionID))
			seen[job.ID] = struct{}{}
		}
		for _, job := range runTool.Default.ListActive(cwd, chatID) {
			// 运行中的终端不属于已结束历史，其持久化副本也要排除。
			seen[job.ID] = struct{}{}
		}
		for _, item := range listStoredTerminals(cwd, req.SessionID, chatID) {
			if _, dup := seen[item.TerminalID]; dup {
				continue
			}
			terminals = append(terminals, item)
		}
	}
	sortTerminalInfos(terminals)
	// 单次最多返回 1000 个终端、内容总量最多 20 MiB；超出时保留最新的一部分并只留元数据。
	terminals = capTerminalInfos(terminals, terminalListMaxCount, terminalListContentLimit)
	// 复用终端全量推送：把取回的已结束终端分批推给该请求的连接。
	// 单帧过大时客户端会按 WebSocket 读上限断开（close 1009），因此按 JSON
	// 字节预算拆成多条 terminal_update；每帧的 terminals 仍全部是已结束条目，
	// 客户端逐帧并入历史段，不会清空活动终端列表。
	responseTerminals := terminals
	if call != nil && len(terminals) > 0 {
		for _, frame := range splitTerminalHistoryFrames(terminals, terminalHistoryFrameBudget) {
			if len(frame) == 0 {
				continue
			}
			update := SessionUpdateUpdate{SessionUpdate: "alk.cxykevin.top/terminal_update", Terminals: frame, TerminalUpdateType: "full"}
			if len(frame) == 1 {
				// 单终端查询与 status 的推送同构：顶层带 terminalId / status / content。
				// 已结束终端在 terminal_update 生命周期中对应 stop。
				update.TerminalID = frame[0].TerminalID
				update.Status = "stop"
				update.Content = frame[0].Content
			}
			if err := callSessionUpdate(req.SessionID, call, SessionUpdate{SessionID: req.SessionID, Update: update}); err != nil {
				return SessionTerminalHistoryResponse{}, err
			}
		}
		// 响应里的内容按预算裁剪：完整内容已随分帧推送送达，客户端也可按 terminalId 单独查询。
		responseTerminals = budgetTerminalHistoryResponse(terminals, terminalHistoryResponseItemLimit, terminalHistoryResponseBudget)
		// workflow 终端：逐条附带 workflow 快照通知（内存 job 优先，其次按持久化记录判断），
		// 使客户端在回看已结束终端时也能拿到 workflow 的 graph / 状态。
		for i := range terminals {
			if !terminals[i].Workflow {
				continue
			}
			var job *runTool.Job
			if workspace, werr := sessionWorkspaceOf(req.SessionID); werr == nil {
				job = runTool.Default.Status(workspace, terminals[i].TerminalID)
			}
			pushWorkflowSnapshot(call, req.SessionID, cwd, chatID, terminals[i].TerminalID, job)
		}
	}
	return SessionTerminalHistoryResponse{Terminals: responseTerminals}, nil
}

func SessionTerminalStop(req SessionTerminalStopRequest, _ func(string, any, *string) error, _ uint64) (SessionTerminalStopResponse, error) {
	id, err := validateTerminalSession(req.SessionID)
	if err != nil {
		return SessionTerminalStopResponse{}, err
	}
	terminalID, err := validateTerminalID(req.TerminalID)
	if err != nil {
		return SessionTerminalStopResponse{}, err
	}
	workspace, err := sessionWorkspaceOf(req.SessionID)
	if err != nil {
		return SessionTerminalStopResponse{}, err
	}
	if err := runTool.Default.Stop(id, workspace, terminalID); err != nil {
		return SessionTerminalStopResponse{}, err
	}
	return SessionTerminalStopResponse{TerminalID: terminalID, Status: "kill_requested"}, nil
}

// SessionGetEffortRequest 获取推理强度设置的请求
type SessionGetEffortRequest struct {
	SessionID string `json:"sessionId"`
}

// SessionGetEffortResponse 获取推理强度设置的响应
type SessionGetEffortResponse struct {
	Effort string `json:"effort"`
}

// SessionGetEffort 获取会话当前的 reasoning effort 设置
func SessionGetEffort(req SessionGetEffortRequest, call func(string, any, *string) error, connID uint64) (SessionGetEffortResponse, error) {
	if req.SessionID == "" {
		return SessionGetEffortResponse{}, fmt.Errorf("sessionId is empty")
	}
	_, _, err := sessionID2Cwd(req.SessionID)
	if err != nil {
		return SessionGetEffortResponse{}, fmt.Errorf("invalid sessionId: %v", err)
	}

	sessLock.Lock()
	obj, ok := sessions[req.SessionID]
	sessLock.Unlock()
	if !ok {
		return SessionGetEffortResponse{}, fmt.Errorf("session not found")
	}
	effort := obj.session.ReasoningEffort
	if effort == "" {
		effort = "unset"
	}
	return SessionGetEffortResponse{Effort: effort}, nil
}

// hasRunningWorkflowJob 判断会话是否有仍在运行的 workflow 任务。
//
// 查看 workflow 信息（workflow/status、terminal list/status/history、read @temp/run/<n>）
// 返回的快照/日志可能较大；客户端一旦因单帧读上限断开连接，延迟释放定时器就会触发。
// 释放会 stopWorkflowQueue + closeDB，把仍在运行的 workflow 的事件队列停掉，后续事件
// 不再落库/广播，表现为「查看 workflow 信息时整个 workflow 意外停止」。因此只要有
// 运行中的 workflow，释放必须重新调度，等重连或工作流结束后再按常规回收。
func hasRunningWorkflowJob(obj *sessionObj) bool {
	if obj == nil || obj.session == nil {
		return false
	}
	for _, job := range runTool.Default.ListActive(obj.session.Root, obj.id) {
		if job != nil && job.BackgroundKind == "workflow" && job.Status() == runTool.JobRunning {
			return true
		}
	}
	return false
}

// scheduleSessionRelease 启动会话的延迟释放定时器
// 连接断开后根据配置的超时时间启动定时器，超时后若仍无连接则释放会话资源
// 当 background 开启时，仅在 loop 空闲或等待审批时才释放，活跃处理中会重新调度
func scheduleSessionRelease(sessionID string) {
	sessLock.Lock()
	obj, ok := sessions[sessionID]
	if !ok {
		sessLock.Unlock()
		return
	}

	// 停止已有的定时器
	if obj.releaseTimer != nil {
		obj.releaseTimer.Stop()
	}

	timeout := config.GlobalConfig.Server.SessionTimeout
	if timeout <= 0 {
		timeout = 60 // 默认 60 秒
	}

	var releaseFunc func()
	releaseFunc = func() {
		// 先检查连接状态（不持 sessLock，避免死锁）
		sessionConnLock.Lock()
		conns := sessionConnMap[sessionID]
		sessionConnLock.Unlock()
		if len(conns) > 0 {
			return // 已有新连接重连，不释放
		}

		// 获取 sessLock 后二次确认并清理
		sessLock.Lock()
		obj2, ok2 := sessions[sessionID]
		if !ok2 || obj2.releaseTimer == nil {
			sessLock.Unlock()
			return // 已被其他路径处理（如 SessionDelete）
		}
		obj2.releaseTimer = nil

		// 运行中的 workflow 不能因连接断开（查看大快照响应后客户端可能被单帧读上限断开）
		// 而被释放：释放会停止 workflow 事件队列，事件不再落库/广播，工作流表现为意外停止。
		// 有运行中的 workflow 时重新调度，等重连或工作流结束后再按常规回收。
		if hasRunningWorkflowJob(obj2) {
			logger.Debug("session %s hold release (workflow running), reschedule", sessionID)
			obj2.releaseTimer = time.AfterFunc(time.Duration(timeout)*time.Second, releaseFunc)
			sessLock.Unlock()
			return
		}

		// 后台模式或 cron 触发的回合仍在进行时，重新调度，不释放：
		//   - background：活跃处理中保持运行（/background on 的既有语义）；
		//   - cronHold：无人连接的 cron 回合可能在等人工审批，必须活到回合结束
		//     （标记由 loop 回调在回合结束时清除，见 loadSession 的 idle 分支）。
		if (obj2.background.Load() || obj2.cronHold) && obj2.session != nil {
			stateNow := obj2.session.GetState()
			hold := stateNow == state.StateRequesting ||
				stateNow == state.StateReciving ||
				stateNow == state.StateToolCalling ||
				(obj2.cronHold && stateNow == state.StateWaitApprove)
			if hold {
				logger.Debug("session %s hold release (background=%t cron=%t state=%d), reschedule",
					sessionID, obj2.background.Load(), obj2.cronHold, stateNow)
				obj2.releaseTimer = time.AfterFunc(
					time.Duration(timeout)*time.Second, releaseFunc)
				sessLock.Unlock()
				return
			}
			// 其他状态（Idle、Waiting、GeneratingPrompt；非 cron 的 WaitApprove）→ 执行释放
		}
		// 先在锁内摘除注册表，随后在锁外 cancel/join/关库：等待 loop 退出可能
		// 耗时，不能持 sessLock 阻塞其他会话。
		delete(sessions, sessionID)
		delete(agentCallList, sessionID)
		sessLock.Unlock()

		logger.Info("release session %s after %ds timeout", sessionID, timeout)
		releaseSessionResources(obj2, sessionID)
	}

	obj.releaseTimer = time.AfterFunc(time.Duration(timeout)*time.Second, releaseFunc)
	sessLock.Unlock()
}

// SessionNew 创建新会话
func SessionNew(req SessionNewRequest, call func(string, any, *string) error, connID uint64) (SessionNewResponse, error) {
	if req.Cwd == "" {
		return SessionNewResponse{}, fmt.Errorf("cwd is empty")
	}
	req.Cwd = filepath.Clean(req.Cwd)
	info, err := os.Stat(req.Cwd)
	if err != nil || !info.IsDir() {
		return SessionNewResponse{}, fmt.Errorf("cwd not found or not a directory")
	}

	var id uint32
	hidden := sessionNewHidden(req.Hidden, req.Args)
	// 先校验 role 再建会话：非法 tag 直接报错，不留下一个刚创建的空会话。
	role := sessionNewRole(req.Role, req.Args)
	if role != "" {
		if _, err := agents.ResolveRole(role); err != nil {
			return SessionNewResponse{}, err
		}
	}
	sess, err := loadSession(req.Cwd, &id, false, hidden)
	if err != nil {
		return SessionNewResponse{}, fmt.Errorf("new session failed: %v", err)
	}
	if role != "" {
		if err := applySessionRole(sess, role); err != nil {
			return SessionNewResponse{}, fmt.Errorf("apply role: %v", err)
		}
	}

	sessionID := cwd2SessionID(req.Cwd, id)
	bindedSessionOnConnMu.Lock()
	bindedSessionOnConn[connID] = append(bindedSessionOnConn[connID], sessionID)
	bindedSessionOnConnMu.Unlock()
	// 注册连接的call函数用于后续广播
	registerConnCall(connID, sessionID, call)
	// 声明了 msgqueue 能力的连接补推当前队列快照。
	pushMsgQueueSnapshotToConn(connID, sessionID, call)
	// 建连后补推一次 goal 快照（空 goal 也推，客户端据此确认未设置）。
	pushGoalToConn(sessionID, call, sess)
	// 建连后主动补推后台运行模式（进程内状态，不随 resume 重放）。
	pushBackgroundToConn(sessionID, call, sess)
	// 新会话通常空闲，但仍补发一次状态，保证客户端状态与 worker 随后可能派发
	// 的队列项一致（与 SessionResume 相同，见 syncSessionStateToConn）。
	syncSessionStateToConn(sessionID, call, sess)
	if obj, ok := lookupSession(sessionID); ok && obj.msgQueue != nil {
		obj.msgQueue.wakeup()
	}

	// 获取当前模型ID（新会话使用默认模型）。
	// 若 LastModelID / 默认模型被 Hide 或不存在，回退到第一个可见模型，避免选中隐藏模型。
	currentModelID := resolveNewSessionModel(req.Cwd, sess.LastModelID)
	getDefaultModel(req.Cwd)

	// 手动切换一遍模型，确保新会话的模型被正确初始化
	err = funcs.SelectModel(sess, int32(currentModelID))

	availableCommands := availableCommandList()

	err = broadcastSessionUpdate(sessionID, u.H{
		"sessionId": sessionID,
		"update": u.H{
			"sessionUpdate":     "available_commands_update",
			"availableCommands": availableCommands,
		}}, 0)
	if err != nil {
		logger.Warn("failed to broadcast session update: %v", err)
	}

	return SessionNewResponse{
		SessionID: sessionID,
		// role 覆盖模型时展示实际生效的模型，避免下拉与真实请求不一致。
		ConfigOptions: buildConfigOptions(sess.Root, sess.EffectiveModelID(), sess.Role, sess.ReasoningEffort),
	}, nil
}

// SessionUpdateUpdate 更新会话的参数（ACP v2：messageId 必填、标准事件字段置于顶层）
type SessionUpdateUpdate struct {
	SessionUpdate      string                `json:"sessionUpdate"`
	MessageID          string                `json:"messageId,omitempty"`               // 消息 chunk 与整消息 upsert
	Content            any                   `json:"content,omitempty"`                 // 消息 chunk 的 ContentBlock、tool_call_update 的 content 数组
	ToolCallID         string                `json:"toolCallId,omitempty"`              // tool_call_update
	Title              string                `json:"title,omitempty"`                   // tool_call_update 标题；session_info_update 会话标题
	UpdatedAt          string                `json:"updatedAt,omitempty"`               // session_info_update 最后活动时间（RFC 3339）
	Meta               any                   `json:"_meta,omitempty"`                   // session_info_update 扩展元数据
	Terminals          []SessionTerminalInfo `json:"terminals,omitempty"`               // terminal_update 全量终端列表
	TerminalID         string                `json:"terminalId,omitempty"`              // terminal_update 增量终端 ID
	TerminalUpdateType string                `json:"updateType,omitempty"`              // terminal_update: full | incremental
	RunID              string                `json:"alk.cxykevin.top/run_id,omitempty"` // run background 成功后随工具回调推送
	// ToolTerminalID 顶层 alk.cxykevin.top/terminal_id：run 工具调用的终端 ID（run_1），
	// 终端结束后客户端可据此取回该终端的持久化内容。
	ToolTerminalID string `json:"alk.cxykevin.top/terminal_id,omitempty"`
	Command        string `json:"command,omitempty"`
	Success        bool   `json:"success,omitempty"`
	Killed         bool   `json:"killed,omitempty"`
	Kind           string `json:"kind,omitempty"`   // tool_call_update
	Status         string `json:"status,omitempty"` // tool_call_update
	// 说明：标准 ACP 的 rawInput/rawOutput 字段 alkaid0 **不发送**——工具入参经
	// content 里的文本块与 alk.cxykevin.top/calling_info.args 完整给出（见
	// docs/acp/extension.md §4.1），避免同一份参数在客户端重复渲染。
	State             string         `json:"state,omitempty"`             // state_update
	StopReason        string         `json:"stopReason,omitempty"`        // state_update idle
	ConfigOptions     []ConfigOption `json:"configOptions,omitempty"`     // config_option_update
	AvailableCommands any            `json:"availableCommands,omitempty"` // available_commands_update
	Used              uint64         `json:"used,omitempty"`              // usage_update
	Size              uint64         `json:"size,omitempty"`              // usage_update
	Plan              *PlanItems     `json:"plan,omitempty"`              // plan_update（嵌套在 plan 下）
	ExpandErrorMsg    string         `json:"alk.cxykevin.top/error_msg,omitempty"`
	AgentStatus       *string        `json:"alk.cxykevin.top/agent_status,omitempty"`
}

// PlanItems plan_update 内容（ACP v2：{plan: {type:"items", planId, entries}}）
type PlanItems struct {
	Type    string              `json:"type"` // "items"
	PlanID  string              `json:"planId"`
	Entries []structs.PlanEntry `json:"entries"`
}

// PermissionOption request_permission 选项（ACP v2）
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"` // allow_once | reject_once
}

// ToolCallInfo request_permission subject 中的工具调用信息（ACP v2 ToolCallUpdate 子集）
type ToolCallInfo struct {
	ToolCallID string `json:"toolCallId"`
	Title      string `json:"title,omitempty"`
	Kind       string `json:"kind,omitempty"`
	Status     string `json:"status,omitempty"`
	Content    any    `json:"content,omitempty"`
}

// PermissionSubject request_permission 的 subject（ACP v2：type + toolCall 嵌套）
type PermissionSubject struct {
	Type     string        `json:"type"` // "tool_call"
	ToolCall *ToolCallInfo `json:"toolCall,omitempty"`
}

// RequestPermissionParams session/request_permission 服务端→客户端请求参数（ACP v2）
type RequestPermissionParams struct {
	SessionID   string             `json:"sessionId"`
	Title       string             `json:"title"`
	Description string             `json:"description,omitempty"`
	Subject     *PermissionSubject `json:"subject,omitempty"`
	Options     []PermissionOption `json:"options"`
}

// RequestPermissionResult 客户端对 request_permission 的响应（ACP v2）
type RequestPermissionResult struct {
	Outcome  string `json:"outcome"` // selected | cancelled
	OptionID string `json:"optionId,omitempty"`
}

// SessionUpdate 更新会话的请求
type SessionUpdate struct {
	SessionID string `json:"sessionId"`
	Update    any    `json:"update"`
}

// SessionRequestPermission 批准工具调用
type SessionRequestPermission struct {
	SessionID string `json:"sessionId"`
	Update    any    `json:"update"`
}

// sessionReplayPageSize 历史回放单页最大消息条数（session/resume 分页）。
const sessionReplayPageSize = 200

// sessionReplayCursor 历史回放分页游标（对客户端不透明）。
// 以本页**最早**一条已回放消息的数据库 ID 定位：回放序列按 id 升序（GetHistory 的
// Order("id ASC")），下一页取严格早于该消息的那一段（见 findReplayPageEnd），
// 因此游标只依赖这个位置锚点，与分页大小、会话后续新增的消息都无关。
type sessionReplayCursor struct {
	ID uint64 `json:"m"`
}

// encodeReplayCursor 将游标编码为不透明字符串（指向本页最早一条消息）。
func encodeReplayCursor(msg *structs.Messages) (string, error) {
	if msg == nil || msg.ID == 0 {
		return "", fmt.Errorf("invalid cursor target")
	}
	b, err := json.Marshal(sessionReplayCursor{ID: msg.ID})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// decodeReplayCursor 解码不透明游标。格式非法（不是本服务端生成）时报错，
// 与 session/list 的 cursor 一致：无效 cursor 应返回错误而非静默从头回放。
func decodeReplayCursor(s string) (sessionReplayCursor, error) {
	var cur sessionReplayCursor
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return cur, err
	}
	if err := json.Unmarshal(b, &cur); err != nil {
		return cur, err
	}
	if cur.ID == 0 {
		return cur, fmt.Errorf("invalid cursor")
	}
	return cur, nil
}

// findReplayPageEnd 在按 id 升序排列的回放序列中，返回第一条 id 不小于游标的消息下标，
// 即"严格早于游标消息"那一段的结束位置：下一页从该下标往前再取 sessionReplayPageSize 条。
// 只按 id 比较即可定位：游标指向的消息被删除、或 rewind 后不再属于活跃分支时，
// 取到的仍是同一段更早的消息（不重复、不遗漏、不报错），找不到则返回末尾。
func findReplayPageEnd(msgs []structs.Messages, cur sessionReplayCursor) int {
	for i := range msgs {
		if msgs[i].ID >= cur.ID {
			return i
		}
	}
	return len(msgs)
}

// SessionResume 恢复会话（ACP v2：replayFrom={type:"start"} 回放历史；省略则不回放）
func SessionResume(req SessionResumeRequest, call func(string, any, *string) error, connID uint64) (SessionResumeResponse, error) {
	cwd, sid, err := sessionID2Cwd(req.SessionID)
	if err != nil {
		// 冷还原：服务器重启后内存注册表为空（sessionID2Cwd 报 session not found），
		// 回退到从 sessionId 字符串解析 cwd+id，由 loadSession 打开对应数据库并
		// QueryChat 验证会话真实存在，验证通过后注册进内存。解析失败则返回原始错误。
		var perr error
		cwd, sid, perr = parseSessionID(req.SessionID)
		if perr != nil {
			return SessionResumeResponse{}, err
		}
	}
	if cwd != filepath.Clean(req.Cwd) {
		return SessionResumeResponse{}, fmt.Errorf("cwd not match")
	}
	sess, err := loadSession(cwd, &sid, true)
	if err != nil {
		return SessionResumeResponse{}, err
	}
	bindedSessionOnConnMu.Lock()
	bindedSessionOnConn[connID] = append(bindedSessionOnConn[connID], req.SessionID)
	bindedSessionOnConnMu.Unlock()
	// 注册连接的call函数用于后续广播
	registerConnCall(connID, req.SessionID, call)
	// 声明了 msgqueue 能力的连接补推当前队列快照。
	pushMsgQueueSnapshotToConn(connID, req.SessionID, call)
	// 建连后补推一次 goal 快照（空 goal 也推，客户端据此确认未设置）。
	pushGoalToConn(req.SessionID, call, sess)
	// 建连后主动补推后台运行模式（进程内状态，不随 resume 重放）。
	pushBackgroundToConn(req.SessionID, call, sess)
	// 建连后补发会话当前状态。state_update 是纯事件、不会随 resume 重放：
	// 一轮在旧连接上开始时广播的 running 新连接永远收不到——若服务端仍在跑
	// （断连后回合继续、/background、cron 回合等），客户端会一直显示空闲，
	// 停止键（Esc → session/cancel）也就发不出去。补发一次让两端对齐。
	syncSessionStateToConn(req.SessionID, call, sess)
	// 冷加载会遗留上次未派发的排队消息（见 loadSession 的说明）：在连接注册
	// 之后再唤醒 worker，保证派发时的 user_message/running 广播能送达本连接。
	// 先补状态再唤醒：即使此刻仍是空闲，随后的 running 广播会覆盖它。
	if obj, ok := lookupSession(req.SessionID); ok && obj.msgQueue != nil {
		obj.msgQueue.wakeup()
	}
	// 冷加载时若发现「回合中途退出（崩溃/被 kill）且 goal 未完成」，连接回来后把
	// 工作交回主 agent 继续（见 maybeContinueInterruptedGoal）。
	if obj, ok := lookupSession(req.SessionID); ok {
		obj.maybeContinueInterruptedGoal()
	}

	// 先补发正在进行的流式消息。此快照与后续 chunk 共用 streamMu，避免加入连接错过内容。
	activeMessageIDs := make(map[uint64]struct{})
	if obj, ok := lookupSession(req.SessionID); ok {
		obj.streamMu.Lock()
		for id, active := range obj.activeAgentMessages {
			activeMessageIDs[id] = struct{}{}
			if active.Thinking != "" {
				if err := callSessionUpdate(req.SessionID, call, SessionUpdate{SessionID: req.SessionID, Update: SessionUpdateUpdate{
					SessionUpdate: "agent_thought", MessageID: msgID(id),
					Content:     []u.H{{"type": "text", "text": active.Thinking}},
					AgentStatus: new(u.ValDefault(active.AgentID, "")),
				}}); err != nil {
					obj.streamMu.Unlock()
					return SessionResumeResponse{}, err
				}
			}
			if err := callSessionUpdate(req.SessionID, call, SessionUpdate{SessionID: req.SessionID, Update: SessionUpdateUpdate{
				SessionUpdate: "agent_message", MessageID: msgID(id),
				Content:     []u.H{{"type": "text", "text": active.Content}},
				AgentStatus: new(u.ValDefault(active.AgentID, "")),
			}}); err != nil {
				obj.streamMu.Unlock()
				return SessionResumeResponse{}, err
			}
		}
		obj.streamMu.Unlock()
	}
	// 加载会话后向客户端推送当前终端的完整快照。
	if err := broadcastActiveTerminals(req.SessionID, sess); err != nil {
		logger.Warn("session resume: failed to broadcast terminal update: %v", err)
	}
	// 冷/热加载时把当前任务计划推给新连接（客户端整体替换）。
	if sess.Task != "" {
		entries, perr := task.BuildPlanEntries(sess.Task)
		if perr != nil {
			logger.Warn("session resume: parse task failed: %v", perr)
		} else if len(entries) > 0 {
			err = broadcastSessionUpdate(req.SessionID, SessionUpdate{
				SessionID: req.SessionID,
				Update: SessionUpdateUpdate{
					SessionUpdate: "plan_update",
					Plan: &PlanItems{
						Type:    "items",
						PlanID:  fmt.Sprintf("plan_%d", sess.ID),
						Entries: entries,
					},
				},
			}, 0)
			if err != nil {
				logger.Warn("failed to broadcast plan on session resume: %v", err)
			}
		}
	}
	msgs, err := funcs.GetHistory(sess)
	if err != nil {
		// 回放依赖完整历史：失败时不能返回"空页 + 无游标"，否则客户端会把读取
		// 失败误判成"历史已回放完毕"。
		return SessionResumeResponse{}, fmt.Errorf("load history failed: %v", err)
	}
	previousToolJSON := ""
	previousToolContent := ""
	prevMsgID := uint64(0)
	// nextCursor 更早的消息尚未回放时返回的下一页游标（编码本页最早一条消息）。
	nextCursor := ""
	if req.ReplayFrom != nil && req.ReplayFrom.Type == "start" {
		logger.Info("replay session: %s", req.SessionID)
		// 分页：从**最新**（活跃分支末端）往更早的方向回放，一次最多
		// sessionReplayPageSize 条消息——首屏只取最新一页，长历史不必先翻完全部旧消息；
		// 页内仍按 id 升序，每页都是连续的时间序片段，客户端把后续页接到时间线前端即可。
		end := len(msgs)
		if req.Cursor != "" {
			cur, cerr := decodeReplayCursor(req.Cursor)
			if cerr != nil {
				return SessionResumeResponse{}, fmt.Errorf("invalid cursor")
			}
			end = findReplayPageEnd(msgs, cur)
		}
		start := max(0, end-sessionReplayPageSize)
		page := msgs[start:end]
		// 页边界可能落在"agent 消息 → 它的工具结果"之间：本页最早一条是工具结果时，
		// 用更早的最近一条 agent 消息初始化工具渲染上下文——只用于渲染本页的工具调用，
		// 该 agent 消息本身属于更早的页、不在本页重复回放，toolCallId 中的 messageId
		// 也因此与不分页时逐条一致。
		if len(page) > 0 && page[0].Type == structs.MessagesRoleTool {
			for i := start - 1; i >= 0; i-- {
				if msgs[i].Type != structs.MessagesRoleAgent {
					continue
				}
				previousToolJSON = msgs[i].ToolCallingJSONString
				previousToolContent = msgs[i].ToolCallingContent
				prevMsgID = msgs[i].ID
				break
			}
		}
		for _, val := range page {
			switch val.Type {
			case structs.MessagesRoleUser:
				err := callSessionUpdate(req.SessionID, call, SessionUpdate{
					SessionID: req.SessionID,
					Update: SessionUpdateUpdate{
						SessionUpdate: "user_message",
						MessageID:     msgID(val.ID),
						Content:       []u.H{{"type": "text", "text": val.Delta}},
						AgentStatus:   new(u.ValDefault(val.AgentID, "")),
					},
				})
				if err != nil {
					return SessionResumeResponse{}, err
				}
			case structs.MessagesRoleAgent:
				// 活跃流已向新连接补发完整快照；历史回放跳过同一 message，避免重复。
				if _, active := activeMessageIDs[val.ID]; active {
					previousToolJSON = val.ToolCallingJSONString
					previousToolContent = val.ToolCallingContent
					prevMsgID = val.ID
					continue
				}
				if val.ThinkingDelta != "" {
					err := callSessionUpdate(req.SessionID, call, SessionUpdate{
						SessionID: req.SessionID,
						Update: SessionUpdateUpdate{
							SessionUpdate: "agent_thought",
							MessageID:     msgID(val.ID),
							Content:       []u.H{{"type": "text", "text": val.ThinkingDelta}},
							AgentStatus:   new(u.ValDefault(val.AgentID, "")),
						},
					})
					if err != nil {
						return SessionResumeResponse{}, err
					}
				}
				err := callSessionUpdate(req.SessionID, call, SessionUpdate{
					SessionID: req.SessionID,
					Update: SessionUpdateUpdate{
						SessionUpdate: "agent_message",
						MessageID:     msgID(val.ID),
						Content:       []u.H{{"type": "text", "text": val.Delta}},
						AgentStatus:   new(u.ValDefault(val.AgentID, "")),
					},
				})
				previousToolJSON = val.ToolCallingJSONString
				previousToolContent = val.ToolCallingContent
				prevMsgID = val.ID
				if err != nil {
					return SessionResumeResponse{}, err
				}
				if val.TotalTokens != 0 || val.CachedTokens != 0 || val.PromptTokens != 0 || val.CompletionTokens != 0 {
					err = broadcastSessionUpdate(req.SessionID, SessionUpdate{
						SessionID: req.SessionID,
						Update: SessionUpdateUpdate{
							SessionUpdate: "usage_update",
							Used:          uint64(val.TotalTokens),
							Size:          currentTokenLimit(sess),
						},
					}, 0)
				}
			case structs.MessagesRoleTool:
				if previousToolJSON != "" {
					jsonObj := []u.H{}
					err := json.Unmarshal([]byte(strings.TrimSpace(previousToolJSON)), &jsonObj)
					if err != nil {
						logger.Warn("error when replay session marshal json: %v", err)
						continue
					}
					// 解析持久化的 tool_call content（含 edit 的 ACP v2 Diffs 段），按工具 ID 匹配重放
					contentMap := map[string]any{}
					if previousToolContent != "" {
						if err := json.Unmarshal([]byte(previousToolContent), &contentMap); err != nil {
							logger.Warn("error when replay session unmarshal tool content: %v", err)
						}
					}
					// 工具结果里带 @temp/run/<n>：回放时为 run 调用补上 terminal id，
					// 客户端才能在历史里把工具调用与终端内容对应起来。
					replayTerminalIDs := replayRunTerminalIDs(val.Delta)
					for _, obj := range jsonObj {
						toolName, ok := u.GetH[string](obj, "name")
						if !ok {
							logger.Warn("error when replay session without tool name: %v", err)
							continue
						}
						toolID, ok := u.GetH[string](obj, "id")
						if !ok {
							logger.Warn("error when replay session without tool id: %v", err)
							continue
						}
						// 原始参数（落库的 tool_calling_json_string.parameters）：重建展示内容的数据来源。
						params, _ := u.GetH[any](obj, "parameters")
						content, hasContent := contentMap[toolID]
						if !hasContent || content == nil {
							// 兜底：早期数据的 tool_calling_content 为空（历史上只有 edit 落库），
							// 用与直播同一份渲染从完整参数重建，保证两端展示一致、参数不省略。
							content = structs.BuildToolCallingContent(toolName, prevMsgID, params)
						}
						err = callSessionUpdate(req.SessionID, call, SessionUpdate{
							SessionID: req.SessionID,
							Update: SessionUpdateUpdate{
								SessionUpdate:  "tool_call_update",
								ToolCallID:     fmt.Sprintf("call_%d_%d_%s", sess.ID, prevMsgID, toolID),
								Title:          fmt.Sprintf("[Call %s]%s", toolName, toolID),
								Kind:           u.Default(ToolNameToTypeMap, toolName, "other"),
								Status:         "completed",
								Content:        content,
								ToolTerminalID: replayTerminalIDs[toolID],
							},
						})
						if err != nil {
							return SessionResumeResponse{}, err
						}
					}
				}
			}
		}
		// 还有更早的消息未回放时返回下一页游标（编码本页最早一条消息）。
		if start > 0 && len(page) > 0 {
			cur, cerr := encodeReplayCursor(&page[0])
			if cerr != nil {
				logger.Warn("failed to encode replay cursor for session %s: %v", req.SessionID, cerr)
			} else {
				nextCursor = cur
			}
		}
		latestCtx, latestTyp := sess.SnapshotLatest()
		if len(latestCtx) != 0 {
			for id, val := range latestCtx {
				stx := strings.SplitN(id, "_", 4)
				s := ""
				if len(stx) == 4 {
					s = stx[3]
				}
				err = broadcastSessionUpdate(req.SessionID, SessionUpdate{
					SessionID: req.SessionID,
					Update: SessionUpdateUpdate{
						SessionUpdate: "tool_call_update",
						ToolCallID:    id,
						Kind:          ToolNameToTypeMap[latestTyp[id]],
						Status:        "pending",
						Title:         fmt.Sprintf("[Call %s]%s", latestTyp[id], s),
						Content:       val,
					},
				}, 0)
				if err != nil {
					logger.Warn("failed to broadcast session update: %v", err)
				}
			}
		}
	}
	// 有效模型：活跃子代理 > 会话 role > LastModelID（role 覆盖模型时下拉同步展示）。
	modelID := sess.EffectiveModelID()

	availableCommands := availableCommandList()
	err = broadcastSessionUpdate(req.SessionID, u.H{
		"sessionId": req.SessionID,
		"update": u.H{
			"sessionUpdate":     "available_commands_update",
			"availableCommands": availableCommands,
		}}, 0)
	if err != nil {
		logger.Warn("failed to broadcast session update: %v", err)
	}

	configOptions := buildConfigOptions(sess.Root, modelID, sess.Role, sess.ReasoningEffort)
	err = broadcastSessionUpdate(req.SessionID, SessionUpdate{
		SessionID: req.SessionID,
		Update: SessionUpdateUpdate{
			SessionUpdate: "config_option_update",
			ConfigOptions: configOptions,
		},
	}, 0)

	return SessionResumeResponse{
		ConfigOptions: configOptions,
		Cursor:        nextCursor,
	}, nil
}

// SessionCloseRequest 关闭会话的请求（ACP v2 session/close）
type SessionCloseRequest struct {
	SessionID string `json:"sessionId"`
}

// SessionClose 关闭会话：释放会话资源但不删除聊天记录。
// 无其他连接时才真正释放（scheduleSessionRelease 内部处理）；返回空对象 {}。
func SessionClose(req SessionCloseRequest, call func(string, any, *string) error, connID uint64) (u.H, error) {
	if req.SessionID == "" {
		return u.H{}, fmt.Errorf("sessionId is empty")
	}
	// 校验并映射到注册表中的规范键；只能关闭本连接绑定过的会话，
	// 否则任意连接都能释放其他连接持有的会话。
	cwd, id, err := sessionID2Cwd(req.SessionID)
	if err != nil {
		return u.H{}, err
	}
	sessionID := cwd2SessionID(cwd, id)
	if !sessionBoundToConn(connID, sessionID) {
		return u.H{}, fmt.Errorf("session %s is not bound to this connection", sessionID)
	}
	// 解绑当前连接并调度释放
	unregisterConnCall(connID, sessionID)
	bindedSessionOnConnMu.Lock()
	bindedSessionOnConn[connID] = slices.DeleteFunc(bindedSessionOnConn[connID], func(s string) bool { return s == sessionID })
	bindedSessionOnConnMu.Unlock()
	scheduleSessionRelease(sessionID)
	return u.H{}, nil
}

// msgID 生成 ACP messageId（基于 DB 消息 ID，直播与回放一致）
func msgID(id uint64) string {
	return "msg_" + strconv.FormatUint(id, 10)
}

// currentTokenLimit 返回当前模型上下文窗口大小（usage_update 的 size）
func currentTokenLimit(sess *structs.Chats) uint64 {
	if sess == nil {
		return 8192
	}
	modelID := sess.EffectiveModelID()
	if cfg, ok := config.For(sess.Root).Model.Models[int32(modelID)]; ok {
		return uint64(cfg.TokenLimit)
	}
	return 8192
}

// SessionSetConfigOptionRequest 设置配置选项的请求
type SessionSetConfigOptionRequest struct {
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId"`
	Type      string `json:"type"` // "id"（select）| "boolean"（ACP v2 必填）
	Value     string `json:"value"`
}

// SessionSetConfigOptionResponse 设置配置选项的响应
type SessionSetConfigOptionResponse struct {
	ConfigOptions []ConfigOption `json:"configOptions"`
}

// SessionSetConfigOption 设置配置选项（如模型选择）
func SessionSetConfigOption(req SessionSetConfigOptionRequest, call func(string, any, *string) error, connID uint64) (SessionSetConfigOptionResponse, error) {
	if req.SessionID == "" {
		return SessionSetConfigOptionResponse{}, fmt.Errorf("sessionId is empty")
	}
	if req.ConfigID == "" {
		return SessionSetConfigOptionResponse{}, fmt.Errorf("configId is empty")
	}
	// role 允许空值（表示清除、回到默认主 agent），其余选项仍要求非空。
	if req.Value == "" && req.ConfigID != "role" {
		return SessionSetConfigOptionResponse{}, fmt.Errorf("value is empty")
	}

	// 解析会话ID（用于验证格式）
	_, _, err := sessionID2Cwd(req.SessionID)
	if err != nil {
		return SessionSetConfigOptionResponse{}, fmt.Errorf("invalid sessionId: %v", err)
	}

	// 获取会话对象
	sessLock.Lock()
	sessObj, ok := sessions[req.SessionID]
	if !ok {
		sessLock.Unlock()
		return SessionSetConfigOptionResponse{}, fmt.Errorf("session not found")
	}
	sessLock.Unlock()

	sess := sessObj.session

	// 根据 configId 处理相应的配置更新
	switch req.ConfigID {
	case "model":
		logger.Info("set model %s in session=%s", req.Value, req.SessionID)
		// 会话 role 显式配置了模型时，EffectiveModelID 会覆盖本次选择：直接报错，
		// 避免"设置成功但请求仍用 role 模型"的静默不一致。
		if !sess.HasActiveAgent() && sess.RoleConfig.AgentModel > 0 {
			return SessionSetConfigOptionResponse{}, fmt.Errorf(
				"model is overridden by session role %q; clear the role first", sess.Role)
		}
		// 解析模型值格式："index/modelId"
		parts := strings.SplitN(req.Value, "/", 2)
		if len(parts) != 2 {
			return SessionSetConfigOptionResponse{}, fmt.Errorf("invalid model value format")
		}

		modelIdx, err := strconv.ParseInt(parts[0], 10, 32)
		if err != nil {
			return SessionSetConfigOptionResponse{}, fmt.Errorf("invalid model index: %v", err)
		}

		// 验证模型是否存在且未被隐藏
		cfg := config.For(sess.Root).Model.Models
		if mc, ok := cfg[int32(modelIdx)]; !ok || mc.Hide {
			return SessionSetConfigOptionResponse{}, fmt.Errorf("model not found: %s", req.Value)
		}

		// 使用现有的 SelectModel 函数来更新模型
		err = funcs.SelectModel(sess, int32(modelIdx))
		if err != nil {
			return SessionSetConfigOptionResponse{}, fmt.Errorf("failed to set model: %v", err)
		}

	case "thought_level":
		logger.Info("set thought level %s in session=%s", req.Value, req.SessionID)
		switch req.Value {
		case "unset", "low", "medium", "high", "max", "xhigh":
			sess.ReasoningEffort = req.Value
			if err := sess.DB.Model(&structs.Chats{}).Where("id = ?", sess.ID).
				Update("reasoning_effort", req.Value).Error; err != nil {
				return SessionSetConfigOptionResponse{}, fmt.Errorf("failed to set thought level: %v", err)
			}
		default:
			return SessionSetConfigOptionResponse{}, fmt.Errorf("invalid thought level: %s", req.Value)
		}

	case "role":
		// 空 value 表示清除角色；applySessionRole 与私有 RPC 共用校验/落库逻辑。
		logger.Info("set role %q in session=%s", req.Value, req.SessionID)
		if err := applySessionRole(sess, req.Value); err != nil {
			return SessionSetConfigOptionResponse{}, err
		}

	default:
		return SessionSetConfigOptionResponse{}, fmt.Errorf("unknown config option: %s", req.ConfigID)
	}

	// 生成更新后的配置选项列表：model 展示实际生效值（role 可能覆盖模型）。
	configOptions := buildConfigOptions(sess.Root, sess.EffectiveModelID(), sess.Role, sess.ReasoningEffort)

	// 广播配置更新到所有连接到该会话的客户端
	err = broadcastSessionUpdate(req.SessionID, SessionUpdate{
		SessionID: req.SessionID,
		Update: SessionUpdateUpdate{
			SessionUpdate: "config_option_update",
			ConfigOptions: configOptions,
		},
	}, 0) // 不排除任何连接，所有客户端都需要知道配置更新

	if err != nil {
		logger.Warn("failed to broadcast session update: %v", err)
	}

	return SessionSetConfigOptionResponse{
		ConfigOptions: configOptions,
	}, nil
}

// SessionDeleteRequest 删除会话的请求
type SessionDeleteRequest struct {
	SessionID string `json:"sessionId"`
}

// SessionListRequest 列出会话的请求
type SessionListRequest struct {
	Cwd    string `json:"cwd"`
	Cursor string `json:"cursor,omitempty"`
}

// SubAgentListRequest 列出 subagent 的请求
type SubAgentListRequest struct {
	SessionID string `json:"sessionId"`
}

// SubAgentListResponse 列出 subagent 的响应
type SubAgentListResponse struct {
	Subagents []AgentsInfo    `json:"agents"`
	Tags      []AgentTagsInfo `json:"tags"`
}

// AgentsInfo subagent 信息
type AgentsInfo struct {
	Name string `json:"name"`
	Tag  string `json:"tag"`
	Path string `json:"path"`
}

// AgentTagsInfo subagent tag 信息
type AgentTagsInfo struct {
	Name        string `json:"name"`
	ID          string `json:"id"`
	ModelID     int32  `json:"modelId"`
	Color       string `json:"color"`
	AutoApprove string `json:"autoApproveExpr"`
	AutoReject  string `json:"autoRejectExpr"`
	Description string `json:"description"`
	Prompt      string `json:"prompt"`
	ShortPrompt string `json:"shortPrompt"`
}

// SessionInfo 会话信息
type SessionInfo struct {
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Title     string `json:"title"`
	// Role 会话角色（agent tag，空串 = 默认主 agent）。客户端列表页可直接展示。
	Role string `json:"role,omitempty"`
	// UpdatedAt 最后活动时间（RFC 3339，UTC）。历史数据未记录时间时显示为 Unix 纪元 "1970-01-01T00:00:00Z"。
	UpdatedAt string `json:"updatedAt"`
}

// SessionListResponse 列出会话的响应
type SessionListResponse struct {
	Sessions []SessionInfo `json:"sessions"`
	// NextCursor 不透明分页游标。存在时表示还有更多会话，客户端将其作为下一页请求的 cursor 参数。
	NextCursor string `json:"nextCursor,omitempty"`
}

// sessionListPageSize 会话列表单页最大数量（ACP cursor 分页）。
const sessionListPageSize = 30

// sessionCursor 会话列表分页游标（对客户端不透明）。
// 以 (UpdatedAt, ID) 复合键定位，与 GetChats 的 (UpdatedAt DESC, ID DESC) 排序保持一致。
type sessionCursor struct {
	UpdatedAt time.Time `json:"u"`
	ID        uint32    `json:"i"`
}

// encodeSessionCursor 将游标编码为不透明字符串（本页最后一项）。
func encodeSessionCursor(chat *structs.Chats) (string, error) {
	b, err := json.Marshal(sessionCursor{UpdatedAt: chat.UpdatedAt, ID: chat.ID})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// decodeSessionCursor 解码不透明游标。格式非法时报错（ACP 规范：无效 cursor 应返回错误）。
func decodeSessionCursor(s string) (sessionCursor, error) {
	var cur sessionCursor
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return cur, err
	}
	if err := json.Unmarshal(b, &cur); err != nil {
		return cur, err
	}
	return cur, nil
}

// findSessionPageStart 在按 (UpdatedAt DESC, ID DESC) 排序的会话列表中，返回下一页起点下标。
// 游标指向上一页的最后一项，因此下一页从第一个"排序位置旧于游标"的会话开始。
// 若游标对应的会话已被删除，按复合键比较仍能正确跳过，不会重复或遗漏。
func findSessionPageStart(chats []*structs.Chats, cur sessionCursor) int {
	for i, c := range chats {
		if sessionOlderThanCursor(c, cur) {
			return i
		}
	}
	return len(chats)
}

// sessionOlderThanCursor 判断会话在 (UpdatedAt, ID) 复合键上是否严格"旧于"游标。
// UpdatedAt 零值视为最旧；时间相等时以 ID 判断（ID 更大 = 创建更晚）。
func sessionOlderThanCursor(c *structs.Chats, cur sessionCursor) bool {
	if c.UpdatedAt.Equal(cur.UpdatedAt) {
		return c.ID < cur.ID
	}
	return c.UpdatedAt.Before(cur.UpdatedAt)
}

// SessionList 列出工作目录中的所有会话（ACP v2 session/list）。
// 按最后活动时间倒序（新→旧），每页最多 sessionListPageSize 条，返回 nextCursor 支持 cursor 翻页。
func SessionList(req SessionListRequest, call func(string, any, *string) error, connID uint64) (SessionListResponse, error) {
	req.Cwd = filepath.Clean(req.Cwd)
	info, err := os.Stat(req.Cwd)
	if err != nil || !info.IsDir() {
		return SessionListResponse{}, fmt.Errorf("cwd not found or not a directory")
	}
	info, err = os.Stat(filepath.Join(req.Cwd, ".alkaid0"))
	if err != nil || !info.IsDir() {
		return SessionListResponse{}, fmt.Errorf("cwd not inited")
	}

	db, err := loadDB(req.Cwd)
	if err != nil {
		return SessionListResponse{}, err
	}
	// 平衡引用计数
	defer closeDB(req.Cwd)

	chats, err := funcs.GetChats(db)
	if err != nil {
		return SessionListResponse{}, err
	}
	// 跳过空会话：active_leaf_id 为 NULL 表示会话还没有任何消息（新建后从未发言，
	// 或消息被全部删除）。这类会话不展示，也不占用分页容量（必须在分页之前过滤）。
	chats = slices.DeleteFunc(chats, func(c *structs.Chats) bool {
		return c.ActiveLeafID == nil
	})

	// cursor 分页：定位到上一页游标之后，取一页会话
	start := 0
	if req.Cursor != "" {
		cur, err := decodeSessionCursor(req.Cursor)
		if err != nil {
			return SessionListResponse{}, fmt.Errorf("invalid cursor")
		}
		start = findSessionPageStart(chats, cur)
	}
	end := min(start+sessionListPageSize, len(chats))
	page := chats[start:end]

	// 客户端展示脱敏：会话标题由模型根据对话生成，可能带有敏感内容。
	// 列表 RPC 不经过 session/update，需要在这里单独处理。
	var titleMasker *mask.ClientMasker
	if cfg := config.For(req.Cwd).DataMask; cfg.Enable && cfg.MaskClientMessages {
		titleMasker = mask.NewClientMasker(db)
		if titleMasker != nil {
			titleMasker.SetConfig(cfg)
		}
	}
	sess := make([]SessionInfo, len(page))
	for idx, chat := range page {
		// 展示回退链：用户设置的标题 → AI 生成的标题 → Untitled(N)
		tit := chat.Title
		if tit == "" {
			tit = chat.AITitle
		}
		if tit == "" {
			tit = fmt.Sprintf("Untitled(%d)", chat.ID)
		}
		if titleMasker != nil {
			tit = titleMasker.Text(tit)
		}
		sess[idx] = SessionInfo{
			SessionID: cwd2SessionID(req.Cwd, chat.ID),
			Cwd:       req.Cwd,
			Title:     tit,
			Role:      chat.Role,
			UpdatedAt: formatSessionUpdatedAt(chat),
		}
	}

	resp := SessionListResponse{Sessions: sess}
	if end < len(chats) && len(page) > 0 {
		// 还有更多结果，游标编码本页最后一项
		if cur, err := encodeSessionCursor(page[len(page)-1]); err == nil {
			resp.NextCursor = cur
		}
	}
	return resp, nil
}

// formatSessionUpdatedAt 将会话最后活动时间格式化为 RFC 3339（UTC）。
// 零值（历史数据未记录时间）返回 Unix 纪元 "1970-01-01T00:00:00Z"，保证客户端始终能取到时间。
func formatSessionUpdatedAt(chat *structs.Chats) string {
	if chat.UpdatedAt.IsZero() {
		return time.Unix(0, 0).UTC().Format(time.RFC3339)
	}
	return chat.UpdatedAt.UTC().Format(time.RFC3339)
}

// SessionDelete 删除会话（ACP session/delete）
// 根据 ACP 规范：
//   - 删除的会话不再出现在 session/list 结果中
//   - 删除已删除或不存在的会话应静默成功
//   - 返回空对象 {}
//
// 不依赖内存注册表校验：sessionId 按字符串解析出 cwd+id，cwd 路径存在则加载该目录数据库，
// 直接执行删除 SQL，冷会话（未 new/resume）同样可删。路径不存在 / DB 不可用 / 会话不存在均静默成功。
func SessionDelete(req SessionDeleteRequest, call func(string, any, *string) error, connID uint64) (u.H, error) {
	if req.SessionID == "" {
		return u.H{}, fmt.Errorf("sessionId is empty")
	}

	// 优先内存注册表；冷会话按字符串解析，但 cwd 必须规范且已有 .alkaid0，
	// 不能凭客户端字符串在任意目录创建/读取会话库（见 resolveSessionTarget）。
	cwd, id, err := resolveSessionTarget(req.SessionID)
	if err != nil {
		// 无效的会话ID，按规范静默成功
		return u.H{}, nil
	}

	// 先判断路径是否存在：不存在则无可删除内容，静默成功
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		return u.H{}, nil
	}

	// 如果会话当前活跃，先关闭它（取消延迟释放定时器 + closeSession 释放引用）
	sessLock.Lock()
	if obj, ok := sessions[req.SessionID]; ok && obj.session != nil && obj.session.ID == id {
		// 取消任何待处理的延迟释放定时器
		if obj.releaseTimer != nil {
			obj.releaseTimer.Stop()
			obj.releaseTimer = nil
		}
		sessLock.Unlock()
		closeSession(req.SessionID)
	} else {
		sessLock.Unlock()
	}

	// 路径存在则尝试加载 db
	db, err := loadDB(cwd)
	if err != nil {
		return u.H{}, nil
	}
	defer closeDB(cwd)

	// 执行删除。会话本就不存在（0 行受影响）时 GORM 不报错，符合"静默成功"的约定；
	// 但真正删除失败必须上报，否则客户端以为已删除、而会话行仍留在磁盘上。
	// 删除只作用于会话表：消息等聊天记录按设计保留（见 funcs.DeleteChat）。
	if err := funcs.DeleteChat(db, &structs.Chats{ID: id}); err != nil {
		return u.H{}, fmt.Errorf("failed to delete session: %w", err)
	}
	// 队列是运行态数据（不是聊天历史），删除会话时一并清理。
	if err := db.Where("chat_id = ?", id).Delete(&structs.MsgQueueItems{}).Error; err != nil {
		logger.Warn("delete message queue for session %d: %v", id, err)
	}

	return u.H{}, nil
}

// SessionUpdateRequest 客户端发起的 session/update 请求参数（ACP v2 双向扩展）。
// Update 为原始 JSON，便于按 session_info_update 负载做字段级解析（区分"未提供"与"清除"）。
type SessionUpdateRequest struct {
	SessionID string          `json:"sessionId"`
	Update    json.RawMessage `json:"update"`
}

// HandleSessionUpdate 处理客户端发起的 session/update 请求。
// 当前支持 ACP v2 session_info_update 变体：更新会话标题（title）。
//   - 会话无需预先 new/resume：sessionId 未在内存注册表时，按字符串解析 cwd+id，
//     并打开数据库校验会话真实存在（parseSessionID 结果必须经 DB 确认，与 session/resume 冷还原同信任模型）。
//   - title 指针语义：nil=不修改（字段未提供或为 null）；空串=清除用户标题（回退 AI 标题）；非空=设置用户标题。
//   - 变更单列落库（GORM autoUpdateTime 同步刷新 updated_at），并向该会话所有已连接客户端广播
//     session_info_update 通知（含发起者），客户端据此刷新会话列表。
func HandleSessionUpdate(req SessionUpdateRequest, call func(string, any, *string) error, connID uint64) (u.H, error) {
	if req.SessionID == "" {
		return u.H{}, fmt.Errorf("sessionId is empty")
	}
	var upd struct {
		SessionUpdate string  `json:"sessionUpdate"`
		Title         *string `json:"title"`
	}
	if err := json.Unmarshal(req.Update, &upd); err != nil {
		return u.H{}, fmt.Errorf("invalid update payload: %v", err)
	}
	if upd.SessionUpdate != "session_info_update" {
		return u.H{}, fmt.Errorf("unsupported session update variant: %q", upd.SessionUpdate)
	}

	// 解析会话：优先内存注册表（防伪造 cwd）；冷会话退化为字符串解析时，
	// cwd 必须是规范绝对路径且已有 .alkaid0（见 resolveSessionTarget）。
	cwd, id, err := resolveSessionTarget(req.SessionID)
	if err != nil {
		return u.H{}, err
	}

	db, err := loadDB(cwd)
	if err != nil {
		return u.H{}, err
	}
	defer closeDB(cwd)

	// 校验会话真实存在（parseSessionID 的解析结果必须经数据库确认）
	chat, err := funcs.QueryChat(db, id)
	if err != nil {
		return u.H{}, fmt.Errorf("session not found")
	}

	// 应用标题变更（title 为 nil 时跳过，避免误清除）
	if upd.Title != nil {
		newTitle := *upd.Title
		if newTitle != chat.Title {
			if err := db.Model(&structs.Chats{}).Where("id = ?", chat.ID).
				Update("title", newTitle).Error; err != nil {
				return u.H{}, err
			}
			chat.Title = newTitle
			// 单列 Update 触发 GORM autoUpdateTime 刷新 DB 的 updated_at，内存同步避免广播时间滞后
			chat.UpdatedAt = time.Now()
		}
	}

	// 会话已加载（在线）时同步内存态，保证运行期展示一致
	sessLock.Lock()
	if obj, ok := sessions[req.SessionID]; ok && obj.session != nil && obj.session.ID == id {
		obj.session.Title = chat.Title
		obj.session.UpdatedAt = chat.UpdatedAt
	}
	sessLock.Unlock()

	// 广播最终展示标题（用户标题 → AI 标题 → Untitled(N)）给所有已连接客户端
	display := chat.Title
	if display == "" {
		display = chat.AITitle
	}
	if display == "" {
		display = fmt.Sprintf("Untitled(%d)", chat.ID)
	}
	broadcastSessionInfoUpdate(chat, req.SessionID, display)

	return u.H{}, nil
}

// SubAgentList 列出工作目录中所有 subagent
func SubAgentList(req SubAgentListRequest, call func(string, any, *string) error, connID uint64) (SubAgentListResponse, error) {
	if req.SessionID == "" {
		return SubAgentListResponse{}, fmt.Errorf("sessionId is empty")
	}

	// 解析会话ID
	_, _, err := sessionID2Cwd(req.SessionID)
	if err != nil {
		return SubAgentListResponse{}, fmt.Errorf("invalid sessionId: %v", err)
	}

	// 获取会话对象
	sessLock.Lock()
	sessObj, ok := sessions[req.SessionID]
	if !ok {
		sessLock.Unlock()
		return SubAgentListResponse{}, fmt.Errorf("session not found")
	}
	sessLock.Unlock()

	sess := sessObj.session

	db := sess.DB

	if db == nil {
		return SubAgentListResponse{}, fmt.Errorf("session not found")
	}

	agents, err := funcs.GetAgents(sess)
	if err != nil {
		return SubAgentListResponse{}, fmt.Errorf("failed to get agents: %v", err)
	}
	tags := funcs.GetAgentTagsFor(sess.Root)

	return SubAgentListResponse{
		Subagents: u.MapFilter(agents, func(v structs.SubAgents) (AgentsInfo, bool) {
			return AgentsInfo{
				Name: v.ID,
				Tag:  v.AgentID,
				Path: v.BindPath,
			}, !v.Deleted
		}),
		Tags: u.MapFilter(tags, func(v funcs.AgentTagsList) (AgentTagsInfo, bool) {
			return AgentTagsInfo{
				Name:    v.Agent.AgentName,
				ID:      v.ID,
				ModelID: v.Agent.AgentModel,
				Color: fmt.Sprintf("#%02X%02X%02X",
					v.Agent.Color.Red,
					v.Agent.Color.Green,
					v.Agent.Color.Blue,
				),
				AutoApprove: v.Agent.AutoApprove,
				AutoReject:  v.Agent.AutoReject,
				Description: v.Agent.AgentDescription,
				Prompt:      v.Agent.AgentPrompt,
				ShortPrompt: v.Agent.AgentShortDescription,
			}, !v.Agent.Internal
		}),
	}, nil
}
