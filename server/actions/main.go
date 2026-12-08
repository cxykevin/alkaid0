package actions

import (
	"github.com/cxykevin/alkaid0/log"
	"github.com/cxykevin/alkaid0/server/client/jsonrpc"
)

var logger = log.New("actions")

// rpcSrv jsonrpc 服务器实例（供 request_permission 等出站请求的响应关联使用）
var rpcSrv *jsonrpc.Server

// InitFuncs 初始化函数
func InitFuncs(srv *jsonrpc.Server) {
	rpcSrv = srv
	logger.Info("init functions")

	// 进程级自身状态通知：把存储变更接到连接广播上（只订阅一次）。
	subscribeNotificationBroadcast()

	{ // 系统
		jsonrpc.Set(srv, "initialize", Initialize)
		jsonrpc.Set(srv, "_close", Close)

		jsonrpc.Set(srv, "alk.cxykevin.top/config/get", ConfigGet)
		jsonrpc.Set(srv, "alk.cxykevin.top/config/set", ConfigSet)
		jsonrpc.Set(srv, "alk.cxykevin.top/config/reload", reloadFunc)
		jsonrpc.Set(srv, "alk.cxykevin.top/reload_config", reloadFunc)

		jsonrpc.Set(srv, "alk.cxykevin.top/usage", Usage)

		// 进程级自身状态通知（Python 环境初始化中/失败等）。
		// 推送方法与能力标记同名，见 docs/acp/extension.md。
		jsonrpc.Set(srv, "alk.cxykevin.top/notification/list", NotificationList)

		// 随行（cloud/companion）状态：是否编入 / 是否启用 / 是否在监听 /
		// 节点名 / tailnet 地址 / 完整地址 / 登录链接。纯请求-响应。
		jsonrpc.Set(srv, "alk.cxykevin.top/companion/status", CompanionStatus)
	}

	{ // 会话
		jsonrpc.Set(srv, "session/new", SessionNew)
		jsonrpc.Set(srv, "session/resume", SessionResume)
		jsonrpc.Set(srv, "session/close", SessionClose)
		jsonrpc.Set(srv, "session/list", SessionList)
		jsonrpc.Set(srv, "session/update", HandleSessionUpdate)
		jsonrpc.Set(srv, "session/delete", SessionDelete)
		jsonrpc.Set(srv, "session/set_config_option", SessionSetConfigOption)
		jsonrpc.Set(srv, "session/prompt", SessionPrompt)
		jsonrpc.Set(srv, "session/cancel", SessionCancel)

		jsonrpc.Set(srv, "alk.cxykevin.top/session/get_background", SessionGetBackground)
		jsonrpc.Set(srv, "alk.cxykevin.top/session/get_effort", SessionGetEffort)
		jsonrpc.Set(srv, "alk.cxykevin.top/session/terminal/list", SessionTerminalList)
		jsonrpc.Set(srv, "alk.cxykevin.top/session/terminal/status", SessionTerminalStatus)
		jsonrpc.Set(srv, "alk.cxykevin.top/session/terminal/stop", SessionTerminalStop)
		jsonrpc.Set(srv, "alk.cxykevin.top/session/terminal/history", SessionTerminalHistory)
		jsonrpc.Set(srv, "alk.cxykevin.top/session/terminal/workflow/status", SessionWorkflowStatus)
		jsonrpc.Set(srv, "alk.cxykevin.top/session/terminal/workflow/input", SessionWorkflowInput)
		jsonrpc.Set(srv, "alk.cxykevin.top/session/terminal/workflow/stop", SessionWorkflowStop)

		jsonrpc.Set(srv, "alk.cxykevin.top/list_subagent", SubAgentList)

		jsonrpc.Set(srv, "alk.cxykevin.top/phrases/list", PhraseList)

		// 定时任务（只给前端做展示与删除；新增/修改仍走 AI 的 cron 工具）
		jsonrpc.Set(srv, "alk.cxykevin.top/session/cron/list", CronList)
		jsonrpc.Set(srv, "alk.cxykevin.top/session/cron/delete", CronDelete)

		// 会话 goal（读写 + 推送 alk.cxykevin.top/session/goal）
		jsonrpc.Set(srv, "alk.cxykevin.top/session/goal/get", GoalGet)
		jsonrpc.Set(srv, "alk.cxykevin.top/session/goal/set", GoalSet)

		// 会话角色（agent tag；读写 + 作为 configId="role" 暴露给 set_config_option）
		jsonrpc.Set(srv, "alk.cxykevin.top/session/role/get", RoleGet)
		jsonrpc.Set(srv, "alk.cxykevin.top/session/role/set", RoleSet)

		// 会话消息队列（仅向声明了 alk.cxykevin.top/msgqueue 能力的连接推送）
		jsonrpc.Set(srv, "alk.cxykevin.top/session/msgqueue/list", MsgQueueList)
		jsonrpc.Set(srv, "alk.cxykevin.top/session/msgqueue/cancel", MsgQueueCancel)
		jsonrpc.Set(srv, "alk.cxykevin.top/session/msgqueue/update", MsgQueueUpdate)
		jsonrpc.Set(srv, "alk.cxykevin.top/session/msgqueue/clear", MsgQueueClear)
	}

	{ // 文件系统
		jsonrpc.Set(srv, "alk.cxykevin.top/fs/stat", FsStat)
		jsonrpc.Set(srv, "alk.cxykevin.top/fs/read", FsRead)
		jsonrpc.Set(srv, "alk.cxykevin.top/fs/write", FsWrite)
		jsonrpc.Set(srv, "alk.cxykevin.top/fs/mkdir", FsMkdir)
		jsonrpc.Set(srv, "alk.cxykevin.top/fs/rm", FsRm)
		jsonrpc.Set(srv, "alk.cxykevin.top/fs/chmod", FsChmod)
		jsonrpc.Set(srv, "alk.cxykevin.top/fs/chown", FsChown)
	}

	// 自动 Telemetry：每月一次，异步执行、失败静默，不阻塞启动。
	go runAutoTelemetry()
}

// Close 关闭连接
// 连接断开后不会立即释放会话，而是启动延迟释放定时器
// 若在超时时间内有新的客户端重连，会话会继续正常运行
func Close(req any, call func(string, any, *string) error, connID uint64) (any, error) {
	bindedSessionOnConnMu.Lock()
	sessionIDs := bindedSessionOnConn[connID]
	delete(bindedSessionOnConn, connID)
	bindedSessionOnConnMu.Unlock()
	for _, sessionID := range sessionIDs {
		// 先移除连接绑定，再启动延迟释放定时器
		unregisterConnCall(connID, sessionID)
		scheduleSessionRelease(sessionID)
	}
	clientConnCapsMu.Lock()
	delete(clientConnCaps, connID)
	clientConnCapsMu.Unlock()
	// 进程级通知的回调按连接维护，连接关闭时必须清理，避免向已断开的
	// 连接反复写入（同时防止 connID 复用后串号）。
	unregisterNotifyConn(connID)
	return nil, nil
}
