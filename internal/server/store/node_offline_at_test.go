package store

import (
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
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

// UpdateNodeStatusAt stamps last_seen_at with the report's receipt time rather
// than commit-time wall clock, and never rolls back an already-newer
// last_seen_at (from a newer heartbeat or a re-registration on another member).
//
//	go test ./internal/server/store -count=1 -run '^TestUpdateNodeStatusAtStampsReceiptTimeAndNeverRollsBackLastSeen$'
func TestUpdateNodeStatusAtStampsReceiptTimeAndNeverRollsBackLastSeen(t *testing.T) {
	st, err := Open(memdb.DSN(t, "node_status_at"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.RegisterNode("n1", HashToken("n1"), "n1"); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	east := time.FixedZone("UTC+08", 8*60*60)
	if err := st.SetNodeStateAt("n1", NodeStateOnline, t0.In(east)); err != nil {
		t.Fatal(err)
	}
	n, err := st.NodeByUUID("n1")
	if err != nil {
		t.Fatal(err)
	}
	if n.LastSeenAt == nil || !n.LastSeenAt.Equal(t0) {
		t.Fatalf("SetNodeStateAt non-UTC last_seen_at = %v, want %v", n.LastSeenAt, t0)
	}
	t1 := t0.Add(time.Second)
	probeFailed := false
	if err := st.UpdateNodeStatusAt("n1", proto.NodeStatus{
		Sys:           proto.SysInfo{Hostname: "h1"},
		GPUProbeOK:    &probeFailed,
		GPUProbeError: "nvidia-smi timeout",
		PathUsage:     []proto.PathUsage{{Kind: proto.PathKindStorage, Path: "/models", TotalBytes: 100, AvailableBytes: 50}},
	}, t1.In(east)); err != nil {
		t.Fatal(err)
	}
	n, err = st.NodeByUUID("n1")
	if err != nil {
		t.Fatal(err)
	}
	if n.LastSeenAt == nil || !n.LastSeenAt.Equal(t1) {
		t.Fatalf("last_seen_at = %v, want %v", n.LastSeenAt, t1)
	}
	if n.PathUsageObservedAt == nil || !n.PathUsageObservedAt.Equal(t1) {
		t.Fatalf("path_usage_observed_at = %v, want %v", n.PathUsageObservedAt, t1)
	}
	if n.GPUProbeFailedAt == nil || !n.GPUProbeFailedAt.Equal(t1) {
		t.Fatalf("gpu_probe_failed_at = %v, want %v", n.GPUProbeFailedAt, t1)
	}

	// A newer heartbeat/re-registration must not be rolled back by an older
	// status report, while path_usage_observed_at still records observedAt.
	t2 := t1.Add(5 * time.Second)
	if err := st.TouchNodesAt(map[string]time.Time{"n1": t2}); err != nil {
		t.Fatal(err)
	}
	tOlder := t1.Add(500 * time.Millisecond)
	if err := st.UpdateNodeStatusAt("n1", proto.NodeStatus{
		Sys:       proto.SysInfo{Hostname: "h2"},
		PathUsage: []proto.PathUsage{{Kind: proto.PathKindStorage, Path: "/models", TotalBytes: 100, AvailableBytes: 40}},
	}, tOlder); err != nil {
		t.Fatal(err)
	}
	n, err = st.NodeByUUID("n1")
	if err != nil {
		t.Fatal(err)
	}
	if n.Hostname != "h2" || n.LastSeenAt == nil || !n.LastSeenAt.Equal(t2) {
		t.Fatalf("node = hostname %q last_seen_at %v, want h2 at %v", n.Hostname, n.LastSeenAt, t2)
	}
	if n.PathUsageObservedAt == nil || !n.PathUsageObservedAt.Equal(tOlder) {
		t.Fatalf("path_usage_observed_at = %v, want %v (not clamped last_seen_at)", n.PathUsageObservedAt, tOlder)
	}

	// Zero timestamps fall back to current wall clock.
	beforeZero := time.Now().UTC().Add(-time.Second)
	if err := st.SetNodeStateAt("n1", NodeStateOnline, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateNodeStatusAt("n1", proto.NodeStatus{Sys: proto.SysInfo{Hostname: "h3"}}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	n, err = st.NodeByUUID("n1")
	if err != nil {
		t.Fatal(err)
	}
	if n.Hostname != "h3" || n.LastSeenAt == nil || n.LastSeenAt.Before(beforeZero) {
		t.Fatalf("zero fallback: hostname=%q last_seen_at=%v, want >= %v", n.Hostname, n.LastSeenAt, beforeZero)
	}

	// Zero timestamp in TouchNodesAt and TouchNode uses the database UTC clock
	// (GWKS-747).
	if err := st.TouchNodesAt(map[string]time.Time{"n1": t0}); err != nil {
		t.Fatal(err)
	}
	beforeTouch := time.Now().UTC().Add(-time.Second)
	if err := st.TouchNodesAt(map[string]time.Time{"n1": {}}); err != nil {
		t.Fatal(err)
	}
	n, err = st.NodeByUUID("n1")
	if err != nil {
		t.Fatal(err)
	}
	if n.LastSeenAt == nil || n.LastSeenAt.Before(beforeTouch) || n.LastSeenAt.Location() != time.UTC {
		t.Fatalf("TouchNodesAt zero timestamp = %v, want UTC >= %v", n.LastSeenAt, beforeTouch)
	}
}
