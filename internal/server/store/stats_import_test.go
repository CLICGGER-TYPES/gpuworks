package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/metering"
	"gpuworks.ai/gpuworks/internal/server/rollup"
)

// Fix 2 (ADR 0103): when a member's metering_writers row does not exist yet,
// FlushStats must initialize FlushedThroughMS to 0 so metering periods stay
// open until FlushTokenUsage commits and advances the watermark.
func TestFlushStatsInitializesZeroWatermarkForADR0103(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 8)

	h := meteringHour(9)
	atMS := h + 30*60_000
	stamp1 := metering.NextStamp(atMS, 0)
	if _, err := st.FlushStats(ctx, StatsFlush{
		Writer: "member-b:1", MemberID: 2, AtMS: atMS, Stamp: stamp1,
		GPUs:   map[rollup.GPUKey]rollup.GPU{{HourMS: h, NodeUUID: "n1", GPUIndex: 0, GPUUUID: "g0"}: {UtilSum: 50, UtilN: 1, UtilMax: 50}},
		Models: map[rollup.GPUKey]string{{NodeUUID: "n1", GPUIndex: 0, GPUUUID: "g0"}: "H100"},
	}); err != nil {
		t.Fatalf("first FlushStats: %v", err)
	}
	w := meteringWriter(t, st, "member-b:1")
	if w.FlushedThroughMS != 0 || w.LastFlushMS != stamp1 {
		t.Fatalf("writer after first FlushStats = %+v, want FlushedThroughMS=0 LastFlushMS=%d", w, stamp1)
	}
	// A subsequent FlushTokenUsage advances FlushedThroughMS via metering.Advance(0, atMS).
	at2 := atMS + 60_000
	stamp2 := metering.NextStamp(at2, stamp1)
	if _, err := st.FlushTokenUsage(ctx, TokenFlush{
		Writer: "member-b:1", MemberID: 2, AtMS: at2, Stamp: stamp2, RowSeen: true,
	}); err != nil {
		t.Fatalf("FlushTokenUsage after FlushStats: %v", err)
	}
	w2 := meteringWriter(t, st, "member-b:1")
	wantWM := metering.Watermark(at2)
	if w2.FlushedThroughMS != wantWM || w2.LastFlushMS != stamp2 {
		t.Fatalf("writer after FlushTokenUsage = %+v, want FlushedThroughMS=%d LastFlushMS=%d", w2, wantWM, stamp2)
	}
}

// Fix 5: on an upgraded DB where usage_rollup_state.backfill_done is already
// true, migration 327 seeds quality_backfill_done = true so usage_backfill
// cannot race local quality import and double-count pre-liveSinceMS requests.
func TestMigration327SeedsQualityBackfillDoneFromUsageState(t *testing.T) {
	m := migrationByName(t, "replicated_stats_rollup")
	_, db := databaseThrough(t, 326)
	through := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC).UnixMilli()
	if err := db.Exec(
		`INSERT OR REPLACE INTO usage_rollup_state (id, live_since_ms, backfill_through_ms, backfill_done) VALUES (1, ?, ?, 1)`,
		through+3_600_000, through,
	).Error; err != nil {
		t.Fatal(err)
	}
	if err := m.Apply(db); err != nil {
		t.Fatalf("apply 327: %v", err)
	}
	var state StatsRollupState
	if err := db.First(&state, 1).Error; err != nil {
		t.Fatal(err)
	}
	if !state.QualityBackfillDone || state.QualityBackfillThroughMS != through {
		t.Fatalf("state = %+v, want QualityBackfillDone=true Through=%d", state, through)
	}
}

// Fix 6: LastEventIDBefore uses the covering idx_instance_events_created_at
// index with zero full-table SCAN or TEMP B-TREE, and returns the highest
// event id strictly before the boundary.
func TestLastEventIDBeforeUsesCoveringIndex(t *testing.T) {
	st := newTestStore(t)
	dep, err := st.InTenant(DefaultTenantID).createDeployment(&Deployment{OwnerAccountID: 1, Name: "ev", ServedName: "ev", State: DeployActive}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t1 := time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 10, 20, 11, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	evs := []InstanceEvent{
		{DeploymentID: dep.ID, Kind: EventKindSchedule, Code: EventDeploymentUnschedulable, Data: "{}", CreatedAt: t1},
		{DeploymentID: dep.ID, Kind: EventKindSchedule, Code: EventDeploymentUnschedulable, Data: "{}", CreatedAt: t2},
		{DeploymentID: dep.ID, Kind: EventKindSchedule, Code: EventDeploymentUnschedulable, Data: "{}", CreatedAt: t3},
	}
	if err := acrossTenants(st.db).db.Create(&evs).Error; err != nil {
		t.Fatal(err)
	}
	got, err := st.LastEventIDBefore(t3)
	if err != nil || got != evs[1].ID {
		t.Fatalf("LastEventIDBefore(%v) = %d, want %d (err=%v)", t3, got, evs[1].ID, err)
	}
	if gotZero, err := st.LastEventIDBefore(t1); err != nil || gotZero != 0 {
		t.Fatalf("LastEventIDBefore(%v) = %d, want 0 (err=%v)", t1, gotZero, err)
	}

	rawDB, err := st.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := rawDB.Query(`EXPLAIN QUERY PLAN SELECT id FROM instance_events WHERE created_at < ? ORDER BY created_at DESC, id DESC LIMIT 1`, t3)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plans []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatal(err)
		}
		plans = append(plans, detail)
	}
	joined := strings.Join(plans, " | ")
	if !strings.Contains(joined, "USING COVERING INDEX idx_instance_events_created_at") ||
		strings.Contains(joined, "SCAN ") || strings.Contains(joined, "TEMP B-TREE") {
		t.Fatalf("LastEventIDBefore query plan not covering index: %s", joined)
	}
}

// Fix 7: GPUHeat with by == GPUByModel, f.NodeUUIDs == nil, and explicit
// nodes != nil must read from gpu_node_{hourly,daily} (which has node_uuid)
// rather than gpu_model_{hourly,daily}.
func TestGPUHeatByModelWithNodesFilterSelectsNodeTable(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	h := statsTestHour(22, 10)
	if err := st.AddGPUs(ctx, map[rollup.GPUKey]rollup.GPU{
		{HourMS: h, NodeUUID: "n1", GPUIndex: 0, GPUUUID: "g1"}: {UtilSum: 80, UtilN: 2, UtilMax: 50},
		{HourMS: h, NodeUUID: "n2", GPUIndex: 0, GPUUUID: "g2"}: {UtilSum: 20, UtilN: 2, UtilMax: 15},
	}, map[rollup.GPUKey]string{
		{NodeUUID: "n1", GPUIndex: 0, GPUUUID: "g1"}: "H100",
		{NodeUUID: "n2", GPUIndex: 0, GPUUUID: "g2"}: "H100",
	}); err != nil {
		t.Fatal(err)
	}
	cells, err := st.GPUHeat(ctx, StatsRange{From: h, To: h + statsHourSpanMS}, GPUFilter{}, GPUByModel, []string{"n1"})
	if err != nil {
		t.Fatalf("GPUHeat by model with explicit nodes: %v", err)
	}
	if len(cells) != 1 || cells[0].Group != "H100" || cells[0].UtilSum != 80 || cells[0].UtilN != 2 {
		t.Fatalf("cells = %+v, want only n1 (util_sum=80, util_n=2)", cells)
	}
}

// Fixes 3 & 4: ImportStatsQuality, ImportStatsGPUs, and
// ImportSchedulingHoursMax deduplicate repeat calls with the same importID
// and delete stale daily rows alongside stats_rolled_days.
func TestImportDeduplicatesByImportIDAndDeletesStaleDailyRows(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	dep, err := st.InTenant(DefaultTenantID).createDeployment(&Deployment{OwnerAccountID: 1, Name: "d", ServedName: "d", State: DeployActive}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := statsTestHour(19, 10)
	day := rollup.Day(20261019)

	// Seed initial hours and roll up Oct 19 so daily rows and stats_rolled_days exist.
	if err := st.AddQuality(ctx, map[rollup.QualityKey]rollup.Quality{
		{HourMS: h, TenantID: uint(DefaultTenantID), DeploymentID: dep.ID}: makeTestQuality(2, 0, 100),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddGPUs(ctx, map[rollup.GPUKey]rollup.GPU{
		{HourMS: h, NodeUUID: "n1", GPUIndex: 0, GPUUUID: "g0"}: {UtilSum: 40, UtilN: 1, UtilMax: 40},
	}, map[rollup.GPUKey]string{{NodeUUID: "n1", GPUIndex: 0, GPUUUID: "g0"}: "H100"}); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceSchedulingHours(ctx, []SchedulingHour{{
		HourMS:      h,
		Reasons:     map[string]int64{"queued": 3},
		Deployments: []SchedulingDeployment{{DeploymentID: dep.ID, AwakeSeconds: 600, PresentSeconds: 3600, Yielded: 1}},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupStatsDay(ctx, day, time.UTC); err != nil {
		t.Fatal(err)
	}

	qDelta := map[rollup.QualityKey]rollup.Quality{{HourMS: h, DeploymentID: dep.ID}: makeTestQuality(5, 0, 100)}
	gDelta := map[rollup.GPUKey]rollup.GPU{{HourMS: h, NodeUUID: "n1", GPUIndex: 0, GPUUUID: "g0"}: {UtilSum: 60, UtilN: 1, UtilMax: 60}}
	gModels := map[rollup.GPUKey]string{{NodeUUID: "n1", GPUIndex: 0, GPUUUID: "g0"}: "H100"}
	sHours := []SchedulingHour{{
		HourMS:      h,
		Reasons:     map[string]int64{"queued": 9},
		Deployments: []SchedulingDeployment{{DeploymentID: dep.ID, AwakeSeconds: 1200, PresentSeconds: 3600, Yielded: 4}},
	}}

	// First import applies once and clears stale daily rows + stats_rolled_days.
	if err := st.ImportStatsQuality(ctx, "imp-1", qDelta, time.UTC); err != nil {
		t.Fatal(err)
	}
	if err := st.ImportStatsGPUs(ctx, "imp-1", gDelta, gModels, time.UTC); err != nil {
		t.Fatal(err)
	}
	if err := st.ImportSchedulingHoursMax(ctx, "imp-1", sHours, h+statsHourSpanMS, time.UTC); err != nil {
		t.Fatal(err)
	}
	if rolled, _ := st.StatsDayRolled(ctx, day); rolled {
		t.Fatal("stats_rolled_days was not invalidated")
	}
	dRange := StatsRange{Daily: true, From: int64(day), To: int64(day.Next())}
	if qd, _ := st.QualityAcrossTenants(ctx, dRange, 0); len(qd) != 0 {
		t.Fatalf("stale quality_daily rows remain: %+v", qd)
	}
	if gd, _ := st.GPUCards(ctx, dRange, GPUFilter{}); len(gd) != 0 {
		t.Fatalf("stale gpu_daily rows remain: %+v", gd)
	}
	if sd, _ := st.SchedulingReasons(ctx, dRange); len(sd) != 0 {
		t.Fatalf("stale sched_reason_daily rows remain: %+v", sd)
	}

	// Second import with the SAME importID is a complete no-op (no double-count).
	if err := st.ImportStatsQuality(ctx, "imp-1", qDelta, time.UTC); err != nil {
		t.Fatal(err)
	}
	if err := st.ImportStatsGPUs(ctx, "imp-1", gDelta, gModels, time.UTC); err != nil {
		t.Fatal(err)
	}
	hRange := StatsRange{From: h, To: h + statsHourSpanMS}
	if qh, _ := st.QualityAcrossTenants(ctx, hRange, dep.ID); len(qh) != 1 || qh[0].Requests != 7 {
		t.Fatalf("quality after duplicate import = %+v, want 7 (2 + 5)", qh)
	}
	if gh, _ := st.GPUCards(ctx, hRange, GPUFilter{}); len(gh) != 1 || gh[0].UtilN != 2 || gh[0].UtilSum != 100 {
		t.Fatalf("gpu after duplicate import = %+v, want util_n=2 util_sum=100", gh)
	}
}
