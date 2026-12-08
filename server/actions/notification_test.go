package actions

import (
	"testing"
	"time"

	"github.com/cxykevin/alkaid0/notify"
	u "github.com/cxykevin/alkaid0/utils"
)

// notificationTestState 隔离进程级通知存储、连接回调与连接能力表。
func notificationTestState(t *testing.T) {
	t.Helper()

	notify.Default().ClearAll()

	notifyConnLock.Lock()
	oldConns := notifyConnCallMap
	notifyConnCallMap = map[uint64]func(string, any, *string) error{}
	notifyConnLock.Unlock()

	clientConnCapsMu.Lock()
	oldCaps := clientConnCaps
	clientConnCaps = map[uint64]u.H{}
	clientConnCapsMu.Unlock()

	t.Cleanup(func() {
		notifyConnLock.Lock()
		notifyConnCallMap = oldConns
		notifyConnLock.Unlock()

		clientConnCapsMu.Lock()
		clientConnCaps = oldCaps
		clientConnCapsMu.Unlock()

		notify.Default().ClearAll()
	})
}

func TestNotificationListReturnsSnapshot(t *testing.T) {
	notificationTestState(t)

	if err := notify.Default().Set(notify.Notification{
		API:       "python.venv",
		Status:    notify.StatusPending,
		MessageID: "python.venv.initializing",
		Message:   "Initializing the Python virtual environment…",
	}); err != nil {
		t.Fatalf("Set: %v", err)
	}

	snap, err := NotificationList(NotificationListRequest{}, nil, 0)
	if err != nil {
		t.Fatalf("NotificationList: %v", err)
	}
	if snap.Revision != 1 || len(snap.Notifications) != 1 {
		t.Fatalf("snapshot = %+v, want revision 1 / 1 notification", snap)
	}
	if snap.Notifications[0].API != "python.venv" || snap.Notifications[0].Status != notify.StatusPending {
		t.Fatalf("unexpected notification: %+v", snap.Notifications[0])
	}
}

func TestNotificationBroadcastCapabilityFilter(t *testing.T) {
	notificationTestState(t)

	const (
		connAllowed = uint64(9101)
		connMissing = uint64(9102)
		connFalse   = uint64(9103)
	)

	type received struct {
		connID uint64
		method string
		params any
	}
	events := make(chan received, 4)

	for _, id := range []uint64{connAllowed, connMissing, connFalse} {
		connID := id
		registerNotifyConn(connID, func(method string, params any, _ *string) error {
			events <- received{connID: connID, method: method, params: params}
			return nil
		})
	}

	clientConnCapsMu.Lock()
	clientConnCaps[connAllowed] = u.H{notificationCapability: u.H{}}
	clientConnCaps[connMissing] = u.H{}
	clientConnCaps[connFalse] = u.H{notificationCapability: false}
	clientConnCapsMu.Unlock()

	want := notify.Snapshot{
		Revision:      7,
		Notifications: []notify.Notification{{API: "python.venv", Status: notify.StatusError, MessageID: "python.venv.failed", Message: "failed"}},
	}
	broadcastNotificationSnapshot(want)

	var got received
	select {
	case got = <-events:
	case <-time.After(time.Second):
		t.Fatal("allowed connection did not receive the notification snapshot")
	}
	if got.connID != connAllowed {
		t.Fatalf("broadcast reached conn %d, want only %d", got.connID, connAllowed)
	}
	if got.method != notificationUpdateMethod {
		t.Fatalf("method = %q, want %q", got.method, notificationUpdateMethod)
	}
	snap, ok := got.params.(notify.Snapshot)
	if !ok {
		t.Fatalf("params type = %T, want notify.Snapshot", got.params)
	}
	if snap.Revision != want.Revision || len(snap.Notifications) != 1 || snap.Notifications[0].API != "python.venv" {
		t.Fatalf("params = %+v, want %+v", snap, want)
	}

	select {
	case extra := <-events:
		t.Fatalf("unexpected broadcast to conn %d", extra.connID)
	default:
	}
}

func TestInitializeRegistersNotificationConn(t *testing.T) {
	notificationTestState(t)

	const connID = uint64(9201)
	var pushed []notify.Snapshot
	call := func(method string, params any, _ *string) error {
		if method != notificationUpdateMethod {
			t.Fatalf("method = %q, want %q", method, notificationUpdateMethod)
		}
		snap, ok := params.(notify.Snapshot)
		if !ok {
			t.Fatalf("params type = %T, want notify.Snapshot", params)
		}
		pushed = append(pushed, snap)
		return nil
	}

	resp, err := Initialize(InitializeRequest{
		ProtocolVersion: protoVersion,
		Capabilities:    u.H{notificationCapability: u.H{}},
	}, call, connID)
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if _, ok := resp.Capabilities[notificationCapability]; !ok {
		t.Fatal("server capabilities must advertise alk.cxykevin.top/notification")
	}

	notifyConnLock.Lock()
	_, registered := notifyConnCallMap[connID]
	notifyConnLock.Unlock()
	if !registered {
		t.Fatal("initialize must register the connection-level notification callback")
	}

	// 建连时补推一次快照（即使为空）。
	if len(pushed) != 1 {
		t.Fatalf("pushed %d snapshots on initialize, want 1", len(pushed))
	}
	if len(pushed[0].Notifications) != 0 {
		t.Fatalf("initial snapshot = %+v, want empty", pushed[0])
	}

	// 关闭连接后回调必须清理。
	if _, err := Close(nil, nil, connID); err != nil {
		t.Fatalf("Close: %v", err)
	}
	notifyConnLock.Lock()
	_, registered = notifyConnCallMap[connID]
	notifyConnLock.Unlock()
	if registered {
		t.Fatal("close must unregister the connection-level notification callback")
	}
}

func TestInitializeWithoutCapabilityDoesNotPush(t *testing.T) {
	notificationTestState(t)

	const connID = uint64(9301)
	pushed := 0
	call := func(string, any, *string) error {
		pushed++
		return nil
	}

	if _, err := Initialize(InitializeRequest{
		ProtocolVersion: protoVersion,
		Capabilities:    u.H{},
	}, call, connID); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	if pushed != 0 {
		t.Fatalf("pushed %d snapshots without capability, want 0", pushed)
	}
	notifyConnLock.Lock()
	_, registered := notifyConnCallMap[connID]
	notifyConnLock.Unlock()
	if !registered {
		t.Fatal("initialize must register the callback even without the notification capability")
	}
}

func TestInitializeRejectsWrongProtocolVersion(t *testing.T) {
	notificationTestState(t)

	const connID = uint64(9401)
	if _, err := Initialize(InitializeRequest{
		ProtocolVersion: protoVersion + 1,
		Capabilities:    u.H{notificationCapability: u.H{}},
	}, func(string, any, *string) error { return nil }, connID); err == nil {
		t.Fatal("wrong protocol version must be rejected")
	}

	notifyConnLock.Lock()
	_, registered := notifyConnCallMap[connID]
	notifyConnLock.Unlock()
	if registered {
		t.Fatal("rejected initialize must not register the callback")
	}
}
