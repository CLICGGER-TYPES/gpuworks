package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/analytics"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/statsdb"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Fix 1 (Critical): when Leader A steps down, runUsageMaintenance flushes
// scheduling and resets A's sched tracker; later, when A (now a follower)
// shuts down and calls finalFlush(), it must NOT overwrite Leader B's active
// replicated scheduling rows for the current hour.
func TestSteppedDownFollowerShutdownNeverOverwritesLeaderScheduling(t *testing.T) {
	ctx := context.Background()
	st := telemetryTestStore(t)
	dep, err := createDeployment(st, &store.Deployment{ModelID: 1, Name: "d", ServedName: "d", Engine: "vllm", State: store.DeployActive})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	leaderA := newMemberOpsStats(t, st, t.TempDir(), &now)
	leaderB := newMemberOpsStats(t, st, t.TempDir(), &now)

	// Leader A leads and observes 1 event in the current hour, then steps down.
	leaderA.ReplayScheduling(ctx)
	st.AddDeploymentEventCode(dep.TenantID, dep.ID, store.EventKindSchedule, store.EventDeploymentUnschedulable, map[string]any{})
	// Simulate term end on Leader A (TermEndFlush + Reset, as RunUsageMaintenance does).
	leaderA.TermEndFlush()
	leaderA.sched.Reset()
	if leaderA.sched.Tracker.IsReady() {
		t.Fatal("Leader A tracker still ready after Reset")
	}

	// Leader B takes over in the same hour and records 3 more events (total 4).
	leaderB.ReplayScheduling(ctx)
	for range 3 {
		st.AddDeploymentEventCode(dep.TenantID, dep.ID, store.EventKindSchedule, store.EventDeploymentUnschedulable, map[string]any{})
	}
	if err := leaderB.sched.Flush(ctx, true); err != nil {
		t.Fatal(err)
	}
	hStart := now.Truncate(time.Hour).UnixMilli()
	before, err := st.SchedulingReasons(ctx, store.StatsRange{From: hStart, To: hStart + 3_600_000})
	if err != nil || len(before) != 1 || before[0].Events != 4 {
		t.Fatalf("scheduling reasons before follower shutdown = %+v, %v (want 4)", before, err)
	}

	// Leader A (now a follower) shuts down and calls FinalFlush().
	leaderA.FinalFlush()

	rows, err := st.SchedulingReasons(ctx, store.StatsRange{From: hStart, To: hStart + 3_600_000})
	if err != nil || len(rows) != 1 || rows[0].Events != 4 {
		t.Fatalf("scheduling reasons after follower shutdown = %+v, %v (want 4, not wiped by follower)", rows, err)
	}
}

// Fix 3: Leader A rolls up day D into daily rows and stats_rolled_days; then
// Follower B imports its local stats.db rows for day D. Immediately after
// import (before re-rollup), analytics must return exact combined A + B with
// zero double-counting from stale daily rows; and on Leader A's next pass of
// rollupReplicatedStatsDays (same term, no restart), day D is re-rolled cleanly.
func TestLateFollowerImportInvalidatesAndLeaderReRollsDayWithoutDoubleCount(t *testing.T) {
	ctx := context.Background()
	st := telemetryTestStore(t)
	dep, err := createDeployment(st, &store.Deployment{ModelID: 1, Name: "glm", ServedName: "glm", State: store.DeployActive})
	if err != nil {
		t.Fatal(err)
	}
	dayStart := time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)
	hourMS := dayStart.Add(9 * time.Hour).UnixMilli()
	now := time.Date(2026, 10, 22, 10, 0, 0, 0, time.UTC)

	leaderA := newMemberOpsStats(t, st, t.TempDir(), &now)
	r := leaderA.Retention()
	r.TimeZone = "UTC"
	if err := leaderA.SetRetention(r); err != nil {
		t.Fatal(err)
	}

	// Leader A has 3 requests for Oct 21 and rolls up Oct 21.
	var qA rollup.Quality
	qA.Requests, qA.Completed = 3, 3
	if err := st.AddQuality(ctx, map[rollup.QualityKey]rollup.Quality{
		{HourMS: hourMS, TenantID: uint(dep.TenantID), DeploymentID: dep.ID}: qA,
	}); err != nil {
		t.Fatal(err)
	}
	leaderA.RollupReplicatedStatsDays(ctx)
	if rolled, _ := st.StatsDayRolled(ctx, 20261021); !rolled {
		t.Fatal("Leader A did not roll up Oct 21")
	}

	// Follower B comes up with 5 requests for Oct 21 in its legacy local stats.db.
	dirB := t.TempDir()
	localB, err := statsdb.Open(filepath.Join(dirB, "stats.db"))
	if err != nil {
		t.Fatal(err)
	}
	var qB rollup.Quality
	qB.Requests, qB.Completed = 5, 5
	if err := localB.AddQuality(ctx, map[rollup.QualityKey]rollup.Quality{
		{HourMS: hourMS, DeploymentID: dep.ID}: qB,
	}); err != nil {
		t.Fatal(err)
	}
	_ = localB.Close()

	followerB := newMemberOpsStats(t, st, dirB, &now)
	if !followerB.ImportLocalStats(ctx) {
		t.Fatal("followerB ImportLocalStats did not complete")
	}

	svc := &analytics.Service{
		Store: st, Stats: leaderA.Stats(), Retention: func() store.DataRetention { return store.DataRetentionFromOpsStats(leaderA.Retention()) },
		LiveSinceMS: dayStart.Add(-24 * time.Hour).UnixMilli(),
		Now:         func() time.Time { return now },
	}
	qRange := analytics.Query{FromMS: dayStart.UnixMilli(), ToMS: dayStart.Add(48 * time.Hour).UnixMilli(), Granularity: analytics.Day}

	// Immediately after import (before Leader A re-rolls): must read 8 (3+5), NOT 3+8=11!
	beforeRollup, err := svc.Quality(ctx, qRange, dep.ID)
	if err != nil || beforeRollup.Totals.Requests != 8 || beforeRollup.Series[0].Requests != 8 {
		t.Fatalf("quality before re-rollup = totals:%+v series:%+v err:%v (want 8)", beforeRollup.Totals, beforeRollup.Series, err)
	}

	// Leader A's next pass (same term, no restart) notices Oct 21 is missing from
	// stats_rolled_days and re-rolls it cleanly.
	leaderA.RollupReplicatedStatsDays(ctx)
	if rolled, _ := st.StatsDayRolled(ctx, 20261021); !rolled {
		t.Fatal("Leader A did not re-roll invalidated Oct 21")
	}
	afterRollup, err := svc.Quality(ctx, qRange, dep.ID)
	if err != nil || afterRollup.Totals.Requests != 8 || afterRollup.Series[0].Requests != 8 {
		t.Fatalf("quality after re-rollup = totals:%+v series:%+v err:%v (want 8)", afterRollup.Totals, afterRollup.Series, err)
	}
}

// Fix 4: if a member crashes AFTER ImportStatsQuality/ImportStatsGPUs commits
// in the replicated database but BEFORE local stats.db records MarkImported,
// retrying importLocalStats deduplicates by persistent importID without
// double-counting and marks local stats.db imported.
func TestLocalStatsImportCrashRetryIsIdempotent(t *testing.T) {
	ctx := context.Background()
	st := telemetryTestStore(t)
	dep, err := createDeployment(st, &store.Deployment{ModelID: 1, Name: "d", ServedName: "d", State: store.DeployActive})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 22, 10, 0, 0, 0, time.UTC)
	hourMS := time.Date(2026, 10, 21, 9, 0, 0, 0, time.UTC).UnixMilli()

	dir := t.TempDir()
	local, err := statsdb.Open(filepath.Join(dir, "stats.db"))
	if err != nil {
		t.Fatal(err)
	}
	importID, err := local.ImportID(ctx)
	if err != nil || importID == "" {
		t.Fatalf("ImportID = %q, %v", importID, err)
	}
	var q rollup.Quality
	q.Requests, q.Completed = 7, 7
	if err := local.AddQuality(ctx, map[rollup.QualityKey]rollup.Quality{
		{HourMS: hourMS, DeploymentID: dep.ID}: q,
	}); err != nil {
		t.Fatal(err)
	}
	if err := local.AddGPUs(ctx, map[rollup.GPUKey]rollup.GPU{
		{HourMS: hourMS, NodeUUID: "n1", GPUIndex: 0, GPUUUID: "g0"}: {UtilSum: 90, UtilN: 3, UtilMax: 40},
	}, map[rollup.GPUKey]string{{NodeUUID: "n1", GPUIndex: 0, GPUUUID: "g0"}: "H100"}); err != nil {
		t.Fatal(err)
	}
	// Simulate crash AFTER replicated write committed, BEFORE local MarkImported!
	qDelta, _ := local.ExportQualityHours(ctx)
	gDelta, gModels, _ := local.ExportGPUHours(ctx)
	if err := st.ImportStatsQuality(ctx, importID, qDelta, time.UTC); err != nil {
		t.Fatal(err)
	}
	if err := st.ImportStatsGPUs(ctx, importID, gDelta, gModels, time.UTC); err != nil {
		t.Fatal(err)
	}
	_ = local.Close()

	// Member restarts and runs importLocalStats: replicated DB deduplicates by
	// (importID, kind) so counts stay 7 and util_n=3, and local stats.db marks done.
	member := newMemberOpsStats(t, st, dir, &now)
	if !member.ImportLocalStats(ctx) {
		t.Fatal("ImportLocalStats did not complete on retry")
	}
	if done, err := member.Stats().Imported(ctx, statsdb.KindQuality); err != nil || !done {
		t.Fatalf("local quality imported = %v, %v", done, err)
	}
	hRange := store.StatsRange{From: hourMS, To: hourMS + 3_600_000}
	if qRows, err := st.QualityAcrossTenants(ctx, hRange, dep.ID); err != nil || len(qRows) != 1 || qRows[0].Requests != 7 {
		t.Fatalf("quality after crash retry = %+v, %v (want 7, not 14)", qRows, err)
	}
	if gRows, err := st.GPUCards(ctx, hRange, store.GPUFilter{}); err != nil || len(gRows) != 1 || gRows[0].UtilN != 3 {
		t.Fatalf("gpu after crash retry = %+v, %v (want util_n=3, not 6)", gRows, err)
	}
}

// Fix 5: on an upgraded server whose local stats.db already finished quality
// backfill and holds the pre-liveSinceMS quality hours, running backfill(ctx)
// BEFORE ops_statistics runs importLocalStats must import local quality and
// propagate QualityBackfillDone instead of double-counting from ux.db.
func TestBackfillDoesNotDoubleCountAlreadyBackfilledLocalQuality(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 22, 6, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	st := telemetryTestStore(t)
	dep, err := createDeployment(st, &store.Deployment{ModelID: 1, Name: "d", ServedName: "d", State: store.DeployActive})
	if err != nil {
		t.Fatal(err)
	}

	// Pre-liveSinceMS requests exist in ux.db.
	obs, err := openObservability(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(obs.Close)
	reqAt := now.Add(-2 * time.Hour)
	for range 4 {
		obs.UX().Observe(finished(dep.ID, 0, reqAt, 1000, 0))
	}
	if err := obs.UX().Sync(); err != nil {
		t.Fatal(err)
	}

	// Legacy local stats.db ALREADY backfilled those 4 requests into quality_hourly
	// and recorded backfill_state(quality).done = true.
	local, err := statsdb.Open(filepath.Join(dir, "stats.db"))
	if err != nil {
		t.Fatal(err)
	}
	var q rollup.Quality
	q.Requests, q.Completed = 4, 4
	if err := local.AddQualityBackfill(ctx, map[rollup.QualityKey]rollup.Quality{
		{HourMS: rollup.HourMS(reqAt), DeploymentID: dep.ID}: q,
	}, statsdb.Backfill{ThroughMS: reqAt.UnixMilli(), Done: true}); err != nil {
		t.Fatal(err)
	}
	_ = local.Close()

	// Create opsStats WITHOUT running ops_statistics.Run() first, and run Backfill(ctx) first!
	ops := newMemberOpsStats(t, st, dir, &now)
	ops.SetObservability(obs)
	ops.SetLiveSinceMS(now.UnixMilli())
	ops.Backfill(ctx)
	// Running ImportLocalStats afterward is also a no-op for quality.
	ops.ImportLocalStats(ctx)

	hRange := store.StatsRange{From: rollup.HourMS(reqAt), To: rollup.HourMS(reqAt) + 3_600_000}
	qRows, err := st.QualityAcrossTenants(ctx, hRange, dep.ID)
	if err != nil || len(qRows) != 1 || qRows[0].Requests != 4 {
		t.Fatalf("quality after backfill-first upgrade = %+v, %v (want 4, not 8)", qRows, err)
	}
	if state, err := st.StatsRollupState(ctx); err != nil || !state.QualityBackfillDone {
		t.Fatalf("QualityBackfillDone = %+v, %v", state, err)
	}
}

// Round-2 Fix 1:
//  1. Cross-kind invalidation: Leader A rolls up BOTH quality and GPU for day D,
//     then Follower B imports ONLY quality for D. Because stats_rolled_days is
//     shared across kinds, invalidation must clear gpu_daily as well so neither
//     svc.Quality nor svc.GPUs double-counts before Leader A re-rolls day D.
//  2. Expired local hours (< hourly retention cutoff) must be skipped on import
//     so they never invalidate or wipe older daily history.
func TestCrossKindDailyInvalidationAndExpiredLocalHoursSkipped(t *testing.T) {
	ctx := context.Background()
	st := telemetryTestStore(t)
	node, err := st.RegisterNode("n1", store.HashToken("tok"), "gpu-1")
	if err != nil {
		t.Fatal(err)
	}
	dep, err := createDeployment(st, &store.Deployment{ModelID: 1, Name: "glm", ServedName: "glm", State: store.DeployActive})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 22, 10, 0, 0, 0, time.UTC)
	dayStart := time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)
	hourMS := dayStart.Add(9 * time.Hour).UnixMilli()
	// Expired day: 40 days before now (outside default 31-day hourly retention).
	expiredDay := rollup.DayOf(now.AddDate(0, 0, -40), time.UTC)
	expiredStart, _ := expiredDay.HoursOf(time.UTC)
	expiredHourMS := expiredStart + 9*3_600_000

	leaderA := newMemberOpsStats(t, st, t.TempDir(), &now)
	r := leaderA.Retention()
	r.TimeZone = "UTC"
	if err := leaderA.SetRetention(r); err != nil {
		t.Fatal(err)
	}

	// Leader A seeds and rolls up BOTH quality and GPU for day D (Oct 21),
	// plus an already-rolled expired day (40 days ago) whose hourly rows aged out.
	var qA rollup.Quality
	qA.Requests, qA.Completed = 3, 3
	if err := st.AddQuality(ctx, map[rollup.QualityKey]rollup.Quality{
		{HourMS: hourMS, TenantID: uint(dep.TenantID), DeploymentID: dep.ID}:        qA,
		{HourMS: expiredHourMS, TenantID: uint(dep.TenantID), DeploymentID: dep.ID}: qA,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddGPUs(ctx, map[rollup.GPUKey]rollup.GPU{
		{HourMS: hourMS, NodeUUID: node.UUID, GPUIndex: 0, GPUUUID: "g0"}: {UtilSum: 100, UtilN: 2, UtilMax: 60},
	}, map[rollup.GPUKey]string{{NodeUUID: node.UUID, GPUIndex: 0, GPUUUID: "g0"}: "H100"}); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupStatsDay(ctx, 20261021, time.UTC); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupStatsDay(ctx, expiredDay, time.UTC); err != nil {
		t.Fatal(err)
	}
	// Prune the expired day's hourly rows (leaving only its daily rows).
	if _, err := st.RetainStats(ctx, now.Add(-time.Duration(r.StatsHourlyDays)*24*time.Hour).UnixMilli(), 20250101); err != nil {
		t.Fatal(err)
	}

	// Follower B has ONLY quality hours in its legacy local stats.db: one on
	// Oct 21 (kept) and one on expiredDay (40 days old -> must be skipped!).
	dirB := t.TempDir()
	localB, err := statsdb.Open(filepath.Join(dirB, "stats.db"))
	if err != nil {
		t.Fatal(err)
	}
	var qB rollup.Quality
	qB.Requests, qB.Completed = 5, 5
	if err := localB.AddQuality(ctx, map[rollup.QualityKey]rollup.Quality{
		{HourMS: hourMS, DeploymentID: dep.ID}:        qB,
		{HourMS: expiredHourMS, DeploymentID: dep.ID}: qB,
	}); err != nil {
		t.Fatal(err)
	}
	_ = localB.Close()

	followerB := newMemberOpsStats(t, st, dirB, &now)
	if !followerB.ImportLocalStats(ctx) {
		t.Fatal("followerB ImportLocalStats did not complete")
	}

	svc := &analytics.Service{
		Store: st, Stats: leaderA.Stats(), Retention: func() store.DataRetention { return store.DataRetentionFromOpsStats(leaderA.Retention()) },
		LiveSinceMS: expiredStart,
		Now:         func() time.Time { return now },
	}
	qRange := analytics.Query{FromMS: dayStart.UnixMilli(), ToMS: dayStart.Add(48 * time.Hour).UnixMilli(), Granularity: analytics.Day}

	// Immediately before re-rollup: BOTH Quality (3+5=8) AND GPUs (util_n=2, NOT 4!)
	// must return exact non-doubled numbers.
	qRes, err := svc.Quality(ctx, qRange, dep.ID)
	if err != nil || qRes.Totals.Requests != 8 {
		t.Fatalf("quality before re-rollup = %+v, %v (want 8)", qRes.Totals, err)
	}
	gRes, err := svc.GPUs(ctx, analytics.GPUQuery{Query: qRange, GroupBy: "gpu"})
	if err != nil || len(gRes.Cards) != 1 || gRes.Cards[0].UtilSamples != 2 || *gRes.Cards[0].UtilAvg != 50 {
		t.Fatalf("GPUs before re-rollup = %+v, %v (want util_samples=2, avg=50; not doubled)", gRes.Cards, err)
	}

	// Expired day (40 days old) MUST stay rolled and keep its daily row (3 requests)!
	if rolled, _ := st.StatsDayRolled(ctx, expiredDay); !rolled {
		t.Fatalf("expired day %d was invalidated by expired local hours", expiredDay)
	}
	expDaily, err := st.QualityAcrossTenants(ctx, store.StatsRange{Daily: true, From: int64(expiredDay), To: int64(expiredDay.Next())}, dep.ID)
	if err != nil || len(expDaily) != 1 || expDaily[0].Requests != 3 {
		t.Fatalf("expired day daily quality = %+v, %v (want preserved 3)", expDaily, err)
	}
}
