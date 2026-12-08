package startup

import (
	"time"

	"github.com/cxykevin/alkaid0/notify"
)

const (
	// pythonNotifyAPI Python 虚拟环境初始化的通知标识。
	pythonNotifyAPI = "python.venv"
	// pythonNotifyTitle 通知标题（英文兜底；客户端按 messageId 本地化）。
	pythonNotifyTitle = "Python environment"
	// pythonNotifyInitID 初始化中的消息 id。
	pythonNotifyInitID = "python.venv.initializing"
	// pythonNotifyFailedID 初始化失败的消息 id。
	pythonNotifyFailedID = "python.venv.failed"
	// pythonInitPollInterval 轮询 pythonenv 状态的间隔。
	// 外部依赖没有进度回调，只能按 IsReady/InitError 轮询；500ms 足够及时
	// 且开销可忽略。
	pythonInitPollInterval = 500 * time.Millisecond
)

// markPythonInitStarted 在启动 Python 初始化前写入 pending 通知。
func markPythonInitStarted(store *notify.Store) {
	if store == nil {
		return
	}
	_ = store.Set(notify.Notification{
		API:       pythonNotifyAPI,
		Status:    notify.StatusPending,
		MessageID: pythonNotifyInitID,
		Title:     pythonNotifyTitle,
		Message:   "Initializing the Python virtual environment…",
	})
}

// watchPythonInit 轮询 pythonenv 的初始化结果，并同步到进程级通知。
// 语义（没有消息就是好消息）：成功时清除通知；失败时保留 error 通知
// 直到用户处理（重启服务）。
func watchPythonInit(store *notify.Store, isReady func() bool, initErr func() error, interval time.Duration) {
	if store == nil || isReady == nil || initErr == nil {
		return
	}
	if interval <= 0 {
		interval = pythonInitPollInterval
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for range ticker.C {
		if err := initErr(); err != nil {
			_ = store.Set(notify.Notification{
				API:       pythonNotifyAPI,
				Status:    notify.StatusError,
				MessageID: pythonNotifyFailedID,
				Title:     pythonNotifyTitle,
				Message:   "Python environment initialization failed",
				Detail:    err.Error(),
			})
			return
		}
		if isReady() {
			store.Clear(pythonNotifyAPI)
			return
		}
	}
}
