package notify

import (
	"testing"
	"time"
)

func TestSetListClear(t *testing.T) {
	store := NewStore()

	if snap := store.List(); snap.Revision != 0 || len(snap.Notifications) != 0 {
		t.Fatalf("empty store = %+v, want revision 0 / no notifications", snap)
	}

	if err := store.Set(Notification{API: "python.venv", Status: StatusPending, MessageID: "python.venv.initializing", Message: "initializing"}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	snap := store.List()
	if snap.Revision != 1 || len(snap.Notifications) != 1 {
		t.Fatalf("after Set = %+v, want revision 1 / 1 notification", snap)
	}
	first := snap.Notifications[0]
	if first.API != "python.venv" || first.Status != StatusPending || first.MessageID != "python.venv.initializing" ||
		first.CreatedAt.IsZero() || first.UpdatedAt.IsZero() {
		t.Fatalf("unexpected notification: %+v", first)
	}

	// 同一 api 更新：保留 CreatedAt，刷新 UpdatedAt，版本递增。
	if err := store.Set(Notification{API: "python.venv", Status: StatusError, MessageID: "python.venv.failed", Message: "failed", Detail: "boom"}); err != nil {
		t.Fatalf("Set update: %v", err)
	}
	snap = store.List()
	if snap.Revision != 2 || len(snap.Notifications) != 1 {
		t.Fatalf("after update = %+v, want revision 2 / 1 notification", snap)
	}
	updated := snap.Notifications[0]
	if !updated.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("CreatedAt changed on update: %v != %v", updated.CreatedAt, first.CreatedAt)
	}
	if updated.UpdatedAt.Before(updated.CreatedAt) {
		t.Fatalf("UpdatedAt %v before CreatedAt %v", updated.UpdatedAt, updated.CreatedAt)
	}
	if updated.Status != StatusError || updated.Detail != "boom" {
		t.Fatalf("update not applied: %+v", updated)
	}

	// Clear 后列表为空，版本递增。
	store.Clear("python.venv")
	snap = store.List()
	if snap.Revision != 3 || len(snap.Notifications) != 0 {
		t.Fatalf("after Clear = %+v, want revision 3 / no notifications", snap)
	}

	// 清除不存在的 api 不应递增版本。
	store.Clear("python.venv")
	if got := store.Revision(); got != 3 {
		t.Fatalf("Clear missing api bumped revision to %d, want 3", got)
	}
}

func TestSetValidation(t *testing.T) {
	store := NewStore()

	if err := store.Set(Notification{API: "  ", Status: StatusPending}); err == nil {
		t.Fatal("empty api must be rejected")
	}
	if err := store.Set(Notification{API: "x", Status: Status("bogus")}); err == nil {
		t.Fatal("invalid status must be rejected")
	}
	// 文案必须是英文兜底 + 稳定 messageId：任一缺失都拒绝。
	if err := store.Set(Notification{API: "x", Status: StatusPending, Message: "m"}); err == nil {
		t.Fatal("empty messageId must be rejected")
	}
	if err := store.Set(Notification{API: "x", Status: StatusPending, MessageID: "x.m"}); err == nil {
		t.Fatal("empty message must be rejected")
	}
	if snap := store.List(); len(snap.Notifications) != 0 {
		t.Fatalf("rejected Set must not store anything: %+v", snap)
	}

	// 空状态默认 pending。
	if err := store.Set(Notification{API: "x", MessageID: "x.m", Message: "m"}); err != nil {
		t.Fatalf("Set with empty status: %v", err)
	}
	if got := store.List().Notifications[0].Status; got != StatusPending {
		t.Fatalf("empty status = %q, want %q", got, StatusPending)
	}
}

func TestSnapshotSortedAndIsolated(t *testing.T) {
	store := NewStore()
	for _, api := range []string{"zeta", "alpha", "middle"} {
		if err := store.Set(Notification{API: api, Status: StatusWarning, MessageID: api + ".m", Message: api}); err != nil {
			t.Fatalf("Set %s: %v", api, err)
		}
	}

	snap := store.List()
	got := []string{snap.Notifications[0].API, snap.Notifications[1].API, snap.Notifications[2].API}
	want := []string{"alpha", "middle", "zeta"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sorted APIs = %v, want %v", got, want)
		}
	}

	// 修改返回的快照不应影响存储。
	snap.Notifications[0].Message = "mutated"
	if again := store.List(); again.Notifications[0].Message != "alpha" {
		t.Fatalf("snapshot mutation leaked into store: %+v", again.Notifications[0])
	}
}

func TestSubscribeFanout(t *testing.T) {
	store := NewStore()
	events := make(chan Snapshot, 8)
	cancel := store.Subscribe(func(snap Snapshot) { events <- snap })

	if err := store.Set(Notification{API: "a", Status: StatusPending, MessageID: "a.m", Message: "a"}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	select {
	case snap := <-events:
		if snap.Revision != 1 || len(snap.Notifications) != 1 || snap.Notifications[0].API != "a" {
			t.Fatalf("event = %+v", snap)
		}
	case <-time.After(time.Second):
		t.Fatal("subscriber did not receive Set event")
	}

	store.Clear("a")
	select {
	case snap := <-events:
		if snap.Revision != 2 || len(snap.Notifications) != 0 {
			t.Fatalf("clear event = %+v", snap)
		}
	case <-time.After(time.Second):
		t.Fatal("subscriber did not receive Clear event")
	}

	// 取消订阅后不再收到事件。
	cancel()
	if err := store.Set(Notification{API: "b", Status: StatusPending, MessageID: "b.m", Message: "b"}); err != nil {
		t.Fatalf("Set after cancel: %v", err)
	}
	select {
	case snap := <-events:
		t.Fatalf("cancelled subscriber received %+v", snap)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestClearAll(t *testing.T) {
	store := NewStore()
	_ = store.Set(Notification{API: "a", Status: StatusPending, MessageID: "a.m", Message: "a"})
	_ = store.Set(Notification{API: "b", Status: StatusError, MessageID: "b.m", Message: "b"})
	rev := store.Revision()

	store.ClearAll()
	snap := store.List()
	if len(snap.Notifications) != 0 || snap.Revision != rev+1 {
		t.Fatalf("ClearAll = %+v, want empty with revision %d", snap, rev+1)
	}

	// 空 store 上 ClearAll 不递增版本。
	store.ClearAll()
	if got := store.Revision(); got != rev+1 {
		t.Fatalf("ClearAll on empty store bumped revision to %d", got)
	}
}
