// Package notify 维护 alkaid0 进程自身的状态通知。
//
// 设计约定（“没有消息就是好消息”）：只有「进行中 / 警告 / 失败」这类需要
// 用户关注的状态才会留在列表中；恢复正常后由生产者 Clear 掉，列表为空即
// 表示一切正常。每条通知由稳定的 api 标识（如 python.venv）区分，前端按
// api 渲染各自的状态界面。
//
// 通知是进程级、内存态数据：不落库，服务进程重启后由各生产者重新上报。
//
// 文案约定：Title / Message / Detail 一律使用英文（作为客户端没有对应本地化
// 词条时的兜底文本）；同时必须给出稳定的 MessageID（<api>.<event>），客户端
// 据此换成自己的语言。需要插值的信息放进 Args，英文兜底文本里保留同样的信息。
package notify

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Status 通知状态。
type Status string

const (
	// StatusPending 表示相关初始化 / 任务正在进行中。
	StatusPending Status = "pending"
	// StatusWarning 表示部分降级但仍可继续工作。
	StatusWarning Status = "warning"
	// StatusError 表示初始化 / 任务失败，需要用户关注。
	StatusError Status = "error"
)

// 注意：没有 success 状态——成功的语义就是「通知消失」（Clear）。
// 列表为空即一切正常，避免客户端维护「成功但还挂着」的中间态。
func (s Status) valid() bool {
	switch s {
	case StatusPending, StatusWarning, StatusError:
		return true
	default:
		return false
	}
}

// Notification 一条进程级通知。
type Notification struct {
	// API 通知的稳定标识（如 python.venv），前端据此区分展示。
	API string `json:"api"`
	// Status 当前状态。
	Status Status `json:"status"`
	// MessageID 稳定的消息标识（必填），客户端据此做 i18n。
	//
	// 约定的命名：<api>.<event>，例如 python.venv.failed、companion.auth_required。
	// 客户端按该 id 查自己的本地化文案（标题 + 说明），查不到时回退到
	// Title/Message 的英文兜底文本。同一个 id 的语义不得随版本改变；
	// 文案调整请改 Args 或新增 id。
	MessageID string `json:"messageId"`
	// Args 文案插值参数（可选），如 {"hostname": "alk-myhost"}。
	// 客户端做本地化时用它替换占位符；英文兜底文本已包含同样的信息。
	Args map[string]string `json:"args,omitempty"`
	// Title 简短标题（英文，可选）。
	Title string `json:"title,omitempty"`
	// Message 面向用户的一句话说明（英文，兜底文案）。
	Message string `json:"message"`
	// Detail 补充细节（英文，如错误原因，可选）。
	Detail string `json:"detail,omitempty"`
	// CreatedAt 首次出现时间（RFC 3339）。
	CreatedAt time.Time `json:"createdAt"`
	// UpdatedAt 最近一次更新时间（RFC 3339）。
	UpdatedAt time.Time `json:"updatedAt"`
}

// Snapshot 某一时刻的全部通知。
type Snapshot struct {
	// Revision 每次变更递增，前端可用于去重 / 丢弃乱序快照。
	Revision uint64 `json:"revision"`
	// Notifications 按 api 升序排列；空数组表示一切正常。
	Notifications []Notification `json:"notifications"`
}

type subscriber struct {
	id uint64
	fn func(Snapshot)
}

// Store 通知存储。零值不可用，请使用 NewStore。
type Store struct {
	mu       sync.Mutex
	items    map[string]Notification
	revision uint64
	subs     []subscriber
	nextSub  uint64
}

var defaultStore = NewStore()

// Default 返回进程级默认存储。服务端 RPC 与该包的使用方共享同一实例。
func Default() *Store { return defaultStore }

// NewStore 创建一个空存储（主要供测试使用）。
func NewStore() *Store {
	return &Store{items: make(map[string]Notification)}
}

// Set 新增或更新一条通知。API 为空或状态非法时返回错误。
// 同一 api 再次 Set 会保留 CreatedAt 并刷新 UpdatedAt。
func (s *Store) Set(n Notification) error {
	n.API = strings.TrimSpace(n.API)
	if n.API == "" {
		return errors.New("notify: empty api")
	}
	if n.Status == "" {
		n.Status = StatusPending
	}
	if !n.Status.valid() {
		return fmt.Errorf("notify: invalid status %q", n.Status)
	}
	// 文案必须是英文兜底 + 稳定 messageId：客户端按 id 本地化，缺词条时
	// 直接展示英文，避免出现空文案。
	n.MessageID = strings.TrimSpace(n.MessageID)
	if n.MessageID == "" {
		return errors.New("notify: empty messageId")
	}
	n.Message = strings.TrimSpace(n.Message)
	if n.Message == "" {
		return errors.New("notify: empty message")
	}

	now := time.Now()
	s.mu.Lock()
	if prev, ok := s.items[n.API]; ok {
		n.CreatedAt = prev.CreatedAt
	} else {
		n.CreatedAt = now
	}
	n.UpdatedAt = now
	s.items[n.API] = n
	s.revision++
	snap, subs := s.snapshotAndSubsLocked()
	s.mu.Unlock()

	fanout(snap, subs)
	return nil
}

// Clear 移除指定 api 的通知（恢复正常）。不存在时是空操作，不递增版本号。
func (s *Store) Clear(api string) {
	api = strings.TrimSpace(api)
	if api == "" {
		return
	}

	s.mu.Lock()
	if _, ok := s.items[api]; !ok {
		s.mu.Unlock()
		return
	}
	delete(s.items, api)
	s.revision++
	snap, subs := s.snapshotAndSubsLocked()
	s.mu.Unlock()

	fanout(snap, subs)
}

// ClearAll 移除全部通知（测试与进程内重置用）。
func (s *Store) ClearAll() {
	s.mu.Lock()
	if len(s.items) == 0 {
		s.mu.Unlock()
		return
	}
	clear(s.items)
	s.revision++
	snap, subs := s.snapshotAndSubsLocked()
	s.mu.Unlock()

	fanout(snap, subs)
}

// List 返回当前快照。返回的通知均为值拷贝，调用方可以安全修改。
func (s *Store) List() Snapshot {
	s.mu.Lock()
	snap, _ := s.snapshotAndSubsLocked()
	s.mu.Unlock()
	return snap
}

// Revision 返回当前版本号。
func (s *Store) Revision() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.revision
}

// Subscribe 注册快照变更回调，返回取消函数。回调在变更方 goroutine 中
// 同步执行（实现方已在锁外调用），因此回调不得回调本存储造成重入阻塞。
func (s *Store) Subscribe(fn func(Snapshot)) (cancel func()) {
	if fn == nil {
		return func() {}
	}

	s.mu.Lock()
	s.nextSub++
	id := s.nextSub
	s.subs = append(s.subs, subscriber{id: id, fn: fn})
	s.mu.Unlock()

	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for i, sub := range s.subs {
			if sub.id == id {
				s.subs = append(s.subs[:i], s.subs[i+1:]...)
				return
			}
		}
	}
}

func (s *Store) snapshotAndSubsLocked() (Snapshot, []subscriber) {
	snap := Snapshot{
		Revision:      s.revision,
		Notifications: make([]Notification, 0, len(s.items)),
	}
	for _, n := range s.items {
		snap.Notifications = append(snap.Notifications, n)
	}
	sort.Slice(snap.Notifications, func(i, j int) bool {
		return snap.Notifications[i].API < snap.Notifications[j].API
	})
	return snap, append([]subscriber(nil), s.subs...)
}

func fanout(snap Snapshot, subs []subscriber) {
	for _, sub := range subs {
		sub.fn(snap)
	}
}

// Set 向默认存储写入通知。
func Set(n Notification) error { return defaultStore.Set(n) }

// Clear 从默认存储移除通知。
func Clear(api string) { defaultStore.Clear(api) }

// List 返回默认存储的当前快照。
func List() Snapshot { return defaultStore.List() }

// Subscribe 向默认存储注册变更回调。
func Subscribe(fn func(Snapshot)) func() { return defaultStore.Subscribe(fn) }
