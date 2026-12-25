//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/logstore"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/obsfan"
	"gpuworks.ai/gpuworks/internal/server/obsreplica"
	"gpuworks.ai/gpuworks/internal/server/opsstats"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/statsdb"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
)

// TestClusterLiveObsReplicationSurvivesMemberLoss exercises ADR 0155 Phase 2
// end-to-end across a real 3-member gpuworks-dqlite cluster with mTLS member
// routes:
//   - Deterministic buddy ring (K=2: m0->m1, m1->m2, m2->m0) with zstd-1
//     incremental cursor sync over /_member/obs-sync/<origin>/<store>
//   - Tier 2 stats.db peer catch-up via /_member/obs-sync/stats + MergeFrom
//   - Zero .restored marker on live replicas & zero double-counting online
//   - Permanent loss of member 2: querying the surviving leader (which does
//     NOT hold member 2's replica locally) transparently falls back to member
//     2's buddy over mTLS with zero data loss and Partial == false across
//     metrics, logs, log histograms, ContextLogs, UX requests, and stats.db
//   - Public listener refuses /_member/obs-sync/... with 404
//   - Phase 3 subordinate headroom: low pauses + 507 fails over to ok peer;
//     critical proactively emergency-sheds obs-replicas/ while preserving own
//     primary stores; returning to ok resumes replication cleanly.
func TestClusterLiveObsReplicationSurvivesMemberLoss(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	requireChainDatabaseHelper(t)

	databases := removalDatabases(t, ctx)
	initialLeader := opsLeader(t, ctx, databases)
	stores := map[uint64]*store.Store{}
	for _, db := range databases {
		st, err := store.OpenReplicated(ctx, db.SQL, db.Scheduling, bus.New(), store.ReplicatedBackend())
		if err != nil {
			t.Fatal(err)
		}
		stores[db.ID] = st
	}
	if err := stores[initialLeader].InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	signer, token := memberAdminSession(t, stores[initialLeader], "live-obs-replication")

	dataDirs := map[uint64]string{}
	observed := map[uint64]*observability{}
	statsStores := map[uint64]*statsdb.Store{}
	headrooms := map[uint64]*memberStorageHeadroom{}
	businesses := map[uint64]*App{}

	c := newOpsClusterWith(t, ctx, databases, stores, signer, slog.New(slog.DiscardHandler), func(id uint64, business *App, deps *api.Deps) {
		dir := t.TempDir()
		dataDirs[id] = dir
		obs, err := openObservability(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(obs.Close)
		stStats, err := statsdb.Open(filepath.Join(dir, "stats.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = stStats.Close() })

		hr := newMemberStorageHeadroom(dir, filepath.Join(dir, "gpuworks.db"))
		hr.setForTest(id, cluster.StorageHeadroom{
			AvailableBytes: 2 << 30,
			TotalBytes:     10 << 30,
			RequiredBytes:  144 << 20,
			CriticalBytes:  72 << 20,
			Level:          cluster.HeadroomOK,
			SampledAt:      time.Now().UTC(),
		}, false)

		rt := business.ha.(*memberRuntime)
		rt.bundle = &enrollmentBundle{}
		rt.headroom = hr
		business.obs = obs
		business.ops = opsstats.NewStatsOnly(stStats)
		obs.reachMembers(business)

		observed[id] = obs
		statsStores[id] = stStats
		headrooms[id] = hr
		businesses[id] = business

		deps.LogsSearch = obs.searchLogs
		deps.LogsHistogram = obs.histogramLogs
		deps.MetricsQuery = obs.queryMetrics
	})

	// Attach /_member/obs-sync/ receiver & headroom guard on every member.
	ids := make([]uint64, 0, len(databases))
	for _, db := range databases {
		ids = append(ids, db.ID)
		businesses[db.ID].ha.(*memberRuntime).attachObsSync(businesses[db.ID])
	}
	slices.Sort(ids)
	// Ring: ids[0] -> ids[1] -> ids[2] -> ids[0].
	// Pick victim = ids[1], buddy = ids[2], queryLeader = ids[0].
	// That way queryLeader does NOT hold victim's replica locally!
	queryLeader, victim, buddy := ids[0], ids[1], ids[2]
	if cur := opsLeader(t, ctx, databases); cur != queryLeader {
		leaderChangeTransfer(t, ctx, databases, 1, cur, queryLeader)
		opsEventually(t, "every member observing queryLeader", func() bool {
			for _, m := range c.members {
				if l, known := m.runtime.forward.observedLeader(); !known || l != queryLeader {
					return false
				}
			}
			return true
		})
	}

	// Public listener MUST refuse /_member/obs-sync/... with 404.
	pubResp, err := http.Get(c.members[queryLeader].public.URL + fmt.Sprintf("/_member/obs-sync/%d/metrics", victim))
	if err != nil {
		t.Fatal(err)
	}
	_ = pubResp.Body.Close()
	if pubResp.StatusCode != http.StatusNotFound {
		t.Fatalf("public /_member/obs-sync = %d, want 404", pubResp.StatusCode)
	}

	// Seed metrics, logs (with context window), UX requests, and stats.db on all 3 members.
	now := time.Now().UTC().Truncate(time.Minute)
	baseMS := now.UnixMilli()
	h1 := now.Truncate(time.Hour).Add(-2 * time.Hour).UnixMilli()
	day := rollup.DayOf(time.UnixMilli(h1), time.UTC)

	for idx, id := range ids {
		ts := baseMS - int64(3-idx)*60_000
		if err := observed[id].TSDB().WriteBatch([]tsdb.Sample{{
			Metric: "gpu_util",
			Labels: map[string]string{"node": fmt.Sprintf("node-%d", id), "gpu": "0"},
			Value:  float64((idx + 1) * 20),
			TimeMS: ts,
		}}); err != nil {
			t.Fatal(err)
		}
		if err := observed[id].Logs().Append([]logstore.Entry{
			{Instance: fmt.Sprintf("inst-%d", id), Node: fmt.Sprintf("node-%d", id), Level: logstore.LevelInfo, Source: logstore.SourceInstance, TimeMS: ts - 1000, Line: fmt.Sprintf("ctx-before-m%d", id)},
			{Instance: fmt.Sprintf("inst-%d", id), Node: fmt.Sprintf("node-%d", id), Level: logstore.LevelError, Source: logstore.SourceInstance, TimeMS: ts, Line: fmt.Sprintf("live-event-m%d", id)},
			{Instance: fmt.Sprintf("inst-%d", id), Node: fmt.Sprintf("node-%d", id), Level: logstore.LevelInfo, Source: logstore.SourceInstance, TimeMS: ts + 1000, Line: fmt.Sprintf("ctx-after-m%d", id)},
		}); err != nil {
			t.Fatal(err)
		}
		observed[id].UX().Observe(uxrecord.Request{
			ID:               fmt.Sprintf("req-m%d", id),
			DeploymentID:     uint(100 + idx),
			ReceivedMS:       ts,
			Status:           200,
			EndMS:            120,
			Usage:            true,
			PromptTokens:     20,
			CompletionTokens: 40,
			Weight:           1,
		})
		if err := observed[id].UX().Sync(); err != nil {
			t.Fatal(err)
		}
		if err := statsStores[id].AddGPUTime(ctx, map[rollup.GPUTimeKey]rollup.GPUTime{
			{HourMS: h1, DeploymentID: uint(100 + idx), GPUModel: "H100"}: {
				GPUSeconds: float64((idx + 1) * 300), WholeGPUSeconds: float64((idx + 1) * 300),
				InstanceSeconds: 600, MaxInstances: 1,
			},
		}, nil); err != nil {
			t.Fatal(err)
		}
		if err := statsStores[id].RollupDay(ctx, day, time.UTC); err != nil {
			t.Fatal(err)
		}
	}

	// Build replicators and run live replication + stats catch-up across all 3 members.
	replicators := map[uint64]*obsreplica.Replicator{}
	for _, id := range ids {
		rep := businesses[id].buildObsReplicator()
		if rep == nil {
			t.Fatalf("buildObsReplicator(%d) = nil", id)
		}
		replicators[id] = rep
		if err := rep.SyncOnce(ctx); err != nil {
			t.Fatalf("member %d SyncOnce: %v", id, err)
		}
	}
	if err := replicators[queryLeader].SyncStatsOnce(ctx); err != nil {
		t.Fatalf("queryLeader SyncStatsOnce: %v", err)
	}

	// Verify victim's live replica sits on buddy WITHOUT .restored marker, and NOT on queryLeader.
	if obsreplica.IsRestoredOrigin(dataDirs[buddy], victim) {
		t.Fatalf("live replica on buddy %d unexpectedly carries .restored marker", buddy)
	}
	if got := observed[buddy].replicas.OriginsFor(obsreplica.StoreMetrics); len(got) != 1 || got[0].ID != victim {
		t.Fatalf("buddy %d metrics replicas = %+v, want origin %d", buddy, got, victim)
	}
	if got := observed[queryLeader].replicas.OriginsFor(obsreplica.StoreMetrics); len(got) != 1 || got[0].ID != buddy {
		t.Fatalf("queryLeader %d metrics replicas = %+v, want origin %d (NOT victim %d)", queryLeader, got, buddy, victim)
	}

	window := url.Values{"from": {fmt.Sprint(baseMS - 10*60_000)}, "to": {fmt.Sprint(baseMS + 60_000)}}
	public := c.members[queryLeader].public.URL

	verifyAllData := func(phase string) {
		t.Helper()
		// 1. Metrics range via public API.
		mQuery := url.Values{"metric": {"gpu_util"}, "start": {fmt.Sprint(baseMS - 10*60_000)}, "end": {fmt.Sprint(baseMS + 60_000)}, "step": {"1m"}}
		series := readSeries(t, public+"/api/v1/metrics/query?"+mQuery.Encode(), token, queryLeader)
		if series.Partial || len(series.Unavailable) != 0 || len(series.Items) != 3 {
			t.Fatalf("%s: metrics query = %d series partial=%v unavail=%v; want 3, false, empty", phase, len(series.Items), series.Partial, series.Unavailable)
		}
		// 2. Log search via public API (exact 9 lines -> zero double-counting).
		logs := readLogs(t, public+"/api/v1/logs/search?limit=100&"+window.Encode(), token, queryLeader)
		if logs.Partial || len(logs.Unavailable) != 0 || len(logs.Items) != 9 {
			t.Fatalf("%s: logs search = %d lines partial=%v unavail=%v; want 9, false, empty", phase, len(logs.Items), logs.Partial, logs.Unavailable)
		}
		// 3. Log histogram via public API (exact 9 lines -> zero double-counting).
		buckets := readBuckets(t, public+"/api/v1/logs/histogram?bucket=60000&"+window.Encode(), token, queryLeader)
		if buckets.Partial || len(buckets.Unavailable) != 0 || buckets.lines() != 9 {
			t.Fatalf("%s: logs histogram = %d lines partial=%v unavail=%v; want 9, false, empty", phase, buckets.lines(), buckets.Partial, buckets.Unavailable)
		}
		// 4. ContextLogs for victim's error line via obsfan.
		lRes, err := observed[queryLeader].fan.SearchLogs(ctx, logstore.Filter{Query: fmt.Sprintf("live-event-m%d", victim), Limit: 5}, "")
		if err != nil || lRes.Partial || len(lRes.Entries) != 1 {
			t.Fatalf("%s: SearchLogs(victim) = %d entries partial=%v err=%v", phase, len(lRes.Entries), lRes.Partial, err)
		}
		anchor := lRes.Entries[0]
		win, err := observed[queryLeader].fan.ContextLogs(ctx, anchor.Member, obsfan.LogAnchor{
			Instance: anchor.Instance, Node: anchor.Node, TS: anchor.TimeMS, ID: anchor.ID, Before: 1, After: 1,
		})
		if err != nil || win.Partial || len(win.Entries) != 3 || win.MatchIndex != 1 {
			t.Fatalf("%s: ContextLogs(victim) = len=%d match=%d partial=%v err=%v; want 3, 1, false", phase, len(win.Entries), win.MatchIndex, win.Partial, err)
		}
		// 5. UX coverage & page for victim's deployment (101) via obsfan.
		cov, err := observed[queryLeader].fan.RequestCoverage(ctx, 101, 0, baseMS+60_000)
		if err != nil || cov.Partial || cov.Stats.Total != 1 {
			t.Fatalf("%s: RequestCoverage(victim dep 101) = %+v, %v; want Total=1, Partial=false", phase, cov, err)
		}
		allCov, err := observed[queryLeader].fan.RequestCoverage(ctx, 0, 0, baseMS+60_000)
		if err != nil || allCov.Partial || allCov.Stats.Total != 3 {
			t.Fatalf("%s: RequestCoverage(all) = %+v, %v; want Total=3, Partial=false", phase, allCov, err)
		}
		// 6. stats.db on queryLeader contains all 3 members' analytics rows (including victim!).
		hourly, daily, err := statsStores[queryLeader].RowCount(ctx, statsdb.KindGPUTime)
		if err != nil || hourly != 3 || daily != 3 {
			t.Fatalf("%s: queryLeader stats RowCount = (%d, %d, %v), want (3, 3, nil)", phase, hourly, daily, err)
		}
	}

	// Online check: zero double-counting across all 3 members!
	verifyAllData("all-online")

	// Phase 3 subordinate headroom checks BEFORE killing victim:
	// (a) Drop buddy headroom to low -> incoming obs-sync to buddy returns 507
	// and victim's replicator immediately fails over to queryLeader!
	headrooms[buddy].setForTest(buddy, cluster.StorageHeadroom{
		AvailableBytes: 100 << 20,
		TotalBytes:     10 << 30,
		RequiredBytes:  144 << 20,
		CriticalBytes:  72 << 20,
		Level:          cluster.HeadroomLow,
		SampledAt:      time.Now().UTC(),
	}, false)
	stCode, stBody, err := c.members[victim].runtime.forward.sendObsSync(ctx, buddy, http.MethodGet, fmt.Sprintf("/_member/obs-sync/%d/metrics", victim), nil, "")
	if err != nil || stCode != http.StatusInsufficientStorage {
		t.Fatalf("obs-sync GET to low-headroom buddy = %d %s err=%v, want 507", stCode, stBody, err)
	}
	var syncErr obsreplica.SyncErrorResponse
	if err := json.Unmarshal(stBody, &syncErr); err != nil || syncErr.Code != messages.ErrorObservabilityReplicaStorageLow {
		t.Fatalf("507 body = %s, want code %s", stBody, messages.ErrorObservabilityReplicaStorageLow)
	}
	// Write a fresh sample on victim so SyncOnce pushes to low-headroom buddy,
	// receives 507 OBSERVABILITY_REPLICA_STORAGE_LOW, and immediately fails over
	// to queryLeader!
	if err := observed[victim].TSDB().WriteBatch([]tsdb.Sample{{
		Metric: "gpu_util",
		Labels: map[string]string{"node": fmt.Sprintf("node-%d", victim), "gpu": "0"},
		Value:  45,
		TimeMS: baseMS + 1000,
	}}); err != nil {
		t.Fatal(err)
	}
	// Trigger failover on victim -> victim replicates to queryLeader instead!
	if err := replicators[victim].SyncOnce(ctx); err != nil {
		t.Fatalf("victim SyncOnce failover on 507: %v", err)
	}
	if got := replicators[victim].Status().ActiveTarget; got != queryLeader {
		t.Fatalf("victim ActiveTarget after buddy 507 = %d, want %d", got, queryLeader)
	}

	// (b) Drop buddy headroom to critical -> buddy proactively emergency-sheds
	// obs-replicas/ asynchronously while keeping its own primary stores intact!
	headrooms[buddy].setForTest(buddy, cluster.StorageHeadroom{
		AvailableBytes: 40 << 20,
		TotalBytes:     10 << 30,
		RequiredBytes:  144 << 20,
		CriticalBytes:  72 << 20,
		Level:          cluster.HeadroomCritical,
		SampledAt:      time.Now().UTC(),
	}, true)
	if err := observed[buddy].guard.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if usage := observed[buddy].replicas.DiskUsageBytes(); usage != 0 {
		t.Fatalf("buddy obs-replicas usage after critical headroom = %d, want 0", usage)
	}
	// Buddy's own primary data is untouched.
	if ownRes, err := observed[buddy].Logs().Search(logstore.Filter{Limit: 10}); err != nil || len(ownRes.Entries) != 3 {
		t.Fatalf("buddy own logs after critical shed = %+v, %v; want 3", ownRes, err)
	}

	// (c) Recover buddy to ok, clear queryLeader's failover replica of victim so
	// ONLY buddy holds victim's replica again, then re-sync victim -> buddy!
	_, _, _ = observed[queryLeader].replicas.EmergencyShed(ctx)
	headrooms[buddy].setForTest(buddy, cluster.StorageHeadroom{
		AvailableBytes: 2 << 30,
		TotalBytes:     10 << 30,
		RequiredBytes:  144 << 20,
		CriticalBytes:  72 << 20,
		Level:          cluster.HeadroomOK,
		SampledAt:      time.Now().UTC(),
	}, false)
	// Fresh replicator (simulating cooldown elapsed) syncs victim -> buddy cleanly!
	repVictimRecovered := businesses[victim].buildObsReplicator()
	if err := repVictimRecovered.SyncOnce(ctx); err != nil {
		t.Fatalf("victim SyncOnce after buddy recovery: %v", err)
	}
	if got := repVictimRecovered.Status().ActiveTarget; got != buddy {
		t.Fatalf("victim ActiveTarget after buddy recovery = %d, want %d", got, buddy)
	}
	if got := observed[queryLeader].replicas.OriginsFor(obsreplica.StoreMetrics); len(got) != 0 {
		t.Fatalf("queryLeader should hold 0 replicas before victim shutdown, got %+v", got)
	}

	// Permanently stop victim (close its mTLS member route)!
	if err := c.members[victim].runtime.forward.CloseMemberSessions(ctx); err != nil {
		t.Fatal(err)
	}

	// Query through surviving queryLeader (which has NO local replica of victim):
	// cross-peer fallback to buddy serves 100% of victim's history with ZERO data loss!
	verifyAllData("victim-permanently-lost")
}

// TestClusterObsSnapshotRefusedAtCriticalHeadroom verifies Phase 3:
// POST /_cluster/observability/snapshot returns 507 when live member headroom
// is critical, and serves 200 once headroom recovers to ok.
func TestClusterObsSnapshotRefusedAtCriticalHeadroom(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	f := newBackupDataTierClusterFixture(t, ctx)

	// Seed metrics.db on member 0.
	m, err := tsdb.OpenSQLite(filepath.Join(f.dataDirs[0], "metrics.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.WriteBatch([]tsdb.Sample{{Metric: "gpu_util", Labels: map[string]string{"node": "n0"}, Value: 10, TimeMS: time.Now().UTC().UnixMilli()}}); err != nil {
		t.Fatal(err)
	}
	_ = m.Close()

	level := string(cluster.HeadroomCritical)
	hrFn := func() *enrollment.ClusterStorageHeadroom {
		return &enrollment.ClusterStorageHeadroom{
			Level:          level,
			AvailableBytes: 40 << 20,
			TotalBytes:     10 << 30,
			RequiredBytes:  144 << 20,
			CriticalBytes:  72 << 20,
			SampledAt:      time.Now().UTC(),
		}
	}
	h, err := clusterObservabilitySnapshotHandler(f.bundles[0], newMaterialRequestTracker(), Config{DataDir: f.dataDirs[0]}, slog.New(slog.DiscardHandler), hrFn)
	if err != nil {
		t.Fatal(err)
	}
	f.setIntercept(func(member int, w http.ResponseWriter, r *http.Request) bool {
		if member == 0 && r.URL.Path == enrollment.ClusterObservabilitySnapshotPath {
			h(w, r)
			return true
		}
		return false
	})

	client, err := memberObsSnapshotClient(f.bundles[1], f.servers[0].URL, f.keys[0])
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()

	doSnap := func() int {
		payload, _ := json.Marshal(enrollment.ClusterObservabilitySnapshotRequest{Store: obsreplica.StoreMetrics, MaxBytes: 64 << 20})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.servers[0].URL+enrollment.ClusterObservabilitySnapshotPath, bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	if status := doSnap(); status != http.StatusInsufficientStorage {
		t.Fatalf("snapshot at critical headroom = %d, want 507", status)
	}
	level = string(cluster.HeadroomOK)
	if status := doSnap(); status != http.StatusOK {
		t.Fatalf("snapshot after recovery to ok = %d, want 200", status)
	}
}

// TestFallbackReplicaContinuesPastPeer507ToHealthyPeer verifies that
// cluster-backup's cross-peer replica fallback does not abort on the first
// non-404 error (e.g., 507 on peer 1) and succeeds via peer 2.
func TestFallbackReplicaContinuesPastPeer507ToHealthyPeer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	f := newBackupDataTierClusterFixture(t, ctx)

	// Member 2 holds a live shadow replica for offline member 99.
	repPool := obsreplica.NewPool(f.dataDirs[2])
	defer func() { _ = repPool.Close() }()
	if err := repPool.ApplyMetricsBatch(ctx, 99, tsdb.SyncBatch{
		Series:  []tsdb.SyncSeries{{Metric: "gpu_util", LabelsJSON: `{"node":"n99"}`}},
		Samples: []tsdb.SyncSample{{RowID: 1, SeriesIdx: 0, TimeMS: time.Now().UTC().UnixMilli(), Value: 42}},
	}); err != nil {
		t.Fatal(err)
	}

	h2, err := clusterObservabilitySnapshotHandler(f.bundles[2], newMaterialRequestTracker(), Config{DataDir: f.dataDirs[2]}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	f.setIntercept(func(member int, w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != enrollment.ClusterObservabilitySnapshotPath {
			return false
		}
		if member == 1 {
			http.Error(w, "low disk on peer 1", http.StatusInsufficientStorage)
			return true
		}
		if member == 2 {
			h2(w, r)
			return true
		}
		return false
	})

	peerByID := map[uint64]store.ClusterTransportMember{
		10: {ID: 10, EnrollmentOrigin: f.servers[1].URL, KeyFingerprint: f.keys[1]},
		20: {ID: 20, EnrollmentOrigin: f.servers[2].URL, KeyFingerprint: f.keys[2]},
	}
	dest := filepath.Join(t.TempDir(), "metrics.db")
	size, code, present := fallbackReplica(ctx, ctx, f.dataDirs[0], t.TempDir(), f.bundles[0], peerByID, map[uint64]bool{}, 99, obsreplica.StoreMetrics, dest, 64<<20)
	if !present || code != "" || size <= 0 {
		t.Fatalf("fallbackReplica past peer 507 = size=%d code=%q present=%v; want >0, \"\", true", size, code, present)
	}
}
