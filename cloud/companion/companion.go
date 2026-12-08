// Package companion 实现"随行"：在进程内嵌一个 tailnet 节点
// （github.com/cxykevin/tslite），把现有的 ACP HTTP 服务在应用内 7 层
// 直接监听 tailnet 的 Server.Port 端口，客户端可在任意网络下直连。
//
// 编译开关：只有带 enable_companion 编译标签时才会编入 tslite 与节点逻辑；
// 默认构建里 Start 是空实现，配置 Enable=true 时仅通过进程级通知提示。
//
// 运行时语义：
//   - Server.Key 为空不启动（否则等于把可执行命令的 RPC 裸奔在 tailnet 里）
//   - 认证类失败不重试（等配置变更）；其它错误无限指数退避
//   - 登录链接写入 <配置目录同级>/ts_url.txt，供用户读取
//   - 配置变更（/reload、config/set）立即按新配置重建节点
package companion

import (
	"sync/atomic"
	"time"

	"github.com/cxykevin/alkaid0/notify"
)

// NotifyAPI 进程级通知里随行的稳定标识。
const NotifyAPI = "companion"

// LoginURLFileName 登录链接文件名，写在配置文件同级目录下。
const LoginURLFileName = "ts_url.txt"

// 通知消息 id（客户端据此本地化；Title/Message/Detail 是英文兜底文本）。
const (
	msgServerKeyMissing = "companion.server_key_missing"
	msgAuthFailed       = "companion.auth_failed"
	msgRetrying         = "companion.retrying"
	msgAuthRequired     = "companion.auth_required"
	msgNotCompiled      = "companion.not_compiled"
)

// Status 随行的运行时快照（给 alk.cxykevin.top/companion/status 用）。
type Status struct {
	// Compiled 当前二进制是否编入了随行（enable_companion）。
	Compiled bool `json:"compiled"`
	// Enabled 配置里是否启用（Cloud.Companion.Enable）。
	Enabled bool `json:"enabled"`
	// Running 节点是否已连上 tailnet 并在监听。
	Running bool `json:"running"`
	// Hostname 节点主机名（alk-<主机名>）。
	Hostname string `json:"hostname,omitempty"`
	// DNSName tailnet 内的完整域名（可用时）。
	DNSName string `json:"dnsName,omitempty"`
	// TailnetIPs 节点的 tailnet 地址。
	TailnetIPs []string `json:"tailnetIPs,omitempty"`
	// URL 客户端可直接使用的完整地址（含 key）。
	URL string `json:"url,omitempty"`
	// LoginURL 需要交互登录时的登录链接。
	LoginURL string `json:"loginURL,omitempty"`
	// Error 最近一次失败原因。
	Error string `json:"error,omitempty"`
}

// current 保存当前状态快照。用原子指针存不可变副本，读侧无锁。
var current atomic.Pointer[Status]

// Snapshot 返回当前状态快照。未编入随行时 Compiled=false。
func Snapshot() Status {
	if s := current.Load(); s != nil {
		return *s
	}
	return Status{}
}

// storeStatus 在旧快照副本上修改并整体替换。
func storeStatus(f func(*Status)) {
	old := Snapshot()
	f(&old)
	next := old
	current.Store(&next)
}

// report 写入一条随行通知。所有文案保持英文，具体信息用 Args 供客户端本地化插值。
func report(messageID string, status notify.Status, title, message, detail string, args map[string]string) {
	_ = notify.Default().Set(notify.Notification{
		API:       NotifyAPI,
		Status:    status,
		MessageID: messageID,
		Title:     title,
		Message:   message,
		Detail:    detail,
		Args:      args,
	})
}

// 退避参数：从 1s 起每次翻倍，不设实际上限（只防 time.Duration 溢出）。
const (
	initialBackoff = time.Second
	// maxBackoff 只是防溢出的护栏（约 146 年），实际等价于"无上限"。
	maxBackoff = time.Duration(1) << 62
)

// nextBackoff 返回下一次退避时长：翻倍并夹在护栏内。
func nextBackoff(d time.Duration) time.Duration {
	if d <= 0 {
		return initialBackoff
	}
	if d >= maxBackoff/2 {
		return maxBackoff
	}
	return d * 2
}
