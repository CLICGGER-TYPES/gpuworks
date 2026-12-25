//go:build linux && dqlite

package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/logstore"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/obsfan"
	"gpuworks.ai/gpuworks/internal/server/obsreplica"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/statsdb"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/tenantscope"
	"gpuworks.ai/gpuworks/internal/server/tracecontext"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
	"gpuworks.ai/gpuworks/internal/server/uxstore"
)

// TestClusterBackupRestoreObservabilityEndToEnd exercises the full 3-member
// dqlite backup -> wipe -> restore lifecycle across all 4 observability
// databases (metrics.db, logs.db, ux.db, stats.db):
//   - live online VACUUM INTO snapshots over enrollment mTLS
//   - default-ON v2 archive, --exclude-observability opt-out, byte-cap priority,
//     and non-fatal peer-unavailable reporting
//   - full cluster wipe & RestoreClusterMember into a fresh data directory
//   - primary + obs-replicas/<origin>/ + merged stats.db restore layout
//   - readyDataFiles sequence floor across restored obs-replicas/*/ux.db
//   - obsfan queries returning all 3 members' metrics, logs, context windows,
//     and requests with zero double-counting
func TestClusterBackupRestoreObservabilityEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()

	f := newBackupDataTierClusterFixture(t, ctx)

	// Mount the real /_cluster/observability/snapshot handler on all 3 members'
	// enrollment mTLS listeners.
	snapHandlers := make([]http.HandlerFunc, 3)
	for i := range 3 {
		reqTracker := newMaterialRequestTracker()
		h, err := clusterObservabilitySnapshotHandler(f.bundles[i], reqTracker, Config{DataDir: f.dataDirs[i]}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("member %d snapshot handler: %v", i, err)
		}
		snapHandlers[i] = h
	}
	var blockMember2 bool
	f.setIntercept(func(member int, w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != enrollment.ClusterObservabilitySnapshotPath {
			return false
		}
		if member == 2 && blockMember2 {
			http.Error(w, "simulated busy", http.StatusServiceUnavailable)
			return true
		}
		snapHandlers[member](w, r)
		return true
	})

	baseTime := time.Now().UTC().Truncate(time.Minute)
	baseMS := baseTime.UnixMilli()
	h1 := baseTime.Truncate(time.Hour).Add(-2 * time.Hour).UnixMilli()
	h2 := baseTime.Truncate(time.Hour).Add(-1 * time.Hour).UnixMilli()
	day := rollup.DayOf(time.UnixMilli(h1), time.UTC)

	// Keep live stores open on all 3 members during BackupCluster to prove
	// online VACUUM INTO works safely beside active WAL databases.
	type memberObs struct {
		metrics tsdb.Store
		logs    logstore.Store
		ux      *uxstore.Store
		stats   *statsdb.Store
	}
	obs := make([]memberObs, 3)
	memberTags := []string{"m1", "m2", "m3"}
	memberDeps := []uint{11, 88, 99}

	for i := range 3 {
		m, err := tsdb.OpenSQLite(filepath.Join(f.dataDirs[i], "metrics.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Close() })
		if err := m.WriteBatch([]tsdb.Sample{
			{Metric: "gpuworks_gpu_utilization", Labels: map[string]string{"node": "node-" + memberTags[i], "gpu": "0"}, Value: float64((i + 1) * 25), TimeMS: baseMS - int64(i)*60_000},
		}); err != nil {
			t.Fatal(err)
		}

		l, err := logstore.OpenSQLite(filepath.Join(f.dataDirs[i], "logs.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		if err := l.Append([]logstore.Entry{
			{Instance: "inst-" + memberTags[i], Node: "node-" + memberTags[i], Level: logstore.LevelInfo, Source: logstore.SourceInstance, TimeMS: baseMS - int64(i)*10_000 - 1000, Line: "ctx-before-" + memberTags[i]},
			{Instance: "inst-" + memberTags[i], Node: "node-" + memberTags[i], Level: logstore.LevelError, Source: logstore.SourceInstance, TimeMS: baseMS - int64(i)*10_000, Line: "event-" + memberTags[i]},
			{Instance: "inst-" + memberTags[i], Node: "node-" + memberTags[i], Level: logstore.LevelInfo, Source: logstore.SourceInstance, TimeMS: baseMS - int64(i)*10_000 + 1000, Line: "ctx-after-" + memberTags[i]},
		}); err != nil {
			t.Fatal(err)
		}

		u, err := uxstore.Open(filepath.Join(f.dataDirs[i], "ux.db"), uxstore.Options{Now: func() time.Time { return baseTime }})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = u.Close() })
		var trace tracecontext.TraceID
		trace[0] = byte(i + 1)
		u.Observe(uxrecord.Request{
			ID: "req-" + memberTags[i], Trace: tracecontext.Span{Trace: trace},
			DeploymentID: memberDeps[i], ReceivedMS: baseMS - int64(i)*5000,
			Status: 200, DispatchMS: 2, FirstByteMS: 25, FirstThinkMS: uxrecord.Unknown,
			FirstAnswerMS: 30, LastChunkMS: 180, EndMS: 200,
			Usage: true, PromptTokens: 100, CompletionTokens: 40, ReasoningTokens: uxrecord.Unknown,
			EngineQueueMS: uxrecord.Unknown, EnginePrefillMS: uxrecord.Unknown, EngineDecodeMS: uxrecord.Unknown, Weight: 1,
		})
		if err := u.Sync(); err != nil {
			t.Fatal(err)
		}

		s, err := statsdb.Open(filepath.Join(f.dataDirs[i], "stats.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		// Each member has different partial observations of h1/h2; MAX-merge must pick the largest per bucket.
		h1Sec := float64([]int{1800, 900, 3600}[i])
		h2Sec := float64([]int{1200, 3600, 600}[i])
		if err := s.AddGPUTime(ctx,
			map[rollup.GPUTimeKey]rollup.GPUTime{
				{HourMS: h1, DeploymentID: 11, GPUModel: "H100"}: {GPUSeconds: h1Sec, WholeGPUSeconds: h1Sec, InstanceSeconds: h1Sec, MaxInstances: int64(i + 1)},
				{HourMS: h2, DeploymentID: 11, GPUModel: "H100"}: {GPUSeconds: h2Sec, WholeGPUSeconds: h2Sec, InstanceSeconds: h2Sec, MaxInstances: 2},
			},
			map[rollup.CapacityKey]rollup.Capacity{
				{HourMS: h1, GPUModel: "H100"}: {TotalGPUSeconds: h1Sec * 2, SchedulableGPUSeconds: h1Sec * 2},
				{HourMS: h2, GPUModel: "H100"}: {TotalGPUSeconds: h2Sec * 2, SchedulableGPUSeconds: h2Sec * 2},
			},
		); err != nil {
			t.Fatal(err)
		}
		if err := s.RollupDay(ctx, day, time.UTC); err != nil {
			t.Fatal(err)
		}
		obs[i] = memberObs{metrics: m, logs: l, ux: u, stats: s}
	}

	// 1. Default-ON v2 backup captures all 3 members x 4 DBs = 12 observability files.
	fullBackupDir := t.TempDir()
	fullBackup, err := BackupCluster(ctx, Config{DataDir: f.dataDirs[0]}, ClusterBackupOptions{
		Dir:     fullBackupDir,
		Timeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("full BackupCluster failed: %v", err)
	}
	if fullBackup.Manifest.Format != 2 {
		t.Fatalf("manifest format = %d, want 2", fullBackup.Manifest.Format)
	}
	if len(fullBackup.Manifest.MissingObservability) != 0 {
		t.Fatalf("full backup missing_observability = %+v, want empty", fullBackup.Manifest.MissingObservability)
	}
	var obsEntries []string
	for _, entry := range fullBackup.Manifest.Files {
		if _, _, ok := parseClusterBackupObservabilityName(entry.Name); ok {
			obsEntries = append(obsEntries, entry.Name)
		}
	}
	if len(obsEntries) != 12 {
		t.Fatalf("archived observability entries = %d (%v), want 12 (3 members x 4 stores)", len(obsEntries), obsEntries)
	}

	// 2. --exclude-observability omits all observability entries cleanly.
	exclBackup, err := BackupCluster(ctx, Config{DataDir: f.dataDirs[0]}, ClusterBackupOptions{
		Dir:                  t.TempDir(),
		Timeout:              60 * time.Second,
		ExcludeObservability: true,
	})
	if err != nil {
		t.Fatalf("excluded BackupCluster failed: %v", err)
	}
	for _, entry := range exclBackup.Manifest.Files {
		if _, _, ok := parseClusterBackupObservabilityName(entry.Name); ok {
			t.Fatalf("excluded backup unexpectedly archived %s", entry.Name)
		}
	}
	if len(exclBackup.Manifest.MissingObservability) != 0 {
		t.Fatalf("excluded backup missing_observability = %+v, want empty", exclBackup.Manifest.MissingObservability)
	}

	// 3. Tight ObservabilityMaxBytes enforces priority order (stats first, logs omitted with OVER_CAP) without failing backup.
	// Find size of all 3 stats.db entries + 1 byte so stats fit and later lower-priority stores hit OVER_CAP.
	var statsTotal int64
	for _, entry := range fullBackup.Manifest.Files {
		if _, stName, ok := parseClusterBackupObservabilityName(entry.Name); ok && stName == obsreplica.StoreStats {
			statsTotal += entry.Size
		}
	}
	cappedBackup, err := BackupCluster(ctx, Config{DataDir: f.dataDirs[0]}, ClusterBackupOptions{
		Dir:                   t.TempDir(),
		Timeout:               60 * time.Second,
		ObservabilityMaxBytes: statsTotal + 1,
	})
	if err != nil {
		t.Fatalf("capped BackupCluster failed: %v", err)
	}
	var cappedStats, cappedLogs int
	for _, entry := range cappedBackup.Manifest.Files {
		if _, stName, ok := parseClusterBackupObservabilityName(entry.Name); ok {
			if stName == obsreplica.StoreStats {
				cappedStats++
			}
			if stName == obsreplica.StoreLogs {
				cappedLogs++
			}
		}
	}
	if cappedStats != 3 || cappedLogs != 0 {
		t.Fatalf("capped backup archived stats=%d logs=%d, want stats=3 logs=0", cappedStats, cappedLogs)
	}
	hasOverCap := slices.ContainsFunc(cappedBackup.Manifest.MissingObservability, func(m ClusterBackupMissingObservability) bool {
		return m.Store == obsreplica.StoreLogs && m.Code == messages.ErrorClusterBackupObservabilityOverCap
	})
	if !hasOverCap {
		t.Fatalf("capped backup missing_observability = %+v, want OVER_CAP for logs", cappedBackup.Manifest.MissingObservability)
	}

	// 4. Snapshot failure on member 3 is non-fatal and recorded in MissingObservability.
	blockMember2 = true
	degradedBackup, err := BackupCluster(ctx, Config{DataDir: f.dataDirs[0]}, ClusterBackupOptions{
		Dir:     t.TempDir(),
		Timeout: 60 * time.Second,
	})
	blockMember2 = false
	if err != nil {
		t.Fatalf("degraded BackupCluster failed: %v", err)
	}
	member3ID := f.databases[2].ID
	hasSnapFailed := slices.ContainsFunc(degradedBackup.Manifest.MissingObservability, func(m ClusterBackupMissingObservability) bool {
		return m.MemberID == member3ID && m.Code == messages.ErrorClusterBackupObservabilitySnapshotFailed
	})
	if !hasSnapFailed {
		t.Fatalf("degraded backup missing_observability = %+v, want SNAPSHOT_FAILED for member %d", degradedBackup.Manifest.MissingObservability, member3ID)
	}

	// 5. Stop all 3 members (simulate total cluster wipe) and restore from fullBackup!
	for i := range 3 {
		_ = obs[i].metrics.Close()
		_ = obs[i].logs.Close()
		_ = obs[i].ux.Close()
		_ = obs[i].stats.Close()
		f.closeMember(t, i)
	}

	restoredDir := filepath.Join(t.TempDir(), "restored-data")
	res, err := RestoreClusterMember(ctx, Config{DataDir: restoredDir}, fullBackup.Path, ClusterRestoreOptions{Timeout: 120 * time.Second})
	if err != nil {
		t.Fatalf("RestoreClusterMember failed: %v", err)
	}
	if len(res.Rejoin) != 2 {
		t.Fatalf("restore rejoin = %v, want 2 other members", res.Rejoin)
	}

	// Verify restored filesystem layout: member 1's DBs at primary paths, members 2 & 3 under obs-replicas/.
	for _, ownFile := range []string{"metrics.db", "logs.db", "ux.db", "stats.db"} {
		if _, err := os.Stat(filepath.Join(restoredDir, ownFile)); err != nil {
			t.Fatalf("missing restored primary %s: %v", ownFile, err)
		}
	}
	peerIDs := []uint64{f.databases[1].ID, f.databases[2].ID}
	for _, pid := range peerIDs {
		for _, fn := range []string{"metrics.db", "logs.db", "ux.db", obsreplica.RestoredMarkerFile} {
			if _, err := os.Stat(filepath.Join(obsreplica.OriginDir(restoredDir, pid), fn)); err != nil {
				t.Fatalf("missing restored obs-replicas/%d/%s: %v", pid, fn, err)
			}
		}
	}

	// Open the restored member's main DB, primary observability stores, replica pool, and stats.db!
	reopenedMain, err := store.OpenRuntime(ctx, filepath.Join(restoredDir, "gpuworks.db"), bus.New(), store.ReplicatedBackend())
	if err != nil {
		t.Fatalf("open restored main store: %v", err)
	}
	defer func() { _ = reopenedMain.Close() }()

	reopenedObs, err := openObservability(restoredDir)
	if err != nil {
		t.Fatalf("open restored observability: %v", err)
	}
	defer reopenedObs.Close()

	reopenedStats, err := statsdb.Open(filepath.Join(restoredDir, "stats.db"))
	if err != nil {
		t.Fatalf("open restored stats.db: %v", err)
	}
	defer func() { _ = reopenedStats.Close() }()

	// Verify readyDataFiles raises deployment ID sequence above member 3's restored ux.db (dep 99)!
	replicaUX, err := replicaUXDataFiles(reopenedObs.replicas)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readyDataFiles(ctx, reopenedMain, slog.New(slog.NewTextHandler(io.Discard, nil)),
		dataFile{"ux.db", reopenedObs.UX()}, dataFile{"stats.db", reopenedStats}, replicaUX); err != nil {
		t.Fatalf("readyDataFiles on restored member failed: %v", err)
	}
	nextDep, err := reopenedMain.InTenant(store.DefaultTenantID).CreateDeploymentWithRequirements(&store.Deployment{
		Name: "after-restore", ServedName: "after-restore", OwnerAccountID: 1,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if nextDep.ID <= 99 {
		t.Fatalf("post-restore deployment ID = %d, want > 99 (from obs-replicas/3/ux.db)", nextDep.ID)
	}

	// Configure obsfan.Reader as the restored 1-member cluster (Self = restored seed member 1).
	reopenedObs.fan.Members = func(context.Context) ([]memberdata.Member, error) {
		return []memberdata.Member{{ID: res.Member.ID, Name: res.Member.Address, Self: true}}, nil
	}
	reopenedObs.fan.Scope = func(uint) (tenantscope.Deployments, tenantscope.Keys, error) {
		return tenantscope.NewDeployments(memberDeps), tenantscope.NewKeys(nil, true), nil
	}

	// Verify ALL 3 members' metrics curves & latest points are preserved with ZERO double-counting.
	mRange, err := reopenedObs.fan.QueryRange(ctx, "gpuworks_gpu_utilization", nil, baseMS-5*60_000, baseMS+60_000, 60_000)
	if err != nil || mRange.Partial || len(mRange.Series) != 3 {
		t.Fatalf("restored QueryRange = series=%d partial=%v err=%v, want 3/false", len(mRange.Series), mRange.Partial, err)
	}
	mLatest, err := reopenedObs.fan.LatestMetrics(ctx, "gpuworks_gpu_utilization", nil, baseMS-5*60_000)
	if err != nil || mLatest.Partial || len(mLatest.Points) != 3 {
		t.Fatalf("restored LatestMetrics = points=%d partial=%v err=%v, want 3/false", len(mLatest.Points), mLatest.Partial, err)
	}

	// Verify ALL 3 members' logs (3 lines each = 9 total) & ContextLogs work with ZERO double-counting.
	logsPage, err := reopenedObs.fan.SearchLogs(ctx, logstore.Filter{WithTotal: true, Limit: 20}, "")
	if err != nil || logsPage.Partial || len(logsPage.Entries) != 9 || logsPage.Total != 9 {
		t.Fatalf("restored SearchLogs = len=%d total=%d partial=%v err=%v, want 9/9/false", len(logsPage.Entries), logsPage.Total, logsPage.Partial, err)
	}
	var m3Event obsfan.Entry
	for _, e := range logsPage.Entries {
		if e.Line == "event-m3" {
			m3Event = e
		}
	}
	if m3Event.Line == "" {
		t.Fatal("missing event-m3 in restored logs")
	}
	ctxWin, err := reopenedObs.fan.ContextLogs(ctx, m3Event.Member, obsfan.LogAnchor{
		Instance: m3Event.Instance, Node: m3Event.Node, TS: m3Event.TimeMS, ID: m3Event.ID, Before: 1, After: 1,
	})
	if err != nil || ctxWin.Partial || len(ctxWin.Entries) != 3 || ctxWin.MatchIndex != 1 {
		t.Fatalf("restored ContextLogs(m3) = len=%d match=%d partial=%v err=%v", len(ctxWin.Entries), ctxWin.MatchIndex, ctxWin.Partial, err)
	}

	// Verify ALL 3 members' request records (exact count = 3, zero double-counting) & trace lookup.
	cov, err := reopenedObs.fan.RequestCoverage(ctx, 0, baseMS-10*60_000, baseMS+60_000)
	if err != nil || cov.Partial || cov.Stats.Total != 3 {
		t.Fatalf("restored RequestCoverage = total=%d partial=%v err=%v, want 3/false", cov.Stats.Total, cov.Partial, err)
	}
	byDep, _, err := reopenedObs.fan.RequestsByDeployment(ctx, baseMS-10*60_000, baseMS+60_000)
	if err != nil || byDep[11] != 1 || byDep[88] != 1 || byDep[99] != 1 {
		t.Fatalf("restored RequestsByDeployment = %+v, %v; want {11:1, 88:1, 99:1}", byDep, err)
	}
	lookupM2, err := reopenedObs.fan.LookupRequests(ctx, 1, uxstore.LookupQuery{
		TraceID: tracecontext.TraceID{2}, FromMS: baseMS - 10*60_000, ToMS: baseMS + 60_000,
	})
	if err != nil || len(lookupM2.Requests) != 1 || lookupM2.Requests[0].ID != "req-m2" {
		t.Fatalf("restored LookupRequests(m2) = %+v, %v", lookupM2, err)
	}

	// Verify merged stats.db preserved the deterministic MAX across all 3 members for both hours!
	gpuTimes, err := reopenedStats.GPUTimeAcrossTenants(ctx, statsdb.Range{From: h1, To: h2 + 1}, 11)
	if err != nil || len(gpuTimes) != 2 {
		t.Fatalf("restored GPUTimeAcrossTenants = %+v, %v", gpuTimes, err)
	}
	for _, row := range gpuTimes {
		if row.GPUSeconds != 3600 {
			t.Fatalf("restored stats hour %d GPUSeconds = %v, want 3600 (MAX across 3 members)", row.Bucket, row.GPUSeconds)
		}
	}
	caps, err := reopenedStats.Capacity(ctx, statsdb.Range{From: h1, To: h2 + 1})
	if err != nil || len(caps) != 2 || caps[0].TotalGPUSeconds != 7200 || caps[1].TotalGPUSeconds != 7200 {
		t.Fatalf("restored Capacity = %+v, %v; want two hours of 7200", caps, err)
	}
}

// TestClusterObsSnapshotClientAndFallbackGuards verifies:
//  1. memberObsSnapshotClient clears ResponseHeaderTimeout and Client.Timeout
//     so slow VACUUM INTO snapshots are never cut off at 15s.
//  2. fallbackLocalReplica refuses .restored prior-generation archives when an
//     active live peer is offline, while live (non-restored) replicas succeed
//     under a fresh local context even when the remote fetch deadline expired.
func TestClusterObsSnapshotClientAndFallbackGuards(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// 1. Verify fallbackLocalReplica guards without needing a full cluster.
	dataDir := t.TempDir()
	scratch := t.TempDir()
	liveOriginDir := obsreplica.OriginDir(dataDir, 2)
	restoredOriginDir := obsreplica.OriginDir(dataDir, 3)
	for _, dir := range []string{liveOriginDir, restoredOriginDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		m, err := tsdb.OpenSQLite(filepath.Join(dir, "metrics.db"))
		if err != nil {
			t.Fatal(err)
		}
		if err := m.WriteBatch([]tsdb.Sample{{
			Metric: "gpuworks_gpu_utilization", Labels: map[string]string{"node": "n", "gpu": "0"}, Value: 50, TimeMS: time.Now().UnixMilli(),
		}}); err != nil {
			t.Fatal(err)
		}
		_ = m.Close()
	}
	if err := obsreplica.MarkRestored(restoredOriginDir, 42, 3); err != nil {
		t.Fatal(err)
	}

	// Live (non-restored) replica succeeds with fresh local context even if
	// remote fetchCtx would have expired; parent ctx is still live.
	destLive := filepath.Join(scratch, "member-2", "metrics.db")
	size, code, present := fallbackLocalReplica(ctx, dataDir, scratch, 2, obsreplica.StoreMetrics, destLive, 64<<20)
	if !present || code != "" || size <= 0 {
		t.Fatalf("live replica fallback = size=%d code=%q present=%v, want >0/\"\"/true", size, code, present)
	}

	// .restored prior-generation archive MUST NOT be substituted for an offline active peer.
	destRestored := filepath.Join(scratch, "member-3", "metrics.db")
	if _, _, present := fallbackLocalReplica(ctx, dataDir, scratch, 3, obsreplica.StoreMetrics, destRestored, 64<<20); present {
		t.Fatal("fallbackLocalReplica substituted a .restored prior-generation archive for an active peer")
	}

	// Cancelled parent ctx skips fallback cleanly.
	canceledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	if _, _, present := fallbackLocalReplica(canceledCtx, dataDir, scratch, 2, obsreplica.StoreMetrics, destLive, 64<<20); present {
		t.Fatal("fallbackLocalReplica ran after parent ctx cancellation")
	}

	// 2. Verify memberObsSnapshotClient transport settings have no 15s header timeout.
	f := newBackupDataTierClusterFixture(t, ctx)
	client, err := memberObsSnapshotClient(f.bundles[0], f.servers[1].URL, f.keys[1])
	if err != nil {
		t.Fatalf("memberObsSnapshotClient failed: %v", err)
	}
	defer client.CloseIdleConnections()
	if client.Timeout != 0 {
		t.Fatalf("client.Timeout = %v, want 0", client.Timeout)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("client.Transport = %T, want *http.Transport", client.Transport)
	}
	if tr.ResponseHeaderTimeout != 0 {
		t.Fatalf("transport.ResponseHeaderTimeout = %v, want 0", tr.ResponseHeaderTimeout)
	}
	if !tr.DisableCompression {
		t.Fatal("transport.DisableCompression = false, want true")
	}
}
