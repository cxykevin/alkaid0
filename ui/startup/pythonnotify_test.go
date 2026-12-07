package startup

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cxykevin/alkaid0/notify"
)

func TestMarkPythonInitStarted(t *testing.T) {
	store := notify.NewStore()
	markPythonInitStarted(store)

	snap := store.List()
	if snap.Revision != 1 || len(snap.Notifications) != 1 {
		t.Fatalf("snapshot = %+v, want revision 1 / 1 notification", snap)
	}
	n := snap.Notifications[0]
	if n.API != pythonNotifyAPI || n.Status != notify.StatusPending || n.Message == "" {
		t.Fatalf("unexpected notification: %+v", n)
	}
	if n.CreatedAt.IsZero() || n.UpdatedAt.IsZero() {
		t.Fatalf("timestamps must be set: %+v", n)
	}

	// nil store 是安全空操作。
	markPythonInitStarted(nil)
}

func TestWatchPythonInitClearsOnReady(t *testing.T) {
	store := notify.NewStore()
	markPythonInitStarted(store)

	var ready atomic.Bool
	done := make(chan struct{})
	go func() {
		watchPythonInit(store, ready.Load, func() error { return nil }, time.Millisecond)
		close(done)
	}()

	// 初始化中：通知保持 pending。
	time.Sleep(20 * time.Millisecond)
	snap := store.List()
	if len(snap.Notifications) != 1 || snap.Notifications[0].Status != notify.StatusPending {
		t.Fatalf("while initializing = %+v, want one pending notification", snap)
	}

	// 初始化成功：通知被清除（没有消息就是好消息）。
	ready.Store(true)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not finish after ready")
	}
	if snap := store.List(); len(snap.Notifications) != 0 {
		t.Fatalf("after ready = %+v, want no notifications", snap)
	}
}

func TestWatchPythonInitReportsError(t *testing.T) {
	store := notify.NewStore()
	markPythonInitStarted(store)

	initErr := errors.New("pip install failed: connection reset")
	done := make(chan struct{})
	go func() {
		watchPythonInit(store, func() bool { return false }, func() error { return initErr }, time.Millisecond)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not finish after init error")
	}

	snap := store.List()
	if len(snap.Notifications) != 1 {
		t.Fatalf("after error = %+v, want one notification", snap)
	}
	n := snap.Notifications[0]
	if n.API != pythonNotifyAPI || n.Status != notify.StatusError {
		t.Fatalf("unexpected error notification: %+v", n)
	}
	if n.Detail != initErr.Error() {
		t.Fatalf("detail = %q, want %q", n.Detail, initErr.Error())
	}
	if n.Message == "" {
		t.Fatal("error notification must carry a human-readable message")
	}
}

func TestWatchPythonInitNoopOnNil(t *testing.T) {
	// 参数缺失时应立即返回，不 panic。
	watchPythonInit(nil, nil, nil, time.Millisecond)
	watchPythonInit(notify.NewStore(), nil, nil, time.Millisecond)
}
