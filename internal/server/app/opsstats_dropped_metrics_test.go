package app

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/opsstats"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
)

func queryDroppedStatsSeries(t *testing.T, obs *observability, matchers map[string]string, from, to time.Time) []tsdb.Series {
	t.Helper()
	// Drain queued batches synchronously into local metrics.db.
	cctx, cancel := context.WithCancel(t.Context())
	cancel()
	obs.RunMetrics(cctx)
	series, err := obs.TSDB().QueryRange(opsstats.MetricStatsRowsDroppedTotal, matchers, from.UnixMilli(), to.UnixMilli(), 1000)
	if err != nil {
		t.Fatalf("query %s: %v", opsstats.MetricStatsRowsDroppedTotal, err)
	}
	return series
}

// GWKS-1140: when no replicated statistics rows are dropped (including during
// a temporary majority loss where writes roll back or remain pending and later
// succeed), no gpuworks_stats_rows_dropped_total samples are emitted and no
// accumulated deltas are lost. When rows are dropped (term-end final flush
// failure -> reason="unwritten", or forgotten writer row -> reason="forgotten"),
// each cumulative counter emits one sample per change to local metrics.db and
// never re-emits unchanged totals.
func TestOpsStatsDroppedRowsEmitsCumulativeMetricOnlyOnChange(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	ops, st, obs := newTestOpsStats(t, &now)
	ctx := t.Context()

	dep, err := createDeployment(st, &store.Deployment{ModelID: 1, Name: "dropped-metrics-dep", ServedName: "dropped-metrics-dep", Engine: "vllm", State: store.DeployActive})
	if err != nil {
		t.Fatal(err)
	}
	ops.SetMemberID(func() int64 { return 2 })

	// 1) Normal successful flushes emit zero dropped-row samples.
	ops.ObserveRequest(finished(dep.ID, 1, now.Add(time.Minute), 100, 0))
	if err := ops.FlushReplicatedStats(ctx, false, false); err != nil {
		t.Fatalf("initial flushReplicatedStats: %v", err)
	}
	if err := ops.FlushUsage(ctx, false); err != nil {
		t.Fatalf("initial flushUsage: %v", err)
	}
	if got := queryDroppedStatsSeries(t, obs, nil, now.Add(-time.Hour), now.Add(time.Hour)); len(got) != 0 {
		t.Fatalf("normal flushes emitted dropped series: %+v", got)
	}

	// 2) Temporary majority loss (dropOnFail=false): failed write rolls back
	// without dropping, emits zero samples, and delivers all rows once majority
	// returns.
	_, realStatsWrite := ops.TokenWriters()
	ops.SetTokenWriters(nil, func(context.Context, opsstats.StatsFlush) (opsstats.StatsFlushResult, error) {
		return opsstats.StatsFlushResult{}, fmt.Errorf("%w: no leader", opsstats.ErrStatsWriteRolledBack)
	})
	ops.ObserveRequest(finished(dep.ID, 1, now.Add(2*time.Minute), 120, 0))
	if err := ops.FlushReplicatedStats(ctx, false, false); err == nil {
		t.Fatal("expected rollback error during majority loss")
	}
	if got := queryDroppedStatsSeries(t, obs, nil, now.Add(-time.Hour), now.Add(time.Hour)); len(got) != 0 {
		t.Fatalf("recoverable majority loss emitted dropped series: %+v", got)
	}
	ops.SetTokenWriters(nil, realStatsWrite)
	if err := ops.FlushReplicatedStats(ctx, false, false); err != nil {
		t.Fatalf("recovery flush after majority loss: %v", err)
	}
	if got := queryDroppedStatsSeries(t, obs, nil, now.Add(-time.Hour), now.Add(time.Hour)); len(got) != 0 {
		t.Fatalf("recovery flush emitted dropped series: %+v", got)
	}

	// 3) Term-end flush fails while majority is lost (dropOnFail=true): emits
	// one cumulative sample for reason="unwritten" to local metrics.db (which
	// does not depend on main-DB majority).
	now = now.Add(5 * time.Minute)
	ops.SetTokenWriters(nil, func(context.Context, opsstats.StatsFlush) (opsstats.StatsFlushResult, error) {
		return opsstats.StatsFlushResult{}, fmt.Errorf("%w: majority lost", opsstats.ErrStatsWriteRolledBack)
	})
	ops.ObserveRequest(finished(dep.ID, 1, now, 80, 0))
	ops.ObserveSamples([]tsdb.Sample{{
		Metric: "gpuworks_gpu_utilization",
		Labels: map[string]string{"node": "n-1", "gpu": "0", "gpu_uuid": "GPU-1"},
		Value:  65,
		TimeMS: now.UnixMilli(),
	}})
	if err := ops.FlushReplicatedStats(ctx, false, true); err == nil {
		t.Fatal("expected term-end drop error")
	}

	unwrittenSeries := queryDroppedStatsSeries(t, obs, map[string]string{"node": "server", "reason": opsstats.StatsDropReasonUnwritten, "member": "2"}, now.Add(-time.Hour), now.Add(time.Hour))
	if len(unwrittenSeries) != 1 || len(unwrittenSeries[0].Points) != 1 || unwrittenSeries[0].Points[0].Value != 2 {
		t.Fatalf("after first unwritten drop: series = %+v, want 1 series with 1 point of value 2", unwrittenSeries)
	}

	// Subsequent successful flushes with no new drops must NOT re-emit samples.
	now = now.Add(time.Minute)
	ops.SetTokenWriters(nil, realStatsWrite)
	ops.ObserveRequest(finished(dep.ID, 1, now, 90, 0))
	if err := ops.FlushReplicatedStats(ctx, false, false); err != nil {
		t.Fatalf("healthy flush after drop: %v", err)
	}
	unwrittenSeries = queryDroppedStatsSeries(t, obs, map[string]string{"reason": opsstats.StatsDropReasonUnwritten}, now.Add(-time.Hour), now.Add(time.Hour))
	if len(unwrittenSeries) != 1 || len(unwrittenSeries[0].Points) != 1 {
		t.Fatalf("unchanged drop count re-emitted sample: %+v", unwrittenSeries)
	}

	// A second unwritten drop emits the new cumulative total (3) once.
	now = now.Add(time.Minute)
	ops.SetTokenWriters(nil, func(context.Context, opsstats.StatsFlush) (opsstats.StatsFlushResult, error) {
		return opsstats.StatsFlushResult{}, errors.New("unknown commit outcome")
	})
	ops.ObserveRequest(finished(dep.ID, 1, now, 70, 0))
	if err := ops.FlushReplicatedStats(ctx, false, true); err == nil {
		t.Fatal("expected second term-end drop error")
	}
	unwrittenSeries = queryDroppedStatsSeries(t, obs, map[string]string{"reason": opsstats.StatsDropReasonUnwritten}, now.Add(-time.Hour), now.Add(time.Hour))
	if len(unwrittenSeries) != 1 || len(unwrittenSeries[0].Points) != 2 || unwrittenSeries[0].Points[1].Value != 3 {
		t.Fatalf("after second unwritten drop: series = %+v, want 2 points ending at 3", unwrittenSeries)
	}

	// 4) Forgotten writer row: unknown-outcome pending stats and usage writes
	// dropped when the writer row was pruned emit reason="forgotten" once with
	// the distinct dropped row count.
	now = now.Add(time.Minute)
	ops.ObserveRequest(finished(dep.ID, 1, now, 60, 0))
	if err := ops.FlushReplicatedStats(ctx, false, false); err == nil {
		t.Fatal("expected unknown-outcome error to enqueue pendingStats")
	}
	if err := st.DB().Exec(`DELETE FROM metering_writers WHERE id = ?`, ops.WriterID()).Error; err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	ops.SetTokenWriters(nil, realStatsWrite)
	if err := ops.FlushUsage(ctx, false); err != nil {
		t.Fatalf("flushUsage resolving forgotten pendingStats: %v", err)
	}
	forgottenSeries := queryDroppedStatsSeries(t, obs, map[string]string{"node": "server", "reason": opsstats.StatsDropReasonForgotten, "member": "2"}, now.Add(-time.Hour), now.Add(time.Hour))
	if len(forgottenSeries) != 1 || len(forgottenSeries[0].Points) != 1 || forgottenSeries[0].Points[0].Value != 1 {
		t.Fatalf("after forgotten writer drop: series = %+v, want 1 series with 1 point of value 1", forgottenSeries)
	}

	// Another flush with no new drops leaves forgottenSeries with 1 point.
	now = now.Add(time.Minute)
	if err := ops.FlushUsage(ctx, false); err != nil {
		t.Fatalf("follow-up flushUsage: %v", err)
	}
	forgottenSeries = queryDroppedStatsSeries(t, obs, map[string]string{"reason": opsstats.StatsDropReasonForgotten}, now.Add(-time.Hour), now.Add(time.Hour))
	if len(forgottenSeries) != 1 || len(forgottenSeries[0].Points) != 1 {
		t.Fatalf("unchanged forgotten count re-emitted sample: %+v", forgottenSeries)
	}
}
