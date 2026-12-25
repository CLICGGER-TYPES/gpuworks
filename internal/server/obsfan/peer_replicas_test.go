package obsfan

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/logstore"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/obsreplica"
	"gpuworks.ai/gpuworks/internal/server/tenantscope"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
	"gpuworks.ai/gpuworks/internal/server/uxstore"
)

// TestPeerShadowReplicaFallbackZeroDoubleCountAndDepartedMember verifies ADR
// 0155 decision 2 across a 3-member ring (1->2, 2->3, 3->1):
//   - When all 3 members are online, member 1 sees exact totals with ZERO
//     double-counting (live primaries only).
//   - When member 2 goes offline, member 1 (which does NOT hold member 2's
//     replica locally!) transparently falls back to member 3's shadow replica
//     for metrics, logs, ContextLogs, and UX queries with Partial == false.
//   - When member 2 permanently departs membership ([1, 3]), member 1 still
//     serves member 2's full history via member 3's shadow replica until
//     retention expires and GCs it.
func TestPeerShadowReplicaFallbackZeroDoubleCountAndDepartedMember(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Minute)
	baseMS := now.Add(-48 * time.Hour).UnixMilli()

	type memberNode struct {
		dir     string
		metrics tsdb.Store
		logs    logstore.Store
		ux      *uxstore.Store
		pool    *obsreplica.Pool
		reader  *Reader
	}

	var mu sync.Mutex
	activeMembers := []uint64{1, 2, 3}
	down := map[uint64]bool{}
	nodes := map[uint64]*memberNode{}
	invRPCs := map[uint64]int{}
	scope := func(uint) (tenantscope.Deployments, tenantscope.Keys, error) {
		return tenantscope.NewDeployments([]uint{10}), tenantscope.NewKeys(nil, false), nil
	}

	for _, id := range []uint64{1, 2, 3} {
		dir := t.TempDir()
		m, err := tsdb.OpenSQLite(filepath.Join(dir, "metrics.db"))
		if err != nil {
			t.Fatal(err)
		}
		l, err := logstore.OpenSQLite(filepath.Join(dir, "logs.db"))
		if err != nil {
			t.Fatal(err)
		}
		u, err := uxstore.Open(filepath.Join(dir, "ux.db"), uxstore.Options{Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		pool := obsreplica.NewPool(dir)
		t.Cleanup(func() {
			_ = pool.Close()
			_ = m.Close()
			_ = l.Close()
			_ = u.Close()
		})
		selfID := id
		n := &memberNode{dir: dir, metrics: m, logs: l, ux: u, pool: pool}
		n.reader = &Reader{
			Metrics:  m,
			Logs:     l,
			Requests: u,
			Scope:    scope,
			Replicas: pool,
			Members: func(context.Context) ([]memberdata.Member, error) {
				mu.Lock()
				ids := append([]uint64(nil), activeMembers...)
				mu.Unlock()
				out := make([]memberdata.Member, 0, len(ids))
				for _, mid := range ids {
					out = append(out, memberdata.Member{ID: mid, Name: memberdata.MemberName(mid, ""), Self: mid == selfID})
				}
				return out, nil
			},
			Ask: func(callCtx context.Context, peer memberdata.Member, module string, question []byte) ([]byte, error) {
				mu.Lock()
				if module == ReplicaInventoryModule {
					invRPCs[peer.ID]++
				}
				isDown := down[peer.ID]
				target := nodes[peer.ID]
				mu.Unlock()
				if isDown || target == nil {
					return nil, errors.New("peer unreachable")
				}
				return target.reader.Answer(callCtx, module, question, memberdata.AnswerLimit)
			},
		}
		nodes[id] = n
	}

	// Write distinct data on members 1, 2, and 3.
	for _, id := range []uint64{1, 2, 3} {
		n := nodes[id]
		ts := baseMS - int64(3-id)*60_000
		if err := n.metrics.WriteBatch([]tsdb.Sample{{
			Metric: "gpu_util",
			Labels: map[string]string{"node": fmt.Sprintf("node-%d", id), "gpu": "0"},
			Value:  float64(id * 30),
			TimeMS: ts,
		}}); err != nil {
			t.Fatal(err)
		}
		if err := n.logs.Append([]logstore.Entry{
			{Instance: fmt.Sprintf("inst-%d", id), Node: fmt.Sprintf("node-%d", id), Level: logstore.LevelInfo, Source: logstore.SourceInstance, TimeMS: ts - 1000, Line: fmt.Sprintf("before-m%d", id)},
			{Instance: fmt.Sprintf("inst-%d", id), Node: fmt.Sprintf("node-%d", id), Level: logstore.LevelError, Source: logstore.SourceInstance, TimeMS: ts, Line: fmt.Sprintf("needle-m%d", id)},
			{Instance: fmt.Sprintf("inst-%d", id), Node: fmt.Sprintf("node-%d", id), Level: logstore.LevelInfo, Source: logstore.SourceInstance, TimeMS: ts + 1000, Line: fmt.Sprintf("after-m%d", id)},
		}); err != nil {
			t.Fatal(err)
		}
		n.ux.Observe(uxrecord.Request{ID: fmt.Sprintf("req-m%d", id), DeploymentID: 10, ReceivedMS: ts, Status: 200, EndMS: 100, Usage: true, PromptTokens: 10, CompletionTokens: 10, Weight: 1})
		if err := n.ux.Sync(); err != nil {
			t.Fatal(err)
		}
	}

	// Replicate ring: 1->2, 2->3, 3->1 (so member 3 holds member 2's replica, NOT member 1!).
	ring := [][2]uint64{{1, 2}, {2, 3}, {3, 1}}
	for _, pair := range ring {
		src, dst := nodes[pair[0]], nodes[pair[1]]
		mb, err := tsdb.ExportAfter(ctx, src.metrics, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		if err := dst.pool.ApplyMetricsBatch(ctx, pair[0], mb); err != nil {
			t.Fatal(err)
		}
		lb, err := logstore.ExportAfter(ctx, src.logs, nil, 100)
		if err != nil {
			t.Fatal(err)
		}
		if err := dst.pool.ApplyLogsBatch(ctx, pair[0], lb); err != nil {
			t.Fatal(err)
		}
		ub, err := src.ux.ExportAfter(ctx, nil, 100)
		if err != nil {
			t.Fatal(err)
		}
		if err := dst.pool.ApplyUXBatch(ctx, pair[0], ub); err != nil {
			t.Fatal(err)
		}
	}

	assertFullHistory := func(phase string, r *Reader) {
		t.Helper()
		mRes, err := r.QueryRange(ctx, "gpu_util", nil, baseMS-10*60_000, baseMS+60_000, 60_000)
		if err != nil || mRes.Partial || len(mRes.Series) != 3 {
			t.Fatalf("%s: QueryRange = %d series partial=%v unavail=%v err=%v; want 3, false", phase, len(mRes.Series), mRes.Partial, mRes.Unavailable, err)
		}
		lRes, err := r.SearchLogs(ctx, logstore.Filter{Query: "needle", WithTotal: true, Limit: 20}, "")
		if err != nil || lRes.Partial || len(lRes.Entries) != 3 || lRes.Total != 3 {
			t.Fatalf("%s: SearchLogs = %d entries total=%d partial=%v unavail=%v err=%v; want 3, 3, false", phase, len(lRes.Entries), lRes.Total, lRes.Partial, lRes.Unavailable, err)
		}
		hRes, err := r.HistogramLogs(ctx, logstore.Filter{}, 60_000)
		if err != nil || hRes.Partial {
			t.Fatalf("%s: HistogramLogs partial=%v err=%v", phase, hRes.Partial, err)
		}
		var histTotal int64
		for _, b := range hRes.Buckets {
			for _, c := range b.Counts {
				histTotal += c
			}
		}
		if histTotal != 9 {
			t.Fatalf("%s: HistogramLogs total = %d, want 9 (zero double-counting)", phase, histTotal)
		}
		// Find member-2's needle log and verify ContextLogs resolves its 3-line window!
		var m2Anchor *Entry
		for i := range lRes.Entries {
			if lRes.Entries[i].Line == "needle-m2" {
				m2Anchor = &lRes.Entries[i]
				break
			}
		}
		if m2Anchor == nil {
			t.Fatalf("%s: missing needle-m2 entry", phase)
		}
		wRes, err := r.ContextLogs(ctx, m2Anchor.Member, LogAnchor{
			Instance: m2Anchor.Instance, Node: m2Anchor.Node, TS: m2Anchor.TimeMS, ID: m2Anchor.ID, Before: 1, After: 1,
		})
		if err != nil || wRes.Partial || len(wRes.Entries) != 3 || wRes.MatchIndex != 1 {
			t.Fatalf("%s: ContextLogs(m2) = len=%d match=%d partial=%v err=%v; want 3, 1, false", phase, len(wRes.Entries), wRes.MatchIndex, wRes.Partial, err)
		}
		covRes, err := r.RequestCoverage(ctx, 10, 0, baseMS+60_000)
		if err != nil || covRes.Partial || covRes.Stats.Total != 3 {
			t.Fatalf("%s: RequestCoverage = %+v, %v; want Total=3, Partial=false", phase, covRes, err)
		}
		pageRes, err := r.RequestPage(ctx, uxstore.RequestQuery{DeploymentID: 10, Limit: 10}, "")
		if err != nil || pageRes.Partial || len(pageRes.Requests) != 3 {
			t.Fatalf("%s: RequestPage = %d partial=%v err=%v; want 3, false", phase, len(pageRes.Requests), pageRes.Partial, err)
		}
	}

	// 1. All 3 online: query via member 1 -> exact counts, ZERO double-counting,
	// AND ZERO member_obs_replicas RPCs on the healthy hot path!
	assertFullHistory("all-online", nodes[1].reader)
	mu.Lock()
	totalInvOnline := 0
	for _, n := range invRPCs {
		totalInvOnline += n
	}
	mu.Unlock()
	if totalInvOnline != 0 {
		t.Fatalf("healthy hot path issued %d member_obs_replicas RPCs, want 0", totalInvOnline)
	}

	// 2. Member 2 offline (still in membership [1, 2, 3]): member 1 has NO local
	// replica of member 2, so it lazily asks surviving peers (excluding down
	// member 2!) and transparently falls back to member 3!
	mu.Lock()
	down[2] = true
	mu.Unlock()
	assertFullHistory("member2-offline", nodes[1].reader)
	mu.Lock()
	askedDownMember2 := invRPCs[2]
	mu.Unlock()
	if askedDownMember2 != 0 {
		t.Fatalf("fallback inventory fan-out queried failed member 2 (%d RPCs), want 0", askedDownMember2)
	}

	// 3. Member 2 permanently departed (membership is now [1, 3]): member 1
	// discovers departed origin 2 on member 3 and still serves all history
	// even AFTER the peer-inventory TTL expires!
	nodes[1].reader.invTTLOverride = 25 * time.Millisecond
	mu.Lock()
	activeMembers = []uint64{1, 3}
	mu.Unlock()
	assertFullHistory("member2-departed", nodes[1].reader)
	time.Sleep(40 * time.Millisecond)
	assertFullHistory("member2-departed-past-ttl", nodes[1].reader)

	// 4. Retention expires departed origin 2 on member 3 -> GC removes it cleanly,
	// and once refreshed past TTL, invHasPeerDeparted flips back to false so
	// subsequent healthy reads return to 0 member_obs_replicas RPCs!
	if err := nodes[3].pool.Retain(ctx, obsreplica.RetentionPolicy{
		MetricsCutoffMS: baseMS + 10*60_000,
		LogsCutoffMS:    baseMS + 10*60_000,
		RequestMaxAge:   time.Hour,
		RequestMaxBytes: 1 << 30,
	}); err != nil {
		t.Fatal(err)
	}
	if left := nodes[3].pool.Inventory(); len(left) != 0 {
		t.Fatalf("member 3 inventory after full retention GC = %+v, want empty", left)
	}
	time.Sleep(40 * time.Millisecond)
	mAfterGC, err := nodes[1].reader.QueryRange(ctx, "gpu_util", nil, baseMS-10*60_000, baseMS+60_000, 60_000)
	if err != nil || mAfterGC.Partial || len(mAfterGC.Series) != 2 {
		t.Fatalf("after GC QueryRange = %d series partial=%v err=%v; want 2", len(mAfterGC.Series), mAfterGC.Partial, err)
	}
	mu.Lock()
	rpcAfterGC := invRPCs[3]
	mu.Unlock()
	time.Sleep(40 * time.Millisecond)
	if _, err := nodes[1].reader.QueryRange(ctx, "gpu_util", nil, baseMS-10*60_000, baseMS+60_000, 60_000); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	rpcSteadyAgain := invRPCs[3]
	mu.Unlock()
	if rpcSteadyAgain != rpcAfterGC {
		t.Fatalf("healthy steady-state after GC issued %d extra member_obs_replicas RPCs, want 0", rpcSteadyAgain-rpcAfterGC)
	}
}

// TestRapidFailoverToSecondPeerBypassesSkippedPeerCache verifies Minor 3:
// when peer 2 fails (populating cache with invSkippedPeer=2), and peer 2
// recovers while peer 3 fails within TTL, member 1 bypasses the stale
// skipped-peer cache and asks peer 2 for peer 3's replica.
func TestRapidFailoverToSecondPeerBypassesSkippedPeerCache(t *testing.T) {
	ctx := context.Background()
	nowMS := time.Now().UTC().Truncate(time.Minute).UnixMilli()

	type node struct {
		metrics tsdb.Store
		pool    *obsreplica.Pool
		reader  *Reader
	}
	var mu sync.Mutex
	down := map[uint64]bool{}
	nodes := map[uint64]*node{}

	for _, id := range []uint64{1, 2, 3} {
		dir := t.TempDir()
		m, err := tsdb.OpenSQLite(filepath.Join(dir, "metrics.db"))
		if err != nil {
			t.Fatal(err)
		}
		pool := obsreplica.NewPool(dir)
		t.Cleanup(func() {
			_ = pool.Close()
			_ = m.Close()
		})
		self := id
		n := &node{metrics: m, pool: pool}
		n.reader = &Reader{
			Metrics:        m,
			Replicas:       pool,
			invTTLOverride: 10 * time.Second,
			Members: func(context.Context) ([]memberdata.Member, error) {
				return []memberdata.Member{
					{ID: 1, Name: "member-1", Self: self == 1},
					{ID: 2, Name: "member-2", Self: self == 2},
					{ID: 3, Name: "member-3", Self: self == 3},
				}, nil
			},
			Ask: func(callCtx context.Context, peer memberdata.Member, module string, question []byte) ([]byte, error) {
				mu.Lock()
				isDown := down[peer.ID]
				target := nodes[peer.ID]
				mu.Unlock()
				if isDown {
					return nil, errors.New("unreachable")
				}
				return target.reader.Answer(callCtx, module, question, memberdata.AnswerLimit)
			},
		}
		if err := m.WriteBatch([]tsdb.Sample{{
			Metric: "gpu_util",
			Labels: map[string]string{"node": fmt.Sprintf("n%d", id)},
			Value:  float64(id * 10),
			TimeMS: nowMS,
		}}); err != nil {
			t.Fatal(err)
		}
		nodes[id] = n
	}

	// Peer 3 holds origin 2's replica; Peer 2 holds origin 3's replica.
	b2, err := tsdb.ExportAfter(ctx, nodes[2].metrics, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := nodes[3].pool.ApplyMetricsBatch(ctx, 2, b2); err != nil {
		t.Fatal(err)
	}
	b3, err := tsdb.ExportAfter(ctx, nodes[3].metrics, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := nodes[2].pool.ApplyMetricsBatch(ctx, 3, b3); err != nil {
		t.Fatal(err)
	}

	// 1. Peer 2 goes down -> member 1 caches inventory with invSkippedPeer=2.
	mu.Lock()
	down[2] = true
	mu.Unlock()
	res1, err := nodes[1].reader.QueryRange(ctx, "gpu_util", nil, nowMS-60_000, nowMS+60_000, 60_000)
	if err != nil || res1.Partial || len(res1.Series) != 3 {
		t.Fatalf("step1 (peer 2 down) = %d series partial=%v err=%v; want 3, false", len(res1.Series), res1.Partial, err)
	}

	// 2. Immediately within TTL: peer 2 recovers and peer 3 goes down!
	// Member 1 MUST bypass cache (invSkippedPeer=2 != 3) and query peer 2 for origin 3.
	mu.Lock()
	down[2] = false
	down[3] = true
	mu.Unlock()
	res2, err := nodes[1].reader.QueryRange(ctx, "gpu_util", nil, nowMS-60_000, nowMS+60_000, 60_000)
	if err != nil || res2.Partial || len(res2.Series) != 3 {
		t.Fatalf("step2 (peer 3 down within TTL) = %d series partial=%v unavail=%v err=%v; want 3, false", len(res2.Series), res2.Partial, res2.Unavailable, err)
	}
}

// TestContextLogsAndDepartedDualArchive verifies:
//   - A departed origin holding BOTH a non-restored replica on peer 3 and a
//     .restored archive locally exposes BOTH member-2 and restored-member-2.
//   - ContextLogs strictly filters by restored vs live flag and picks the
//     highest-watermark holder across local + peer inventory.
func TestContextLogsAndDepartedDualArchive(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Minute)
	oldTS := now.Add(-2 * time.Hour).UnixMilli()
	liveTS := now.UnixMilli()

	// Member 1 holds a .restored archive for origin 2 (oldTS).
	m1Dir := t.TempDir()
	m1Logs, err := logstore.OpenSQLite(filepath.Join(m1Dir, "logs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m1Logs.Close() }()
	m1Pool := obsreplica.NewPool(m1Dir)
	defer func() { _ = m1Pool.Close() }()
	if err := m1Pool.ApplyLogsBatch(ctx, 2, logstore.SyncBatch{
		Days: []logstore.SyncDayBatch{{
			Day: time.UnixMilli(oldTS).UTC().Format("20060102"),
			Entries: []logstore.Entry{
				{ID: 1, Instance: "inst-old", Node: "n2", Level: logstore.LevelInfo, Source: logstore.SourceInstance, TimeMS: oldTS - 1000, Line: "restored-before"},
				{ID: 2, Instance: "inst-old", Node: "n2", Level: logstore.LevelError, Source: logstore.SourceInstance, TimeMS: oldTS, Line: "restored-anchor"},
				{ID: 3, Instance: "inst-old", Node: "n2", Level: logstore.LevelInfo, Source: logstore.SourceInstance, TimeMS: oldTS + 1000, Line: "restored-after"},
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := obsreplica.MarkRestored(obsreplica.OriginDir(m1Dir, 2), 1, 2); err != nil {
		t.Fatal(err)
	}

	// Member 3 holds a live non-restored replica for origin 2 (liveTS).
	m3Dir := t.TempDir()
	m3Logs, err := logstore.OpenSQLite(filepath.Join(m3Dir, "logs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m3Logs.Close() }()
	m3Pool := obsreplica.NewPool(m3Dir)
	defer func() { _ = m3Pool.Close() }()
	if err := m3Pool.ApplyLogsBatch(ctx, 2, logstore.SyncBatch{
		Days: []logstore.SyncDayBatch{{
			Day: time.UnixMilli(liveTS).UTC().Format("20060102"),
			Entries: []logstore.Entry{
				{ID: 1, Instance: "inst-live", Node: "n2", Level: logstore.LevelInfo, Source: logstore.SourceInstance, TimeMS: liveTS - 1000, Line: "live-before"},
				{ID: 2, Instance: "inst-live", Node: "n2", Level: logstore.LevelError, Source: logstore.SourceInstance, TimeMS: liveTS, Line: "live-anchor"},
				{ID: 3, Instance: "inst-live", Node: "n2", Level: logstore.LevelInfo, Source: logstore.SourceInstance, TimeMS: liveTS + 1000, Line: "live-after"},
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	m3Reader := &Reader{Logs: m3Logs, Replicas: m3Pool}
	active := []uint64{1, 2, 3}
	m1Reader := &Reader{
		Logs:     m1Logs,
		Replicas: m1Pool,
		Members: func(context.Context) ([]memberdata.Member, error) {
			out := make([]memberdata.Member, 0, len(active))
			for _, id := range active {
				out = append(out, memberdata.Member{ID: id, Name: memberdata.MemberName(id, ""), Self: id == 1})
			}
			return out, nil
		},
		Ask: func(callCtx context.Context, peer memberdata.Member, module string, question []byte) ([]byte, error) {
			if peer.ID == 3 {
				return m3Reader.Answer(callCtx, module, question, memberdata.AnswerLimit)
			}
			return nil, errors.New("unreachable")
		},
	}

	// First observe [1, 2, 3], then member 2 departs -> [1, 3].
	_, _ = m1Reader.SearchLogs(ctx, logstore.Filter{Limit: 10}, "")
	active = []uint64{1, 3}

	res, err := m1Reader.SearchLogs(ctx, logstore.Filter{Query: "anchor", Limit: 10}, "")
	if err != nil || res.Partial || len(res.Entries) != 2 {
		t.Fatalf("SearchLogs(departed dual archive) = %+v, %v; want 2 entries (live + restored)", res, err)
	}

	// ContextLogs for "member-2" must resolve peer 3's live replica (NOT local .restored!).
	liveWin, err := m1Reader.ContextLogs(ctx, "member-2", LogAnchor{Instance: "inst-live", Node: "n2", TS: liveTS, ID: 2, Before: 1, After: 1})
	if err != nil || liveWin.Partial || len(liveWin.Entries) != 3 || liveWin.Entries[1].Line != "live-anchor" {
		t.Fatalf("ContextLogs(member-2) = %+v, %v; want live-anchor window", liveWin, err)
	}
	// ContextLogs for "restored-member-2" must resolve local .restored archive!
	restoredWin, err := m1Reader.ContextLogs(ctx, "restored-member-2", LogAnchor{Instance: "inst-old", Node: "n2", TS: oldTS, ID: 2, Before: 1, After: 1})
	if err != nil || restoredWin.Partial || len(restoredWin.Entries) != 3 || restoredWin.Entries[1].Line != "restored-anchor" {
		t.Fatalf("ContextLogs(restored-member-2) = %+v, %v; want restored-anchor window", restoredWin, err)
	}
}
