package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/analytics"
	"gpuworks.ai/gpuworks/internal/server/opsstats"
	"gpuworks.ai/gpuworks/internal/server/replicated"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/schedactivity"
	"gpuworks.ai/gpuworks/internal/server/statsdb"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

type testMemberOps struct {
	*opsstats.Service
	sched *schedactivity.Service
}

func newMemberOpsStats(t *testing.T, st *store.Store, dir string, now *time.Time) *testMemberOps {
	t.Helper()
	obs, err := openObservability(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(obs.Close)
	repo := st.OpsStatsRepo()
	ops, err := opsstats.New(opsstats.Config{
		Settings:         replicated.NewGroup(slog.New(slog.DiscardHandler)),
		DataDir:          dir,
		MetricsRetention: 72 * time.Hour,
		Member:           repo,
		Term:             repo,
		Tokens:           repo,
		Obs:              obs,
		Log:              slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	ops.SetClock(func() time.Time { return *now })
	sched := newSchedulingActivity(st, st, ops)
	ops.SetScheduling(sched)
	t.Cleanup(func() { _ = ops.Stats().Close() })
	return &testMemberOps{Service: ops, sched: sched}
}

// Leader A ingests and rolls up quality, GPU utilization, token usage and
// scheduling activity for period T1, then steps down. Leader B starts with a
// completely fresh, empty local stats.db on the same replicated store and
// serves period T2 (including events in the SAME hour as T1 and the next hour).
// Queries served on Leader B must return the exact combined T1 + T2 history
// while Leader B's local stats.db holds zero replicated stats rows and keeps
// analytics card time independent.
func TestLeaderFailoverContinuityWithFreshLocalStatsDB(t *testing.T) {
	ctx := context.Background()
	st := telemetryTestStore(t)
	node, err := st.RegisterNode("node-a", store.HashToken("tok"), "gpu-node-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&store.Node{}).Where("id = ?", node.ID).Update("state", store.NodeStateOnline).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Create(&store.GPU{NodeID: node.ID, Index: 0, Ident: "GPU-0", UUID: "GPU-0", Name: "H100"}).Error; err != nil {
		t.Fatal(err)
	}
	dep := &store.Deployment{ModelID: 1, Name: "glm", ServedName: "zai/GLM", Engine: "vllm", Sleepable: true, State: store.DeployActive}
	dep.YieldPolicy = yieldpolicy.Anytime
	dep, err = createDeployment(st, dep)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateInstance(&store.Instance{UUID: "inst-1", DeploymentID: dep.ID, NodeID: node.ID, State: "running", GPUIndexes: "[0]", GPUIdents: `["GPU-0"]`}); err != nil {
		t.Fatal(err)
	}

	// Period T1 on Leader A: Oct 21 22:15 UTC (yesterday) and Oct 22 09:15 UTC (today).
	nowA := time.Date(2026, 10, 21, 22, 15, 0, 0, time.UTC)
	dirA := t.TempDir()
	leaderA := newMemberOpsStats(t, st, dirA, &nowA)
	r := leaderA.Retention()
	r.TimeZone = "UTC"
	if err := leaderA.SetRetention(r); err != nil {
		t.Fatal(err)
	}

	leaderA.ReplayScheduling(ctx)
	// T1 day 1 (Oct 21 22:00 hour): 2 requests, 2 GPU samples, 1 scheduling event.
	leaderA.ObserveRequest(finished(dep.ID, 0, nowA, 1000, 200))
	leaderA.ObserveRequest(finished(dep.ID, 0, nowA.Add(time.Minute), 1500, 300))
	leaderA.ObserveSamples([]tsdb.Sample{
		{Metric: "gpuworks_gpu_utilization", Labels: map[string]string{"node": node.UUID, "gpu": "0", "gpu_uuid": "GPU-0"}, Value: 40, TimeMS: nowA.UnixMilli()},
		{Metric: "gpuworks_gpu_utilization", Labels: map[string]string{"node": node.UUID, "gpu": "0", "gpu_uuid": "GPU-0"}, Value: 60, TimeMS: nowA.Add(time.Minute).UnixMilli()},
	})
	if err := st.DB().Create(&store.InstanceEvent{
		DeploymentID: dep.ID, Kind: store.EventKindSchedule, Code: store.EventDeploymentUnschedulable, Data: "{}", CreatedAt: nowA,
	}).Error; err != nil {
		t.Fatal(err)
	}
	// Also record local analytics card time on Leader A (stays local to stats.db A).
	if err := leaderA.Stats().AddGPUTime(ctx, map[rollup.GPUTimeKey]rollup.GPUTime{
		{HourMS: rollup.HourMS(nowA), DeploymentID: dep.ID, GPUModel: "H100"}: {GPUSeconds: 3600, WholeGPUSeconds: 3600, InstanceSeconds: 3600, MaxInstances: 1},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := leaderA.FlushUsage(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err := leaderA.FlushStats(ctx); err != nil {
		t.Fatal(err)
	}
	// Advance to Oct 22 09:15 UTC: Leader A rolls up Oct 21 and ingests partial T1 in 09:00 hour.
	nowA = time.Date(2026, 10, 22, 9, 15, 0, 0, time.UTC)
	var usageThrough rollup.Day
	leaderA.ReplayScheduling(ctx) // pick up the manually inserted Oct 21 event
	if err := leaderA.sched.Flush(ctx, false); err != nil {
		t.Fatal(err)
	}
	leaderA.RollupUsageDays(ctx, &usageThrough)
	leaderA.RollupReplicatedStatsDays(ctx)
	if rolled, _ := st.StatsDayRolled(ctx, 20261021); !rolled {
		t.Fatal("Leader A did not roll up Oct 21")
	}

	// Partial hour 09:00 on Leader A before step-down (NOT yet flushed until TermEndFlush!).
	leaderA.ObserveRequest(finished(dep.ID, 0, nowA, 2000, 500))
	leaderA.ObserveSamples([]tsdb.Sample{
		{Metric: "gpuworks_gpu_utilization", Labels: map[string]string{"node": node.UUID, "gpu": "0", "gpu_uuid": "GPU-0"}, Value: 80, TimeMS: nowA.UnixMilli()},
	})
	if err := st.DB().Create(&store.InstanceEvent{
		DeploymentID: dep.ID, Kind: store.EventKindAutomation, Code: "AUTO_SLEEP",
		Data: `{"trigger":"preempt","reason":"idle","for_deployment":99,"instances":["inst-1"]}`, CreatedAt: nowA,
	}).Error; err != nil {
		t.Fatal(err)
	}
	// Step down Leader A: final usage flush + term-end flush land the remaining delta.
	if err := leaderA.FlushUsage(ctx, true); err != nil {
		t.Fatal(err)
	}
	leaderA.TermEndFlush()

	// Leader B starts with a BRAND-NEW EMPTY dirB (fresh empty stats.db!) on the SAME store.
	nowB := time.Date(2026, 10, 22, 9, 40, 0, 0, time.UTC)
	dirB := t.TempDir()
	leaderB := newMemberOpsStats(t, st, dirB, &nowB)
	leaderB.ReplayScheduling(ctx)

	// Period T2 on Leader B: same 09:00 hour + 10:00 hour.
	leaderB.ObserveRequest(finished(dep.ID, 0, nowB, 3000, 1000))
	leaderB.ObserveSamples([]tsdb.Sample{
		{Metric: "gpuworks_gpu_utilization", Labels: map[string]string{"node": node.UUID, "gpu": "0", "gpu_uuid": "GPU-0"}, Value: 20, TimeMS: nowB.UnixMilli()},
	})
	if err := st.DB().Create(&store.InstanceEvent{
		DeploymentID: dep.ID, Kind: store.EventKindSchedule, Code: store.EventDeploymentUnschedulable, Data: "{}", CreatedAt: nowB,
	}).Error; err != nil {
		t.Fatal(err)
	}
	nowB = time.Date(2026, 10, 22, 10, 10, 0, 0, time.UTC)
	leaderB.ObserveRequest(finished(dep.ID, 0, nowB, 4000, 0))
	leaderB.ObserveSamples([]tsdb.Sample{
		{Metric: "gpuworks_gpu_utilization", Labels: map[string]string{"node": node.UUID, "gpu": "0", "gpu_uuid": "GPU-0"}, Value: 100, TimeMS: nowB.UnixMilli()},
	})
	if err := leaderB.FlushUsage(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err := leaderB.FlushStats(ctx); err != nil {
		t.Fatal(err)
	}
	// Refresh scheduling tracker on B so the manually created DB event is observed.
	leaderB.ReplayScheduling(ctx)
	if err := leaderB.sched.Flush(ctx, true); err != nil {
		t.Fatal(err)
	}

	// Verify Leader B's local stats.db holds ZERO quality, GPU, or scheduling rows.
	for _, kind := range []statsdb.Kind{statsdb.KindQuality, statsdb.KindGPU, statsdb.KindScheduling} {
		if h, d, err := leaderB.Stats().RowCount(ctx, kind); err != nil || h != 0 || d != 0 {
			t.Fatalf("Leader B local stats.db %s = %d/%d (%v), want 0/0", kind, h, d, err)
		}
	}

	// Query analytics.Service on Leader B across T1 + T2 (Oct 21 00:00 .. Oct 23 00:00).
	svcB := &analytics.Service{
		Store: st, Stats: leaderB.Stats(), Retention: func() store.DataRetention { return store.DataRetentionFromOpsStats(leaderB.Retention()) },
		LiveSinceMS: time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC).UnixMilli(),
		Now:         func() time.Time { return nowB },
	}
	fromMS := time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC).UnixMilli()
	toMS := time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC).UnixMilli()

	// 1) Service quality: Oct 21 (2 reqs rolled up) + Oct 22 09:00 (1 A + 1 B) + Oct 22 10:00 (1 B) = 5 reqs.
	qual, err := svcB.Quality(ctx, analytics.Query{FromMS: fromMS, ToMS: toMS, Granularity: analytics.Day}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if qual.Totals.Requests != 5 || len(qual.Series) != 2 || qual.Series[0].Requests != 2 || qual.Series[1].Requests != 3 {
		t.Fatalf("Leader B quality = totals:%+v series:%+v", qual.Totals, qual.Series)
	}

	// 2) GPU utilization: 5 samples total (40, 60 on Oct 21; 80, 20, 100 on Oct 22 => avg 60, max 100).
	gpus, err := svcB.GPUs(ctx, analytics.GPUQuery{Query: analytics.Query{FromMS: fromMS, ToMS: toMS, Granularity: analytics.Day}, GroupBy: "gpu"})
	if err != nil {
		t.Fatal(err)
	}
	if len(gpus.Cards) != 1 || gpus.Cards[0].UtilSamples != 5 || *gpus.Cards[0].UtilAvg != 60 || *gpus.Cards[0].UtilMax != 100 {
		t.Fatalf("Leader B GPUs = %+v", gpus.Cards)
	}

	// 3) Token usage: 5 requests, prompt tokens 1000+1500+2000+3000+4000 = 11500.
	usage, err := svcB.Usage(ctx, analytics.Query{FromMS: fromMS, ToMS: toMS, Granularity: analytics.Day}, analytics.UsageFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if usage.Totals.Requests != 5 || usage.Totals.PromptTokens != 11500 {
		t.Fatalf("Leader B usage = %+v", usage.Totals)
	}

	// 4) Scheduling activity on Leader B over 48h: queued=2 (1 on Oct 21 + 1 on Oct 22 09:40), idle_yield=1 (Oct 22 09:15).
	act, err := leaderB.sched.Activity(ctx, time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC), nowB.Add(time.Hour), time.Hour, 10)
	if err != nil {
		t.Fatal(err)
	}
	byReason := map[string]int64{}
	for _, rr := range act.Reasons {
		byReason[rr.Key] = rr.Count
	}
	if byReason[string(store.ActivityQueued)] != 2 || byReason[string(store.ActivityIdleYield)] != 1 {
		t.Fatalf("Leader B scheduling reasons = %+v, want queued=2 idle_yield=1", byReason)
	}

	// 5) Analytics card time stayed local to Leader A's stats.db (Leader B's is empty).
	gtB, err := svcB.GPUTime(ctx, analytics.Query{FromMS: fromMS, ToMS: toMS, Granularity: analytics.Day}, 0)
	if err != nil || len(gtB.Rows) != 0 {
		t.Fatalf("Leader B local GPUTime = %+v, %v (want empty)", gtB.Rows, err)
	}
}

// Scheduling replay and flush on a new leader never overwrite hours strictly
// before EventRetentionCutoffHour, while combining split events within a
// post-cutoff hour idempotently.
func TestSchedulingHandoverRespectsEventRetentionCutoff(t *testing.T) {
	ctx := context.Background()
	st := telemetryTestStore(t)
	dep, err := createDeployment(st, &store.Deployment{ModelID: 1, Name: "d", ServedName: "d", Engine: "vllm", State: store.DeployActive})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 22, 12, 30, 0, 0, time.UTC)

	// Seed two events, then delete ID=1 so MIN(id) > 1 and cutoff = nextWholeHour(10:15) = 11:00.
	if err := st.DB().Create(&[]store.InstanceEvent{
		{DeploymentID: dep.ID, Kind: store.EventKindSchedule, Code: store.EventDeploymentUnschedulable, Data: "{}", CreatedAt: time.Date(2026, 10, 22, 8, 0, 0, 0, time.UTC)},
		{DeploymentID: dep.ID, Kind: store.EventKindSchedule, Code: store.EventDeploymentUnschedulable, Data: "{}", CreatedAt: time.Date(2026, 10, 22, 10, 15, 0, 0, time.UTC)},
		{DeploymentID: dep.ID, Kind: store.EventKindSchedule, Code: store.EventDeploymentUnschedulable, Data: "{}", CreatedAt: time.Date(2026, 10, 22, 11, 10, 0, 0, time.UTC)},
		{DeploymentID: dep.ID, Kind: store.EventKindSchedule, Code: store.EventDeploymentUnschedulable, Data: "{}", CreatedAt: time.Date(2026, 10, 22, 11, 45, 0, 0, time.UTC)},
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Where("id = ?", 1).Delete(&store.InstanceEvent{}).Error; err != nil {
		t.Fatal(err)
	}

	// Pre-cutoff hour 10:00 already holds preserved count 77 in the replicated store.
	preCutoffHour := time.Date(2026, 10, 22, 10, 0, 0, 0, time.UTC).UnixMilli()
	postCutoffHour := time.Date(2026, 10, 22, 11, 0, 0, 0, time.UTC).UnixMilli()
	if err := st.ReplaceSchedulingHours(ctx, []store.SchedulingHour{{
		HourMS:  preCutoffHour,
		Reasons: map[string]int64{string(store.ActivityQueued): 77},
	}}); err != nil {
		t.Fatal(err)
	}

	leaderB := newMemberOpsStats(t, st, t.TempDir(), &now)
	leaderB.ReplayScheduling(ctx)
	if err := leaderB.sched.Flush(ctx, true); err != nil {
		t.Fatal(err)
	}

	// Pre-cutoff hour 10:00 MUST keep 77 (not overwritten by incomplete event log).
	pre, err := st.SchedulingReasons(ctx, store.StatsRange{From: preCutoffHour, To: postCutoffHour})
	if err != nil || len(pre) != 1 || pre[0].Events != 77 {
		t.Fatalf("pre-cutoff hour = %+v, %v (want preserved 77)", pre, err)
	}
	// Post-cutoff hour 11:00 has both events (11:10 + 11:45 = 2).
	post, err := st.SchedulingReasons(ctx, store.StatsRange{From: postCutoffHour, To: postCutoffHour + 3_600_000})
	if err != nil || len(post) != 1 || post[0].Events != 2 {
		t.Fatalf("post-cutoff hour = %+v, %v (want 2)", post, err)
	}
}

// Unknown-outcome stats writes in opsStats resolve cleanly on the next
// flushUsage or flushStats without double-counting, while pre-commit failures
// (ErrStatsWriteRolledBack) give deltas back for retry.
func TestOpsStatsUnknownOutcomeStatsWriteNeverDoubleCounts(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 22, 10, 0, 0, 0, time.UTC)
	ops, st, _ := newTestOpsStats(t, &now)

	// 1) Transport error AFTER FlushStats actually committed.
	_, realWrite := ops.TokenWriters()
	ops.SetTokenWriters(nil, func(ctx context.Context, f opsstats.StatsFlush) (opsstats.StatsFlushResult, error) {
		res, err := realWrite(ctx, f)
		if err != nil {
			return res, err
		}
		return res, errors.New("connection reset after commit")
	})
	ops.ObserveRequest(finished(17, 0, now, 500, 0))
	ops.ObserveSamples([]tsdb.Sample{{
		Metric: "gpuworks_gpu_utilization", Labels: map[string]string{"node": "n1", "gpu": "0", "gpu_uuid": "g0"}, Value: 50, TimeMS: now.UnixMilli(),
	}})
	if err := ops.FlushStats(ctx); err == nil {
		t.Fatal("expected injected post-commit error")
	}
	// Restore healthy transport; next 1-minute FlushUsage resolves pendingStats
	// against last_flush_ms and MUST NOT double-count!
	ops.SetTokenWriters(nil, realWrite)
	now = now.Add(time.Minute)
	if err := ops.FlushUsage(ctx, false); err != nil {
		t.Fatal(err)
	}
	qRows, err := st.QualityAcrossTenants(ctx, store.StatsRange{From: rollup.HourMS(now), To: rollup.HourMS(now) + 3_600_000}, 17)
	if err != nil || len(qRows) != 1 || qRows[0].Requests != 1 {
		t.Fatalf("quality after unknown-outcome commit = %+v, %v (want 1)", qRows, err)
	}
	cards, err := st.GPUCards(ctx, store.StatsRange{From: rollup.HourMS(now), To: rollup.HourMS(now) + 3_600_000}, store.GPUFilter{})
	if err != nil || len(cards) != 1 || cards[0].UtilN != 1 {
		t.Fatalf("gpu after unknown-outcome commit = %+v, %v (want util_n=1)", cards, err)
	}

	// 2) Pre-commit failure (ErrStatsWriteRolledBack): delta returns to accumulators
	// and is written once on the next FlushStats.
	ops.SetTokenWriters(nil, func(context.Context, opsstats.StatsFlush) (opsstats.StatsFlushResult, error) {
		return opsstats.StatsFlushResult{}, opsstats.ErrStatsWriteRolledBack
	})
	ops.ObserveRequest(finished(17, 0, now, 600, 0))
	if err := ops.FlushStats(ctx); err == nil {
		t.Fatal("expected rolled-back error")
	}
	ops.SetTokenWriters(nil, realWrite)
	now = now.Add(time.Minute)
	if err := ops.FlushStats(ctx); err != nil {
		t.Fatal(err)
	}
	qRows, err = st.QualityAcrossTenants(ctx, store.StatsRange{From: rollup.HourMS(now), To: rollup.HourMS(now) + 3_600_000}, 17)
	if err != nil || len(qRows) != 1 || qRows[0].Requests != 2 {
		t.Fatalf("quality after rolled-back retry = %+v, %v (want 2)", qRows, err)
	}
}

// One-time import from 3 separate member-local stats.db files:
//   - quality & GPU hours sum across all 3 members;
//   - pre-cutoff scheduling hours take MAX across members and set SchedMergedBeforeMS;
//   - post-cutoff scheduling hours are NOT imported from stats.db (leader recomputes them
//     from instance_events via RecomputeHistory);
//   - gpu_time is NEVER imported;
//   - affected stats_rolled_days are invalidated and re-rolled;
//   - restarting a member never imports its stats.db a second time.
func TestOneTimeLocalStatsImportAcrossMembersAndLeaderRecompute(t *testing.T) {
	ctx := context.Background()
	st := telemetryTestStore(t)
	dep, err := createDeployment(st, &store.Deployment{ModelID: 1, Name: "d", ServedName: "d", Engine: "vllm", State: store.DeployActive})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)

	// Make MIN(id) > 1 on Oct 20 06:30 so eventRetentionCutoffHour = Oct 20 07:00 UTC.
	if err := st.DB().Create(&[]store.InstanceEvent{
		{DeploymentID: dep.ID, Kind: store.EventKindSchedule, Code: store.EventDeploymentUnschedulable, Data: "{}", CreatedAt: time.Date(2026, 10, 18, 1, 0, 0, 0, time.UTC)},
		{DeploymentID: dep.ID, Kind: store.EventKindSchedule, Code: store.EventDeploymentUnschedulable, Data: "{}", CreatedAt: time.Date(2026, 10, 20, 6, 30, 0, 0, time.UTC)},
		// Post-cutoff historical events on Oct 20 10:00 (2 events) for leader recomputation.
		{DeploymentID: dep.ID, Kind: store.EventKindSchedule, Code: store.EventDeploymentUnschedulable, Data: "{}", CreatedAt: time.Date(2026, 10, 20, 10, 10, 0, 0, time.UTC)},
		{DeploymentID: dep.ID, Kind: store.EventKindSchedule, Code: store.EventDeploymentUnschedulable, Data: "{}", CreatedAt: time.Date(2026, 10, 20, 10, 20, 0, 0, time.UTC)},
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Where("id = ?", 1).Delete(&store.InstanceEvent{}).Error; err != nil {
		t.Fatal(err)
	}
	// Mark upgrade state as needing leader scheduling recomputation, and pre-mark
	// Oct 19 as rolled so we verify import invalidates stats_rolled_days.
	if err := st.DB().Model(&store.StatsRollupState{}).Where("id = 1").Update("sched_recompute_done", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Create(&store.StatsRolledDay{Day: 20261019}).Error; err != nil {
		t.Fatal(err)
	}

	preCutoffHour := time.Date(2026, 10, 19, 14, 0, 0, 0, time.UTC).UnixMilli()
	postCutoffHour := time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC).UnixMilli()

	// Seed 3 member-local stats.db files with different counts.
	dirs := []string{t.TempDir(), t.TempDir(), t.TempDir()}
	schedPreCounts := []int64{4, 11, 7}
	for i, dir := range dirs {
		local, err := statsdb.Open(filepath.Join(dir, "stats.db"))
		if err != nil {
			t.Fatal(err)
		}
		var q rollup.Quality
		q.Requests, q.Completed = int64(i+1), int64(i+1) // 1 + 2 + 3 = 6
		if err := local.AddQuality(ctx, map[rollup.QualityKey]rollup.Quality{
			{HourMS: preCutoffHour, DeploymentID: dep.ID}: q,
		}); err != nil {
			t.Fatal(err)
		}
		if err := local.AddGPUs(ctx, map[rollup.GPUKey]rollup.GPU{
			{HourMS: preCutoffHour, NodeUUID: "n1", GPUIndex: 0, GPUUUID: "g0"}: {UtilSum: float64(10 * (i + 1)), UtilN: 1, UtilMax: float64(10 * (i + 1))},
		}, map[rollup.GPUKey]string{{NodeUUID: "n1", GPUIndex: 0, GPUUUID: "g0"}: "H100"}); err != nil {
			t.Fatal(err)
		}
		if err := local.ReplaceSchedulingHours(ctx, []statsdb.SchedulingHour{
			{HourMS: preCutoffHour, Reasons: map[string]int64{string(store.ActivityQueued): schedPreCounts[i]}},
			// Post-cutoff row with bogus count 999 MUST NOT be imported from stats.db!
			{HourMS: postCutoffHour, Reasons: map[string]int64{string(store.ActivityQueued): 999}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := local.AddGPUTime(ctx, map[rollup.GPUTimeKey]rollup.GPUTime{
			{HourMS: preCutoffHour, DeploymentID: dep.ID, GPUModel: "H100"}: {GPUSeconds: 1800},
		}, nil); err != nil {
			t.Fatal(err)
		}
		_ = local.Close()
	}

	// Run one-time import on all 3 members.
	var members []*testMemberOps
	for _, dir := range dirs {
		m := newMemberOpsStats(t, st, dir, &now)
		r := m.Retention()
		r.TimeZone = "UTC"
		_ = m.SetRetention(r)
		m.ImportLocalStats(ctx)
		members = append(members, m)
	}

	// Quality summed across all 3 members: 1 + 2 + 3 = 6.
	qRows, err := st.QualityAcrossTenants(ctx, store.StatsRange{From: preCutoffHour, To: preCutoffHour + 3_600_000}, dep.ID)
	if err != nil || len(qRows) != 1 || qRows[0].Requests != 6 {
		t.Fatalf("imported quality = %+v, %v (want 6)", qRows, err)
	}
	// GPU summed across all 3 members: util_sum = 10+20+30 = 60, util_n = 3, util_max = 30.
	cards, err := st.GPUCards(ctx, store.StatsRange{From: preCutoffHour, To: preCutoffHour + 3_600_000}, store.GPUFilter{})
	if err != nil || len(cards) != 1 || cards[0].UtilN != 3 || cards[0].UtilSum != 60 || cards[0].UtilMax != 30 {
		t.Fatalf("imported GPUs = %+v, %v", cards, err)
	}
	// Pre-cutoff scheduling took MAX(4, 11, 7) = 11.
	preSched, err := st.SchedulingReasons(ctx, store.StatsRange{From: preCutoffHour, To: preCutoffHour + 3_600_000})
	if err != nil || len(preSched) != 1 || preSched[0].Events != 11 {
		t.Fatalf("imported pre-cutoff scheduling = %+v, %v (want MAX=11)", preSched, err)
	}
	// Post-cutoff bogus count 999 was NOT imported from stats.db.
	postSched, err := st.SchedulingReasons(ctx, store.StatsRange{From: postCutoffHour, To: postCutoffHour + 3_600_000})
	if err != nil || len(postSched) != 0 {
		t.Fatalf("post-cutoff scheduling should not be imported from stats.db: %+v, %v", postSched, err)
	}
	// StatsRollupState recorded SchedMergedBeforeMS = Oct 20 07:00 UTC.
	state, err := st.StatsRollupState(ctx)
	wantCutoff := time.Date(2026, 10, 20, 7, 0, 0, 0, time.UTC).UnixMilli()
	if err != nil || state.SchedMergedBeforeMS != wantCutoff || state.SchedRecomputeDone {
		t.Fatalf("state after import = %+v, %v", state, err)
	}
	// Oct 19 was invalidated from stats_rolled_days so leader re-rolls it.
	if rolled, _ := st.StatsDayRolled(ctx, 20261019); rolled {
		t.Fatal("import did not invalidate stats_rolled_days for Oct 19")
	}

	// Leader recomputes post-cutoff scheduling history from instance_events and
	// re-rolls affected days.
	if err := members[0].sched.RecomputeHistory(ctx, time.UTC); err != nil {
		t.Fatal(err)
	}
	postSched, err = st.SchedulingReasons(ctx, store.StatsRange{From: postCutoffHour, To: postCutoffHour + 3_600_000})
	if err != nil || len(postSched) != 1 || postSched[0].Events != 2 {
		t.Fatalf("recomputed post-cutoff scheduling = %+v, %v (want 2)", postSched, err)
	}
	if state, _ = st.StatsRollupState(ctx); !state.SchedRecomputeDone {
		t.Fatalf("SchedRecomputeDone = false after RecomputeHistory: %+v", state)
	}
	// Pre-cutoff hour 14:00 on Oct 19 was untouched by RecomputeHistory (still 11).
	preSched, _ = st.SchedulingReasons(ctx, store.StatsRange{From: preCutoffHour, To: preCutoffHour + 3_600_000})
	if len(preSched) != 1 || preSched[0].Events != 11 {
		t.Fatalf("pre-cutoff scheduling altered by recompute: %+v", preSched)
	}
	// Leader rolls up Oct 19 again; daily rows now reflect the full sum across all 3 members.
	members[0].RollupReplicatedStatsDays(ctx)
	if rolled, _ := st.StatsDayRolled(ctx, 20261019); !rolled {
		t.Fatal("Oct 19 was not re-rolled by leader")
	}
	dailyQ, _ := st.QualityAcrossTenants(ctx, store.StatsRange{Daily: true, From: 20261019, To: 20261020}, dep.ID)
	if len(dailyQ) != 1 || dailyQ[0].Requests != 6 {
		t.Fatalf("re-rolled Oct 19 daily quality = %+v", dailyQ)
	}

	// Restarting member 0 (calling ImportLocalStats again) is a no-op: no double-count!
	members[0].ImportLocalStats(ctx)
	qRows, _ = st.QualityAcrossTenants(ctx, store.StatsRange{From: preCutoffHour, To: preCutoffHour + 3_600_000}, dep.ID)
	if len(qRows) != 1 || qRows[0].Requests != 6 {
		t.Fatalf("second import double-counted quality: %+v", qRows)
	}
}
