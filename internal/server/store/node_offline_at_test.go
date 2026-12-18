package store

import (
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// SetNodesOfflineAt writes each node offline with the last-seen time it was
// given (its session's end), in one transaction, and publishes each node's
// change after the commit as SetNodeState does; nodes not named keep their
// row (ADR 0110 decision 12.5).
//
//	go test ./internal/server/store -count=1 -run '^TestSetNodesOfflineAtWritesEachNodesEndTime$'
func TestSetNodesOfflineAtWritesEachNodesEndTime(t *testing.T) {
	st, err := Open(memdb.DSN(t, "node_offline_at"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, uuid := range []string{"a", "b", "kept"} {
		if _, err := st.RegisterNode(uuid, HashToken(uuid), uuid); err != nil {
			t.Fatal(err)
		}
		if err := st.SetNodeState(uuid, NodeStateOnline); err != nil {
			t.Fatal(err)
		}
	}
	endA := time.Date(2026, 12, 5, 12, 0, 1, 0, time.FixedZone("UTC+08", 8*60*60))
	endB := time.Date(2026, 12, 5, 4, 0, 2, 0, time.UTC)
	if err := st.TouchNodesAt(map[string]time.Time{"a": endA.Add(-time.Second), "b": endB}); err != nil {
		t.Fatal(err)
	}
	kept, err := st.NodeByUUID("kept")
	if err != nil {
		t.Fatal(err)
	}
	events := st.Bus.Subscribe(16, "node")
	defer events.Close()
	written, err := st.SetNodesOfflineAt(map[string]time.Time{"a": endA, "b": endB, "missing": endB})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(written)
	if !slices.Equal(written, []string{"a", "b"}) {
		t.Fatalf("written = %v, want [a b]", written)
	}
	for uuid, want := range map[string]time.Time{"a": endA, "b": endB} {
		n, err := st.NodeByUUID(uuid)
		if err != nil {
			t.Fatal(err)
		}
		if n.State != NodeStateOffline || n.LastSeenAt == nil || !n.LastSeenAt.Equal(want) {
			t.Fatalf("node %s: state %s, last seen %v; want offline at %v", uuid, n.State, n.LastSeenAt, want)
		}
	}
	if n, err := st.NodeByUUID("kept"); err != nil || n.State != NodeStateOnline || !n.LastSeenAt.Equal(*kept.LastSeenAt) {
		t.Fatalf("a node not named was changed: %+v, %v", n, err)
	}
	seen := map[string]string{}
	for seen["a"] == "" || seen["b"] == "" {
		select {
		case ev := <-events.C():
			seen[ev.Key] = ev.Reason
		case <-time.After(time.Second):
			t.Fatalf("node events after the write: %v; want a and b", seen)
		}
	}
	for _, uuid := range []string{"a", "b"} {
		if seen[uuid] != "state:"+NodeStateOffline {
			t.Fatalf("node %s published %q", uuid, seen[uuid])
		}
	}
	if written, err := st.SetNodesOfflineAt(nil); err != nil || len(written) != 0 {
		t.Fatalf("an empty batch: written=%v err=%v", written, err)
	}
}

// SetNodesOfflineAt refuses to overwrite a node whose stored last_seen_at is
// strictly newer than the end time given, across mixed timezones and
// sub-second precision, and emits no offline event for skipped nodes, while
// still marking nodes offline when last_seen_at <= endedAt or NULL (ADR 0110
// decision 12.6, GWKS-1012).
//
//	go test ./internal/server/store -count=1 -run '^TestSetNodesOfflineAtRefusesToOverwriteNewerLastSeen$'
func TestSetNodesOfflineAtRefusesToOverwriteNewerLastSeen(t *testing.T) {
	st, err := Open(memdb.DSN(t, "node_offline_at_cond"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	verifySetNodesOfflineAtConditional(t, st)
}

func verifySetNodesOfflineAtConditional(t *testing.T, st *Store) {
	t.Helper()
	east := time.FixedZone("UTC+08", 8*60*60)
	west := time.FixedZone("UTC-05", -5*60*60)
	base := time.Date(2026, 12, 10, 4, 0, 0, 100_000_000, time.UTC)

	for _, uuid := range []string{"newer", "subsecond-newer", "equal", "older", "never-seen"} {
		if _, err := st.RegisterNode(uuid, HashToken(uuid), uuid); err != nil {
			t.Fatal(err)
		}
		if err := st.SetNodeState(uuid, NodeStateOnline); err != nil {
			t.Fatal(err)
		}
	}

	newerSeen := base.Add(10 * time.Second).In(east)
	subsecondNewerSeen := base.Add(400 * time.Millisecond).In(west)
	equalSeen := base.In(east)
	olderSeen := base.Add(-5 * time.Second).In(west)
	if err := st.TouchNodesAt(map[string]time.Time{
		"newer":           newerSeen,
		"subsecond-newer": subsecondNewerSeen,
		"equal":           equalSeen,
		"older":           olderSeen,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&Node{}).Where("uuid = ?", "never-seen").Update("last_seen_at", nil).Error; err != nil {
		t.Fatal(err)
	}

	events := st.Bus.Subscribe(32, "node")
	defer events.Close()

	written, err := st.SetNodesOfflineAt(map[string]time.Time{
		"newer":           base,
		"subsecond-newer": base,
		"equal":           base,
		"older":           base,
		"never-seen":      base,
		"missing":         base,
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(written)
	if !slices.Equal(written, []string{"equal", "never-seen", "older"}) {
		t.Fatalf("written = %v, want [equal never-seen older]", written)
	}
	const mark = "__offline_at_cond_mark__"
	st.Bus.Publish(bus.Event{Topic: "node", Key: mark, Reason: "done"})

	// Nodes with newer last_seen_at stay online with their newer timestamp.
	for uuid, wantSeen := range map[string]time.Time{
		"newer":           newerSeen,
		"subsecond-newer": subsecondNewerSeen,
	} {
		n, err := st.NodeByUUID(uuid)
		if err != nil {
			t.Fatal(err)
		}
		if n.State != NodeStateOnline || n.LastSeenAt == nil || !n.LastSeenAt.Equal(wantSeen) {
			t.Fatalf("node %s: state=%s last_seen_at=%v; want online at %v", uuid, n.State, n.LastSeenAt, wantSeen)
		}
	}

	// Nodes with last_seen_at <= endedAt or NULL are written offline at endedAt.
	for _, uuid := range []string{"equal", "older", "never-seen"} {
		n, err := st.NodeByUUID(uuid)
		if err != nil {
			t.Fatal(err)
		}
		if n.State != NodeStateOffline || n.LastSeenAt == nil || !n.LastSeenAt.Equal(base) {
			t.Fatalf("node %s: state=%s last_seen_at=%v; want offline at %v", uuid, n.State, n.LastSeenAt, base)
		}
	}

	// Only updated nodes emit a state:offline event; skipped and missing nodes emit none.
	published := map[string]string{}
	for done := false; !done; {
		select {
		case ev := <-events.C():
			if ev.Key == mark {
				done = true
				continue
			}
			published[ev.Key] = ev.Reason
		case <-time.After(time.Second):
			t.Fatalf("node events did not drain; saw %v", published)
		}
	}
	if n := events.CoalescedCount(); n != 0 {
		t.Fatalf("%d node events were coalesced", n)
	}
	for _, uuid := range []string{"equal", "older", "never-seen"} {
		if published[uuid] != "state:"+NodeStateOffline {
			t.Fatalf("node %s published %q, want state:offline", uuid, published[uuid])
		}
	}
	for _, skipped := range []string{"newer", "subsecond-newer", "missing"} {
		if reason, ok := published[skipped]; ok {
			t.Fatalf("skipped/missing node %s published unexpected event %q", skipped, reason)
		}
	}
}
