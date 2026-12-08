package actions

import (
	"fmt"
	"sync"

	"github.com/cxykevin/alkaid0/product"
	u "github.com/cxykevin/alkaid0/utils"
)

const protoVersion = 2

// InitializeRequest 初始化请求（ACP v2：客户端与服务端共享 capabilities + info）
type InitializeRequest struct {
	ProtocolVersion int `json:"protocolVersion"`
	Capabilities    u.H `json:"capabilities"`
	Info            u.H `json:"info"`
}

// InitializeResponse 初始化响应（ACP v2：客户端与服务端共享 capabilities + info）
type InitializeResponse struct {
	ProtocolVersion int   `json:"protocolVersion"`
	Capabilities    u.H   `json:"capabilities"`
	Info            u.H   `json:"info"`
	AuthMethods     []u.H `json:"authMethods"`
}

// AgentCapabilities 服务端能力常量（ACP v2：能力标记为 {} 对象而非布尔。
// list/resume/close/prompt/cancel/update 为 session 基线无需标记；delete 为可选扩展）
var AgentCapabilities = u.H{
	"session": u.H{
		"prompt": u.H{
			"image":           u.H{},
			"embeddedContext": u.H{},
		},
		"delete": u.H{},
	},
	// alkaid0 扩展能力：服务器支持的私有扩展协议版本
	"alk.cxykevin.top/alkaid0/v0.4": u.H{},
	"alk.cxykevin.top/alkaid0/v0.5": u.H{},
	"alk.cxykevin.top/alkaid0/v0.6": u.H{},
	// v0.7：prompt 支持 image 内容块（data/uri），图片存于工作区 .alkaid0/images，
	// 以 @image/{id} 虚拟路径供 read / fs/read 取回（见 docs/acp/extension.md §4.3）。
	"alk.cxykevin.top/alkaid0/v0.7": u.H{},
	// 会话消息队列：客户端需在自己的 capabilities 中显式声明同名能力才会收到推送。
	"alk.cxykevin.top/msgqueue": u.H{},
	// 定时任务查询/删除（alk.cxykevin.top/session/cron/list | delete），纯请求-响应，无推送。
	"alk.cxykevin.top/cron": u.H{},
	// 会话 goal：goal/get | goal/set + 推送 alk.cxykevin.top/session/goal。
	"alk.cxykevin.top/goal": u.H{},
	// 会话后台运行模式：推送 alk.cxykevin.top/session/background（/background 变更与建连时）。
	"alk.cxykevin.top/background": u.H{},
	// 会话 role（agent tag）：role/get | role/set + configOptions 的 role 选项。
	"alk.cxykevin.top/role": u.H{},
	// 进程级自身状态通知：alk.cxykevin.top/notification/list + 推送
	// alk.cxykevin.top/notification（如 Python 环境初始化中/失败）。
	// 客户端需在 initialize 中显式声明同名能力才会收到推送。
	"alk.cxykevin.top/notification": u.H{},
	// 随行（cloud/companion）状态查询：alk.cxykevin.top/companion/status。
	// 纯请求-响应，无推送；通知走 alk.cxykevin.top/notification。
	"alk.cxykevin.top/companion": u.H{},
}

// AgentInfo 服务端信息常量
var AgentInfo = u.H{
	"name":    "alkaid0",
	"title":   "Alkaid0",
	"version": product.Version,
}

var (
	clientConnCapsMu sync.RWMutex
	clientConnCaps   = map[uint64]u.H{}
)

// Initialize 初始化
func Initialize(req InitializeRequest, call func(string, any, *string) error, connID uint64) (InitializeResponse, error) {
	if req.ProtocolVersion != protoVersion {
		return InitializeResponse{}, fmt.Errorf("protocol version not match")
	}
	clientConnCapsMu.Lock()
	clientConnCaps[connID] = req.Capabilities
	clientConnCapsMu.Unlock()
	// 客户端可能晚于 session/new 才 initialize：声明能力后补推已绑定会话的队列快照。
	if connDeclaresMsgQueue(req.Capabilities) {
		go notifyMsgQueueForConn(connID)
	}
	// 进程级通知：登记连接级推送回调（不依赖会话），声明了能力的连接立即补推
	// 当前快照。initialize 可能晚于 session/new，这条路径同样要覆盖。
	registerNotifyConn(connID, call)
	if connDeclaresCapability(req.Capabilities, notificationCapability) {
		pushNotificationSnapshotToConn(connID, call)
	}
	return InitializeResponse{
		ProtocolVersion: protoVersion,
		Capabilities:    AgentCapabilities,
		Info:            AgentInfo,
		AuthMethods:     []u.H{},
	}, nil
}
