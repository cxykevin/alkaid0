package actions

import (
	"github.com/cxykevin/alkaid0/storage/structs"
	u "github.com/cxykevin/alkaid0/utils"
)

// backgroundUpdateName 会话后台运行模式快照事件的 sessionUpdate 名称。
const backgroundUpdateName = "alk.cxykevin.top/session/background"

// backgroundUpdateContent 构造后台运行模式快照事件内容。
func backgroundUpdateContent(background bool) u.H {
	return u.H{
		"sessionUpdate": backgroundUpdateName,
		"background":    background,
	}
}

// broadcastBackgroundUpdate 向会话所有连接广播当前后台运行模式。
// 后台模式只是进程内状态（不落库），/background on|off 变更后必须主动推送，
// 否则客户端只能轮询 get_background。
func broadcastBackgroundUpdate(sessionID string, background bool) {
	if err := broadcastSessionUpdate(sessionID, SessionUpdate{
		SessionID: sessionID,
		Update:    backgroundUpdateContent(background),
	}, 0); err != nil {
		logger.Warn("failed to broadcast background update: %v", err)
	}
}

// pushBackgroundToConn 建连（session/new、session/resume）后向该连接补推一次
// 后台运行模式。与状态、goal 快照一样：这类事件不会随 resume 重放，必须主动补发。
func pushBackgroundToConn(sessionID string, call func(string, any, *string) error, sess *structs.Chats) {
	if call == nil || sess == nil {
		return
	}
	obj, ok := lookupSession(sessionID)
	if !ok {
		return
	}
	_ = callSessionUpdate(sessionID, call, SessionUpdate{SessionID: sessionID, Update: backgroundUpdateContent(obj.background.Load())})
}
