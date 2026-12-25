package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/opsstats"
	"gpuworks.ai/gpuworks/internal/server/replicated"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
)

func newTestOpsStats(t *testing.T, now *time.Time) (*opsstats.Service, *store.Store, *observability) {
	t.Helper()
	st := telemetryTestStore(t)
	ops, obs := newTestOpsStatsOn(t, now, st)
	return ops, st, obs
}

// newTestOpsStatsOn is newTestOpsStats over a store the test opened.
func newTestOpsStatsOn(t *testing.T, now *time.Time, st *store.Store) (*opsstats.Service, *observability) {
	t.Helper()
	dir := t.TempDir()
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
	t.Cleanup(func() { _ = ops.Stats().Close() })
	return ops, obs
}

func finished(dep, key uint, endedAt time.Time, prompt, cached int32) uxrecord.Request {
	return uxrecord.Request{
		ReceivedMS: endedAt.Add(-5 * time.Second).UnixMilli(), DeploymentID: dep, APIKeyID: key, UserID: 1, Source: uxrecord.SourceAPI,
		Stream: true, Status: 200, Outcome: uxrecord.OutcomeOK, FinishReason: "stop",
		FirstThinkMS: uxrecord.Unknown, FirstAnswerMS: 400, LastChunkMS: 4900, EndMS: 5000,
		Usage: true, PromptTokens: prompt, CachedTokens: cached, CompletionTokens: 100, ReasoningTokens: uxrecord.Unknown,
	}
}

func usageRows(t *testing.T, st *store.Store) []store.UsageHourly {
	t.Helper()
	var rows []store.UsageHourly
	if err := st.DB().Order("hour_ms").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

// A first start seeds the data retention from the configuration and starts
// live accumulation; requests become hour rows on a flush and day rows once
// their day has ended; the setting changes the stores at once.
func TestOpsStatsAccumulatesFlushesRollsUpAndRetains(t *testing.T) {
	shanghai, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2026, 10, 22, 10, 0, 0, 0, shanghai)
	ops, st, obs := newTestOpsStats(t, &now)
	ctx := context.Background()
	if r := ops.Retention(); r.MetricsHours != 72 || r.UsageDailyDays != 400 || r.TimeZone == "" {
		t.Fatalf("seeded retention = %+v", r)
	}
	r := ops.Retention()
	r.TimeZone = "Asia/Shanghai"
	if err := ops.SetRetention(r); err != nil {
		t.Fatal(err)
	}

	ops.ObserveRequest(finished(17, 3, now, 1000, 800))
	ops.ObserveRequest(finished(17, 3, now, 2000, -1))
	ops.ObserveRequest(finished(17, 0, now, 10, 0))
	if err := ops.FlushUsage(ctx, false); err != nil {
		t.Fatal(err)
	}
	rows := usageRows(t, st)
	if len(rows) != 2 || rows[0].HourMS != rollup.HourMS(now) {
		t.Fatalf("hour rows = %+v", rows)
	}
	var key3 store.UsageHourly
	for _, row := range rows {
		if row.APIKeyID == 3 {
			key3 = row
		}
	}
	if key3.Requests != 2 || key3.PromptTokens != 3000 || key3.CachedTokens != 800 || key3.CacheReportedPrompt != 1000 {
		t.Fatalf("key 3 = %+v", key3)
	}
	// Nothing new: no usage row, and the writer's row all the same, so
	// an hour nobody served still closes.
	now = now.Add(time.Minute)
	if err := ops.FlushUsage(ctx, false); err != nil || len(usageRows(t, st)) != 2 {
		t.Fatal("an empty flush added usage")
	}
	if writers, err := st.MeteringWriters(ctx); err != nil || len(writers) != 1 || writers[0].ID != ops.WriterID() || writers[0].LastFlushMS != now.UnixMilli() {
		t.Fatalf("writers after an empty flush = %+v, %v", writers, err)
	}

	// The card samples of an ingest batch, not the instance or other series.
	ops.ObserveSamples([]tsdb.Sample{
		{Metric: "gpuworks_gpu_utilization", Labels: map[string]string{"node": "n1", "gpu": "0", "gpu_uuid": "GPU-1"}, Value: 50, TimeMS: now.UnixMilli()},
		{Metric: "gpuworks_gpu_utilization", Labels: map[string]string{"node": "n1", "gpu": "0", "gpu_uuid": "GPU-1", "instance": "i"}, Value: 99, TimeMS: now.UnixMilli()},
		{Metric: "gpuworks_gpu_utilization", Labels: map[string]string{"node": "n1", "gpu": "x"}, Value: 99, TimeMS: now.UnixMilli()},
		{Metric: "gpuworks_node_cpu_busy_percent", Labels: map[string]string{"node": "n1"}, Value: 99, TimeMS: now.UnixMilli()},
	})
	if err := ops.FlushStats(ctx); err != nil {
		t.Fatal(err)
	}
	// The card's hour, and its node's and its model's, in the replicated store.
	if h, _, err := st.StatsRowCounts(ctx, store.StatsKindGPU); err != nil || h != 3 {
		t.Fatalf("gpu rows = %d %v", h, err)
	}
	if h, _, _ := st.StatsRowCounts(ctx, store.StatsKindQuality); h != 1 {
		t.Fatalf("quality rows = %d", h)
	}
	// GPU utilization switched off: its samples are not counted.
	r.GPU = false
	if err := ops.SetRetention(r); err != nil {
		t.Fatal(err)
	}
	ops.ObserveSamples([]tsdb.Sample{{Metric: "gpuworks_gpu_power_watts", Labels: map[string]string{"node": "n2", "gpu": "0"}, Value: 300, TimeMS: now.UnixMilli()}})
	if len(ops.TakeGPUs()) != 0 {
		t.Fatal("a switched-off statistic counted")
	}

	// The day has not ended: nothing rolls up. Past its end and the grace,
	// it does, once: this member's stats.db by every member's loop, the
	// replicated token usage and statistics only by the leader's.
	var usageThrough rollup.Day
	ops.RollupDays(ctx)
	ops.RollupUsageDays(ctx, &usageThrough)
	ops.RollupReplicatedStatsDays(ctx)
	if rolled, _ := st.UsageDayRolled(ctx, 20261022); rolled {
		t.Fatal("rolled up an unfinished day")
	}
	if rolled, _ := st.StatsDayRolled(ctx, 20261022); rolled {
		t.Fatal("rolled up an unfinished stats day")
	}
	now = time.Date(2026, 10, 23, 0, 6, 0, 0, shanghai)
	ops.RollupDays(ctx)
	if rolled, _ := st.UsageDayRolled(ctx, 20261022); rolled {
		t.Fatal("a member's own loop rolled up the replicated token usage")
	}
	if rolled, _ := st.StatsDayRolled(ctx, 20261022); rolled {
		t.Fatal("a member's own loop rolled up the replicated statistics")
	}
	ops.RollupUsageDays(ctx, &usageThrough)
	ops.RollupReplicatedStatsDays(ctx)
	if rolled, _ := st.UsageDayRolled(ctx, 20261022); !rolled || usageThrough != 20261022 {
		t.Fatalf("yesterday's token usage did not roll up on the leader: through %d", usageThrough)
	}
	if rolled, _ := st.StatsDayRolled(ctx, 20261022); !rolled {
		t.Fatal("yesterday's replicated statistics did not roll up on the leader")
	}
	if rolled, _ := ops.Stats().RolledDay(ctx, 20261022); !rolled {
		t.Fatal("yesterday's local statistics did not roll up")
	}
	var days []store.UsageDaily
	if err := st.DB().Find(&days).Error; err != nil || len(days) != 2 {
		t.Fatalf("day rows = %+v %v", days, err)
	}
	if ops.RolledThrough() != 20261022 {
		t.Fatalf("rolled through %d", ops.RolledThrough())
	}

	// The request log's bounds follow the setting at once.
	r.RequestLogDays, r.RequestLogMaxMB = 3, 1024
	if err := ops.SetRetention(r); err != nil {
		t.Fatal(err)
	}
	if age, bytes := obs.UX().Limits(); age != 3*24*time.Hour || bytes != 1024<<20 {
		t.Fatalf("request log limits = %v %d", age, bytes)
	}
	// An invalid value is refused and changes nothing.
	bad := r
	bad.UsageHourlyDays = 1
	var invalid *store.DataRetentionError
	if err := ops.SetRetention(bad); !errors.As(err, &invalid) || invalid.Field != "usage_hourly_days" || ops.Retention() != r {
		t.Fatalf("invalid setting = %v", err)
	}

	// Retention: 8 days later the hours are past 7 days; the days stay.
	r.UsageHourlyDays, r.StatsHourlyDays = 7, 7
	if err := ops.SetRetention(r); err != nil {
		t.Fatal(err)
	}
	now = now.AddDate(0, 0, 8)
	// This member's own stores are retained by every member; the replicated
	// token usage and statistics only by the leader's RetainUsage.
	ops.Retain(ctx)
	if left := usageRows(t, st); len(left) != 2 {
		t.Fatalf("a member's own retention pruned the replicated token usage: %+v", left)
	}
	if h, _, _ := st.StatsRowCounts(ctx, store.StatsKindQuality); h != 1 {
		t.Fatalf("a member's own retention pruned replicated quality: %d", h)
	}
	ops.RetainUsage(ctx)
	if left := usageRows(t, st); len(left) != 0 {
		t.Fatalf("hours left = %+v", left)
	}
	if h, d, _ := st.StatsRowCounts(ctx, store.StatsKindQuality); h != 0 || d != 1 {
		t.Fatalf("replicated quality after retention = %d hourly, %d daily", h, d)
	}
	if h, d, _ := st.StatsRowCounts(ctx, store.StatsKindGPU); h != 0 || d != 3 {
		t.Fatalf("replicated gpu after retention = %d hourly, %d daily", h, d)
	}
	if err := st.DB().Find(&days).Error; err != nil || len(days) != 2 {
		t.Fatalf("days after retention = %d", len(days))
	}
	last := ops.Passes()
	if last.RetainAt.IsZero() || last.RetainErr != "" || last.UsageRetainErr != "" || last.FlushAt.IsZero() || last.FlushErr != "" {
		t.Fatalf("passes = %+v", last)
	}
}

// The card time of a minute: whole cards count whole, a dGPU its memory
// share, a card of an offline node or owned elsewhere not at all.
func TestOpsStatsSamplesCardTime(t *testing.T) {
	now := time.Date(2026, 10, 22, 2, 0, 0, 0, time.UTC)
	ops, st, _ := newTestOpsStats(t, &now)
	node, err := st.RegisterNode("n1", store.HashToken("n1"), "n1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&store.Node{}).Where("id = ?", node.ID).Update("state", store.NodeStateOnline).Error; err != nil {
		t.Fatal(err)
	}
	for _, g := range []store.GPU{
		{NodeID: node.ID, Ident: "GPU-a", Name: "RTX 6000D", MemoryTotal: 84 << 30},
		{NodeID: node.ID, Ident: "GPU-b", Index: 1, Name: "RTX 6000D", MemoryTotal: 84 << 30},
		{NodeID: node.ID, Ident: "GPU-c", Index: 2, Name: "RTX 6000D", MemoryTotal: 84 << 30, Ownership: "passthrough"},
	} {
		g := g
		if err := st.DB().Create(&g).Error; err != nil {
			t.Fatal(err)
		}
	}
	whole, _ := createDeployment(st, &store.Deployment{Name: "whole", ServedName: "whole", State: store.DeployActive})
	dgpu, _ := createDeployment(st, &store.Deployment{Name: "dgpu", ServedName: "dgpu", State: store.DeployActive, VRAMLimitBytes: 21 << 30})
	for _, in := range []store.Instance{
		{UUID: "w", DeploymentID: whole.ID, NodeID: node.ID, State: "running", GPUIndexes: "[0]", GPUIdents: `["GPU-a"]`},
		{UUID: "d", DeploymentID: dgpu.ID, NodeID: node.ID, State: "running", GPUIndexes: "[1]", GPUIdents: `["GPU-b"]`},
	} {
		in := in
		if _, err := st.CreateInstance(&in); err != nil {
			t.Fatal(err)
		}
	}
	if err := ops.SampleGPUTime(t.Context(), now, time.Minute); err != nil {
		t.Fatal(err)
	}
	times, capacity := ops.TakeGPUTimes()
	hour := rollup.HourMS(now)
	if w := times[rollup.GPUTimeKey{HourMS: hour, DeploymentID: whole.ID, GPUModel: "RTX 6000D"}]; w.GPUSeconds != 60 || w.MaxInstances != 1 {
		t.Fatalf("whole = %+v", w)
	}
	if d := times[rollup.GPUTimeKey{HourMS: hour, DeploymentID: dgpu.ID, GPUModel: "RTX 6000D"}]; d.GPUSeconds != 15 || d.WholeGPUSeconds != 60 {
		t.Fatalf("dgpu = %+v", d)
	}
	if c := capacity[rollup.CapacityKey{HourMS: hour, GPUModel: "RTX 6000D"}]; c.TotalGPUSeconds != 120 || c.SchedulableGPUSeconds != 120 {
		t.Fatalf("capacity = %+v", c)
	}
	// Switched off: no read at all.
	r := ops.Retention()
	r.GPUTime = false
	if err := ops.SetRetention(r); err != nil {
		t.Fatal(err)
	}
	if err := ops.SampleGPUTime(t.Context(), now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if tt, _ := ops.TakeGPUTimes(); len(tt) != 0 {
		t.Fatal("a switched-off statistic sampled")
	}
}

// The fill out of the request log: requests that ended before live
// accumulation began, once; requests after it are left to live
// accumulation.
func TestOpsStatsBackfillsFromTheRequestLogOnce(t *testing.T) {
	now := time.Date(2026, 10, 22, 6, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	st := telemetryTestStore(t)
	obs, err := openObservability(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(obs.Close)
	// History the old release wrote: two days back and this morning.
	for _, at := range []time.Time{now.Add(-50 * time.Hour), now.Add(-2 * time.Hour), now.Add(-time.Hour)} {
		// ux.db weighs its own rows (1 unless it sampled); the weights
		// themselves are rollup's test.
		obs.UX().Observe(finished(17, 3, at, 1000, 500))
	}
	if err := obs.UX().Sync(); err != nil {
		t.Fatal(err)
	}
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
	t.Cleanup(func() { _ = ops.Stats().Close() })
	ops.SetClock(func() time.Time { return now })
	// A request the new release counts live, already in the log too.
	later := finished(17, 3, now.Add(time.Minute), 7, 0)
	obs.UX().Observe(later)
	_ = obs.UX().Sync()
	ctx := context.Background()
	ops.SetLiveSinceMS(now.UnixMilli())
	ops.Backfill(ctx)
	var total store.UsageCounts
	for _, row := range usageRows(t, st) {
		total.Requests += row.Requests
		total.PromptTokens += row.PromptTokens
	}
	if total.Requests != 3 || total.PromptTokens != 3000 {
		t.Fatalf("filled = %+v", total)
	}
	state, err := st.UsageRollupState(now)
	if err != nil || !state.BackfillDone {
		t.Fatalf("state = %+v %v", state, err)
	}
	if qState, err := st.StatsRollupState(ctx); err != nil || !qState.QualityBackfillDone {
		t.Fatalf("quality fill = %+v %v", qState, err)
	}
	// The finished days the fill touched are rolled up.
	if rolled, _ := st.UsageDayRolled(ctx, rollup.DayOf(now.Add(-50*time.Hour), ops.Location())); !rolled {
		t.Fatal("a filled usage day was not rolled up")
	}
	if rolled, _ := st.StatsDayRolled(ctx, rollup.DayOf(now.Add(-50*time.Hour), ops.Location())); !rolled {
		t.Fatal("a filled stats day was not rolled up")
	}
	// Again: nothing more.
	ops.Backfill(ctx)
	var again int64
	for _, row := range usageRows(t, st) {
		again += row.Requests
	}
	if again != 3 {
		t.Fatalf("a second fill added: %d", again)
	}
}

// A card held outside the platform counts as schedulable capacity only once
// an operator enabled scheduling on it (ADR 0068): the scheduler never
// chooses any other held card on its own, so counting one would report
// capacity it never uses. The decision is the operator's about the card, so
// neither the node's agent nor its partition backend changes the count.
func TestOpsStatsCountsAHeldCardAsSchedulableOnlyWhenAnOperatorEnabledIt(t *testing.T) {
	for _, tc := range []struct {
		name        string
		safety      int
		ready       bool
		enabled     bool
		schedulable float64
	}{
		{"enabled", proto.PartitionSafetyForeignTracked, true, true, 60},
		{"not enabled", proto.PartitionSafetyForeignTracked, true, false, 0},
		{"enabled, agent before foreign tracking", 1, true, true, 60},
		{"enabled, no ready partition backend", proto.PartitionSafetyForeignTracked, false, true, 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 10, 22, 2, 0, 0, 0, time.UTC)
			ops, st, _ := newTestOpsStats(t, &now)
			node, err := st.RegisterNode("n1", store.HashToken("n1"), "n1")
			if err != nil {
				t.Fatal(err)
			}
			updates := map[string]any{"state": store.NodeStateOnline, "gpu_vendor": "nvidia", "arch": "amd64", "os": "linux",
				"runtime_driver": "docker", "partition_safety_protocol": tc.safety}
			if tc.ready {
				index := 0
				probes, _ := json.Marshal([]proto.PartitionProbeResult{{Backend: accelerator.BackendNVIDIALogical, GPUIndex: &index, Status: proto.PartitionProbePassed}})
				assets, _ := json.Marshal([]proto.AssetReport{{Backend: accelerator.BackendNVIDIALogical, Root: "/assets", Files: []string{"libvgpu.so"}}})
				updates["partition_probes"], updates["partition_assets"] = string(probes), string(assets)
			}
			if err := st.DB().Model(&store.Node{}).Where("id = ?", node.ID).Updates(updates).Error; err != nil {
				t.Fatal(err)
			}
			held, _ := json.Marshal([]proto.CardProcess{{PID: 41235, Name: "python3", MemoryBytes: 62 << 30}})
			card := store.GPU{NodeID: node.ID, Index: 0, Ident: "GPU-h", UUID: "GPU-h", Name: "H20", Vendor: "nvidia", ArchID: "sm_90",
				ComputeCapability: "9.0", MemoryTotal: 140 << 30, ForeignProcesses: string(held)}
			if err := st.DB().Create(&card).Error; err != nil {
				t.Fatal(err)
			}
			if tc.enabled {
				if _, err := st.SetCardScheduling("n1", card.Ident, store.CardSchedulingSchedulable); err != nil {
					t.Fatal(err)
				}
			}
			if err := ops.SampleGPUTime(t.Context(), now, time.Minute); err != nil {
				t.Fatal(err)
			}
			_, capacity := ops.TakeGPUTimes()
			if c := capacity[rollup.CapacityKey{HourMS: rollup.HourMS(now), GPUModel: "H20"}]; c.TotalGPUSeconds != 60 || c.SchedulableGPUSeconds != tc.schedulable {
				t.Fatalf("capacity = %+v, want %v schedulable seconds", c, tc.schedulable)
			}
		})
	}
}

// A leader's token usage maintenance errors belong to its term: once the
// term ends they are no longer this member's to report.
func TestUsageMaintenanceErrorsEndWithTheTerm(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	ops, st, _ := newTestOpsStats(t, &now)
	// Force a leader-only retention error on a closed store, then verify
	// RunUsageMaintenance clears leader errors when the term ends.
	badCtx := context.Background()
	if err := st.DB().Exec(`ALTER TABLE usage_hourly RENAME TO usage_hourly_away`).Error; err != nil {
		t.Fatal(err)
	}
	ops.RetainUsage(badCtx)
	if ops.Passes().UsageRetainErr == "" {
		t.Fatal("expected usage retain error to be recorded")
	}
	if err := st.DB().Exec(`ALTER TABLE usage_hourly_away RENAME TO usage_hourly`).Error; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ops.RunUsageMaintenance(ctx)
	last := ops.Passes()
	if last.UsageRollupErr != "" || last.UsageRetainErr != "" {
		t.Fatalf("after the term: rollup %q retain %q", last.UsageRollupErr, last.UsageRetainErr)
	}
}
