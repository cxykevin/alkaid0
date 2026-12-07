package actions

import (
	"sync"

	"github.com/cxykevin/alkaid0/notify"
	u "github.com/cxykevin/alkaid0/utils"
)

const (
	// notificationCapability 客户端在 initialize 中显式声明该能力后，
	// 服务端才会向该连接推送进程级通知（与 msgqueue 相同的门控方式）。
	notificationCapability = "alk.cxykevin.top/notification"
	// notificationUpdateMethod 进程级通知的推送方法名（服务端 → 客户端）。
	notificationUpdateMethod = "alk.cxykevin.top/notification"
)

// notifyConnCallMap 连接级推送回调：在 initialize 时登记、连接关闭时清理。
//
// 与 connCallMap 不同，这里不依赖 session/new|resume——Python 环境初始化这类
// 服务端自身状态在客户端还没有会话时就需要上报，因此必须按连接（而不是按
// 会话）维护回调。
var (
	notifyConnLock    sync.Mutex
	notifyConnCallMap = map[uint64]func(string, any, *string) error{}

	notifySubscribeOnce sync.Once
)

// registerNotifyConn 登记连接的推送回调（initialize 时调用）。
func registerNotifyConn(connID uint64, call func(string, any, *string) error) {
	if call == nil {
		return
	}
	notifyConnLock.Lock()
	notifyConnCallMap[connID] = call
	notifyConnLock.Unlock()
}

// unregisterNotifyConn 清理连接的回调（连接关闭时调用）。
func unregisterNotifyConn(connID uint64) {
	notifyConnLock.Lock()
	delete(notifyConnCallMap, connID)
	notifyConnLock.Unlock()
}

// subscribeNotificationBroadcast 把进程级通知存储的变更接到连接广播上。
// InitFuncs 可能被多次调用（测试），用 Once 保证只订阅一次。
func subscribeNotificationBroadcast() {
	notifySubscribeOnce.Do(func() {
		notify.Default().Subscribe(broadcastNotificationSnapshot)
	})
}

// connDeclaresCapability 判断 capabilities 是否显式声明了某个能力键。
// 与 msgqueue 的约定一致：值为 true 或对象（map）视为声明，其余视为未声明。
func connDeclaresCapability(caps u.H, key string) bool {
	if caps == nil {
		return false
	}
	v, ok := caps[key]
	if !ok {
		return false
	}
	switch t := v.(type) {
	case bool:
		return t
	case map[string]any:
		return true
	case u.H:
		return true
	default:
		return false
	}
}

func connHasNotificationCapability(connID uint64) bool {
	clientConnCapsMu.RLock()
	defer clientConnCapsMu.RUnlock()
	return connDeclaresCapability(clientConnCaps[connID], notificationCapability)
}

// broadcastNotificationSnapshot 向所有声明了能力的连接推送全量快照。
// 通知数量很少（通常 0~2 条），全量快照避免客户端做增量合并与乱序处理。
func broadcastNotificationSnapshot(snap notify.Snapshot) {
	type target struct {
		id uint64
		fn func(string, any, *string) error
	}

	notifyConnLock.Lock()
	targets := make([]target, 0, len(notifyConnCallMap))
	for id, fn := range notifyConnCallMap {
		targets = append(targets, target{id: id, fn: fn})
	}
	notifyConnLock.Unlock()

	clientConnCapsMu.RLock()
	allowed := make([]target, 0, len(targets))
	for _, t := range targets {
		if connDeclaresCapability(clientConnCaps[t.id], notificationCapability) {
			allowed = append(allowed, t)
		}
	}
	clientConnCapsMu.RUnlock()

	for _, t := range allowed {
		if err := t.fn(notificationUpdateMethod, snap, nil); err != nil {
			logger.Warn("failed to broadcast notification snapshot to conn %d: %v", t.id, err)
		}
	}
}

// pushNotificationSnapshotToConn 建连（initialize）后向单个连接补推一次快照。
// 通知是纯事件、不会重放；晚于通知产生才建连的客户端必须靠这次补发拿到
// 当前状态（列表为空同样要推，客户端据此确认一切正常）。
func pushNotificationSnapshotToConn(connID uint64, call func(string, any, *string) error) {
	if call == nil || !connHasNotificationCapability(connID) {
		return
	}
	if err := call(notificationUpdateMethod, notify.Default().List(), nil); err != nil {
		logger.Warn("failed to push notification snapshot to conn %d: %v", connID, err)
	}
}

// NotificationListRequest 列出进程级通知的请求（无参数）。
type NotificationListRequest struct{}

// NotificationList 返回当前进程级通知快照。
// 纯请求-响应，不要求连接声明能力；未声明能力的客户端也可以主动轮询。
func NotificationList(_ NotificationListRequest, _ func(string, any, *string) error, _ uint64) (notify.Snapshot, error) {
	return notify.Default().List(), nil
}
