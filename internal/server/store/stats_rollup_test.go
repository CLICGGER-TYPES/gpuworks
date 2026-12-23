package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/metering"
	"gpuworks.ai/gpuworks/internal/server/rollup"
)

func statsTestHour(day, hour int) int64 {
	return time.Date(2026, 10, day, hour, 0, 0, 0, time.UTC).UnixMilli()
}

func makeTestQuality(reqs, errs int64, ttftMS float64) rollup.Quality {
	q := rollup.Quality{
		Requests: reqs, Completed: reqs - errs, Error: errs,
		OutputTokens: reqs * 100, DecodeMS: reqs * 1000,
	}
	for range reqs - errs {
		q.TTFT.Observe(ttftMS)
		q.EndToEnd.Observe(ttftMS * 10)
	}
	return q
}

func TestMigration327ReplicatedStatsRollup(t *testing.T) {
	m := migrationByName(t, "replicated_stats_rollup")
	if m.Version != 327 || LatestMigration(false) < m.Version {
		t.Fatalf("replicated_stats_rollup is migration %d, head %d", m.Version, LatestMigration(false))
	}

	// Fresh DB (no instance_events before migration): sched_recompute_done = true.
	_, freshDB := databaseThrough(t, 326)
	if err := m.Apply(freshDB); err != nil {
		t.Fatalf("apply on fresh DB: %v", err)
	}
	var state StatsRollupState
	if err := freshDB.First(&state, 1).Error; err != nil {
		t.Fatalf("read state on fresh DB: %v", err)
	}
	if !state.SchedRecomputeDone || state.SchedMergedBeforeMS != 0 {
		t.Fatalf("fresh DB state = %+v, want SchedRecomputeDone=true", state)
	}
	// Re-running migration 327 is idempotent.
	if err := m.Apply(freshDB); err != nil {
		t.Fatalf("re-apply on fresh DB: %v", err)
	}

	// Upgraded DB (has existing instance_events): sched_recompute_done = false.
	_, upgradedDB := databaseThrough(t, 326)
	if err := upgradedDB.Exec(
		`INSERT INTO instance_events (instance_id, instance_uuid, deployment_id, kind, code, message, data, created_at) VALUES (0, 'i-1', 1, 'schedule', 'DEPLOYMENT_UNSCHEDULABLE', '', '{}', ?)`,
		time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC),
	).Error; err != nil {
		t.Fatal(err)
	}
	if err := m.Apply(upgradedDB); err != nil {
		t.Fatalf("apply on upgraded DB: %v", err)
	}
	var upgraded StatsRollupState
	if err := upgradedDB.First(&upgraded, 1).Error; err != nil {
		t.Fatalf("read state on upgraded DB: %v", err)
	}
	if upgraded.SchedRecomputeDone {
		t.Fatalf("upgraded DB state = %+v, want SchedRecomputeDone=false", upgraded)
	}
}

// FlushStats and FlushTokenUsage share the member's metering_writers row
// (last_flush_ms) so unknown-outcome commits on either path never double-count
// and rolled-back writes are applied once on retry (ADR 0120 decision 4.4).
func TestFlushStatsAndUsageSharedIdempotency(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 20)

	h := statsTestHour(22, 9)
	dep, err := st.InTenant(DefaultTenantID).createDeployment(&Deployment{OwnerAccountID: 1, Name: "qwen", ServedName: "qwen", State: DeployActive}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	qKey := rollup.QualityKey{HourMS: h, TenantID: uint(DefaultTenantID), DeploymentID: dep.ID}
	gKey := rollup.GPUKey{HourMS: h, NodeUUID: "n1", GPUIndex: 0, GPUUUID: "GPU-0"}
	gModelKey := rollup.GPUKey{NodeUUID: "n1", GPUIndex: 0, GPUUUID: "GPU-0"}
	uKey := rollup.UsageKey{HourMS: h, TenantID: uint(DefaultTenantID), APIKeyID: 0, UserID: 1, DeploymentID: dep.ID}

	// Empty writer fails before commit and wraps ErrStatsWriteRolledBack.
	if _, err := st.FlushStats(ctx, StatsFlush{}); !errors.Is(err, ErrStatsWriteRolledBack) {
		t.Fatalf("empty writer err = %v, want ErrStatsWriteRolledBack", err)
	}

	// 1) Initial FlushStats commits at stamp1, establishing the writer row.
	stamp1 := metering.NextStamp(h+60_000, 0)
	res, err := st.FlushStats(ctx, StatsFlush{
		Writer: "member-a:1", MemberID: 1, AtMS: h + 60_000, Stamp: stamp1,
		Quality: map[rollup.QualityKey]rollup.Quality{qKey: makeTestQuality(5, 1, 200)},
		GPUs:    map[rollup.GPUKey]rollup.GPU{gKey: {UtilSum: 100, UtilN: 2, UtilMax: 60}},
		Models:  map[rollup.GPUKey]string{gModelKey: "H100"},
	})
	if err != nil || res.QualityRows != 1 || res.GPURows != 1 {
		t.Fatalf("first flush = %+v, %v", res, err)
	}
	w1 := meteringWriter(t, st, "member-a:1")
	if w1.LastFlushMS != stamp1 {
		t.Fatalf("last_flush_ms = %d, want %d", w1.LastFlushMS, stamp1)
	}

	// 2) Simulate an unknown-outcome stats write that ACTUALLY committed at stamp1:
	// passing it as PendingStats to the next FlushTokenUsage (with wall-clock
	// stepping backward!) resolves it via last_flush_ms without double-counting.
	stamp2 := metering.NextStamp(h+30_000, stamp1) // wall clock jumped backward
	if stamp2 <= stamp1 {
		t.Fatalf("stamp2 %d did not advance past %d", stamp2, stamp1)
	}
	if _, err := st.FlushTokenUsage(ctx, TokenFlush{
		Writer: "member-a:1", MemberID: 1, AtMS: h + 120_000, Stamp: stamp2, RowSeen: true,
		Delta: map[rollup.UsageKey]rollup.Usage{uKey: {Requests: 3, PromptTokens: 300}},
		PendingStats: []PendingStats{{
			Stamp:   stamp1,
			Quality: map[rollup.QualityKey]rollup.Quality{qKey: makeTestQuality(5, 1, 200)},
			GPUs:    map[rollup.GPUKey]rollup.GPU{gKey: {UtilSum: 100, UtilN: 2, UtilMax: 60}},
			Models:  map[rollup.GPUKey]string{gModelKey: "H100"},
		}},
	}); err != nil {
		t.Fatalf("token flush resolving committed stats: %v", err)
	}
	qRows, err := st.InTenant(DefaultTenantID).Quality(ctx, StatsRange{From: h, To: h + statsHourSpanMS}, dep.ID)
	if err != nil || len(qRows) != 1 || qRows[0].Requests != 5 {
		t.Fatalf("quality after committed-pending resolution = %+v, %v (want 5 requests, not 10)", qRows, err)
	}
	cards, err := st.GPUCards(ctx, StatsRange{From: h, To: h + statsHourSpanMS}, GPUFilter{})
	if err != nil || len(cards) != 1 || cards[0].UtilN != 2 || cards[0].UtilSum != 100 {
		t.Fatalf("gpu after committed-pending resolution = %+v, %v", cards, err)
	}

	// 3) Simulate an unknown-outcome stats write at stamp3 that ROLLED BACK
	// (never landed in DB), followed by FlushTokenUsage at stamp4: stamp3 > stamp2,
	// so FlushTokenUsage applies the rolled-back stats delta ONCE.
	stamp3 := metering.NextStamp(h+180_000, stamp2)
	stamp4 := metering.NextStamp(h+240_000, stamp3)
	if _, err := st.FlushTokenUsage(ctx, TokenFlush{
		Writer: "member-a:1", MemberID: 1, AtMS: h + 240_000, Stamp: stamp4, RowSeen: true,
		PendingStats: []PendingStats{{
			Stamp:   stamp3,
			Quality: map[rollup.QualityKey]rollup.Quality{qKey: makeTestQuality(4, 0, 150)},
			GPUs:    map[rollup.GPUKey]rollup.GPU{gKey: {UtilSum: 80, UtilN: 2, UtilMax: 45}},
			Models:  map[rollup.GPUKey]string{gModelKey: "H100"},
		}},
	}); err != nil {
		t.Fatalf("token flush applying rolled-back stats: %v", err)
	}
	qRows, err = st.InTenant(DefaultTenantID).Quality(ctx, StatsRange{From: h, To: h + statsHourSpanMS}, dep.ID)
	if err != nil || len(qRows) != 1 || qRows[0].Requests != 9 {
		t.Fatalf("quality after rolled-back pending applied = %+v, %v (want 9)", qRows, err)
	}
	cards, err = st.GPUCards(ctx, StatsRange{From: h, To: h + statsHourSpanMS}, GPUFilter{})
	if err != nil || len(cards) != 1 || cards[0].UtilN != 4 || cards[0].UtilSum != 180 {
		t.Fatalf("gpu after rolled-back pending applied = %+v, %v (want util_n=4, sum=180)", cards, err)
	}

	// 4) FlushStats also resolves PendingUsage (both committed and rolled-back)
	// without advancing FlushedThroughMS.
	wBefore := meteringWriter(t, st, "member-a:1")
	stamp5 := metering.NextStamp(h+300_000, stamp4) // rolled-back usage
	stamp6 := metering.NextStamp(h+360_000, stamp5)
	res, err = st.FlushStats(ctx, StatsFlush{
		Writer: "member-a:1", MemberID: 1, AtMS: h + 360_000, Stamp: stamp6, RowSeen: true,
		PendingUsage: []PendingUsage{
			{Stamp: stamp2, Delta: map[rollup.UsageKey]rollup.Usage{uKey: {Requests: 3, PromptTokens: 300}}}, // already committed
			{Stamp: stamp5, Delta: map[rollup.UsageKey]rollup.Usage{uKey: {Requests: 2, PromptTokens: 200}}}, // rolled back
		},
	})
	if err != nil || res.ResolvedUsage != 1 || res.UsageRows != 1 {
		t.Fatalf("flush stats resolving pending usage = %+v, %v", res, err)
	}
	wAfter := meteringWriter(t, st, "member-a:1")
	if wAfter.FlushedThroughMS != wBefore.FlushedThroughMS {
		t.Fatalf("FlushStats moved FlushedThroughMS from %d to %d", wBefore.FlushedThroughMS, wAfter.FlushedThroughMS)
	}
	if reqs := usageRequests(t, st, dep.ID); reqs[h] != 5 {
		t.Fatalf("usage requests = %v, want 5 (3 committed + 2 recovered)", reqs)
	}

	// 5) If the writer row was pruned (forgotten) while RowSeen=true, pending
	// stats are dropped rather than risking a double-count.
	if err := st.db.Exec(`DELETE FROM metering_writers WHERE id = ?`, "member-a:1").Error; err != nil {
		t.Fatal(err)
	}
	stamp7 := metering.NextStamp(h+420_000, stamp6)
	res, err = st.FlushStats(ctx, StatsFlush{
		Writer: "member-a:1", MemberID: 1, AtMS: h + 420_000, Stamp: stamp7, RowSeen: true,
		PendingStats: []PendingStats{{
			Stamp:   stamp6,
			Quality: map[rollup.QualityKey]rollup.Quality{qKey: makeTestQuality(10, 0, 100)},
		}},
	})
	if err != nil || res.DroppedStats != 1 || res.DroppedStatsRows != 1 {
		t.Fatalf("forgotten writer flush = %+v, %v", res, err)
	}
	qRows, _ = st.InTenant(DefaultTenantID).Quality(ctx, StatsRange{From: h, To: h + statsHourSpanMS}, dep.ID)
	if len(qRows) != 1 || qRows[0].Requests != 9 {
		t.Fatalf("dropped pending still added: %+v", qRows)
	}
}

// Replicated quality and scheduling deployment tables isolate tenants under
// -tags tenantguard; RollupStatsDay preserves tenant boundaries,
// RollupSchedulingDay never wipes quality_daily/gpu_daily, and RetainStats
// prunes aged hourly and daily rows across tenants.
func TestReplicatedStatsTenantIsolationAndRetention(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	created, err := st.CreateTenant(ctx, NewTenant{Slug: "team-beta", Name: "Team Beta"}, func() *TenantLimit { return nil })
	if err != nil {
		t.Fatal(err)
	}
	tenant2ID := created.Tenant.ID
	dep1, err := st.InTenant(DefaultTenantID).createDeployment(&Deployment{OwnerAccountID: 1, Name: "d1", ServedName: "d1", State: DeployActive}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	dep2, err := st.InTenant(tenant2ID).createDeployment(&Deployment{OwnerAccountID: 1, Name: "d2", ServedName: "d2", State: DeployActive}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	hOld := statsTestHour(10, 9)
	hNew := statsTestHour(22, 9)
	if err := st.AddQuality(ctx, map[rollup.QualityKey]rollup.Quality{
		{HourMS: hOld, TenantID: uint(DefaultTenantID), DeploymentID: dep1.ID}: makeTestQuality(10, 1, 100),
		{HourMS: hOld, TenantID: uint(tenant2ID), DeploymentID: dep2.ID}:       makeTestQuality(20, 2, 200),
		{HourMS: hNew, TenantID: uint(DefaultTenantID), DeploymentID: dep1.ID}: makeTestQuality(7, 0, 150),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddGPUs(ctx, map[rollup.GPUKey]rollup.GPU{
		{HourMS: hOld, NodeUUID: "n1", GPUIndex: 0, GPUUUID: "g0"}: {UtilSum: 120, UtilN: 2, UtilMax: 70},
		{HourMS: hNew, NodeUUID: "n1", GPUIndex: 0, GPUUUID: "g0"}: {UtilSum: 80, UtilN: 2, UtilMax: 50},
	}, map[rollup.GPUKey]string{{NodeUUID: "n1", GPUIndex: 0, GPUUUID: "g0"}: "H100"}); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceSchedulingHours(ctx, []SchedulingHour{
		{
			HourMS:  hOld,
			Reasons: map[string]int64{"idle_yield": 3},
			Cards:   []SchedulingCard{{NodeUUID: "n1", GPU: 0, Switches: 3}},
			Deployments: []SchedulingDeployment{
				{DeploymentID: dep1.ID, AwakeSeconds: 1800, PresentSeconds: 3600, Yielded: 1},
				{DeploymentID: dep2.ID, AwakeSeconds: 900, PresentSeconds: 3600, Yielded: 2},
			},
		},
		{
			HourMS:  hNew,
			Reasons: map[string]int64{"queued": 4},
			Cards:   []SchedulingCard{{NodeUUID: "n1", GPU: 0, Switches: 4}},
			Deployments: []SchedulingDeployment{
				{DeploymentID: dep1.ID, AwakeSeconds: 3600, PresentSeconds: 3600, Wakes: 1},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Tenant isolation on hourly queries.
	rOld := StatsRange{From: hOld, To: hOld + statsHourSpanMS}
	t1Q, err := st.InTenant(DefaultTenantID).Quality(ctx, rOld, 0)
	if err != nil || len(t1Q) != 1 || t1Q[0].DeploymentID != dep1.ID || t1Q[0].Requests != 10 {
		t.Fatalf("tenant 1 quality = %+v, %v", t1Q, err)
	}
	t2Q, err := st.InTenant(tenant2ID).Quality(ctx, rOld, 0)
	if err != nil || len(t2Q) != 1 || t2Q[0].DeploymentID != dep2.ID || t2Q[0].Requests != 20 {
		t.Fatalf("tenant 2 quality = %+v, %v", t2Q, err)
	}
	t1S, err := st.InTenant(DefaultTenantID).SchedulingDeployments(ctx, rOld)
	if err != nil || len(t1S) != 1 || t1S[0].DeploymentID != dep1.ID || t1S[0].Yielded != 1 {
		t.Fatalf("tenant 1 sched = %+v, %v", t1S, err)
	}
	t2S, err := st.InTenant(tenant2ID).SchedulingDeployments(ctx, rOld)
	if err != nil || len(t2S) != 1 || t2S[0].DeploymentID != dep2.ID || t2S[0].Yielded != 2 {
		t.Fatalf("tenant 2 sched = %+v, %v", t2S, err)
	}

	// Roll up day 20261010 and day 20261022.
	for _, day := range []rollup.Day{20261010, 20261022} {
		if err := st.RollupStatsDay(ctx, day, time.UTC); err != nil {
			t.Fatalf("rollup %d: %v", day, err)
		}
		if rolled, err := st.StatsDayRolled(ctx, day); err != nil || !rolled {
			t.Fatalf("day %d rolled = %v, %v", day, rolled, err)
		}
	}
	// Daily queries preserve tenant isolation.
	dOld := StatsRange{Daily: true, From: 20261010, To: 20261011}
	t1Daily, err := st.InTenant(DefaultTenantID).Quality(ctx, dOld, 0)
	if err != nil || len(t1Daily) != 1 || t1Daily[0].Requests != 10 {
		t.Fatalf("tenant 1 daily quality = %+v, %v", t1Daily, err)
	}
	t2Daily, err := st.InTenant(tenant2ID).Quality(ctx, dOld, 0)
	if err != nil || len(t2Daily) != 1 || t2Daily[0].Requests != 20 {
		t.Fatalf("tenant 2 daily quality = %+v, %v", t2Daily, err)
	}

	// Prune hourly rows before Oct 15 (keeping daily rows for Oct 10 and Oct 22).
	deleted, err := st.RetainStats(ctx, statsTestHour(15, 0), 20261001)
	if err != nil || deleted == 0 {
		t.Fatalf("retain hourly = %d, %v", deleted, err)
	}
	// Re-rolling scheduling for Oct 10 via RollupSchedulingDay must NOT wipe
	// Oct 10's quality_daily or gpu_daily even though their hourly rows are gone!
	if err := st.ReplaceSchedulingHours(ctx, []SchedulingHour{{
		HourMS:      hOld,
		Reasons:     map[string]int64{"idle_yield": 9},
		Deployments: []SchedulingDeployment{{DeploymentID: dep1.ID, AwakeSeconds: 2000, PresentSeconds: 3600, Yielded: 9}},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := st.RollupSchedulingDay(ctx, 20261010, time.UTC); err != nil {
		t.Fatal(err)
	}
	if q, err := st.InTenant(DefaultTenantID).Quality(ctx, dOld, 0); err != nil || len(q) != 1 || q[0].Requests != 10 {
		t.Fatalf("RollupSchedulingDay wiped quality_daily: %+v, %v", q, err)
	}
	if g, err := st.GPUCards(ctx, dOld, GPUFilter{}); err != nil || len(g) != 1 || g[0].UtilN != 2 {
		t.Fatalf("RollupSchedulingDay wiped gpu_daily: %+v, %v", g, err)
	}
	if sr, err := st.SchedulingReasons(ctx, dOld); err != nil || len(sr) != 1 || sr[0].Events != 9 {
		t.Fatalf("RollupSchedulingDay did not update sched_reason_daily: %+v, %v", sr, err)
	}

	// Prune daily rows before Oct 15: Oct 10 daily goes, Oct 22 daily stays.
	if deleted, err := st.RetainStats(ctx, statsTestHour(20, 0), 20261015); err != nil || deleted == 0 {
		t.Fatalf("retain daily = %d, %v", deleted, err)
	}
	if rolled, _ := st.StatsDayRolled(ctx, 20261010); rolled {
		t.Fatal("Oct 10 still in stats_rolled_days after retention")
	}
	if rolled, _ := st.StatsDayRolled(ctx, 20261022); !rolled {
		t.Fatal("Oct 22 was pruned from stats_rolled_days")
	}
	if q, _ := st.QualityAcrossTenants(ctx, StatsRange{Daily: true, From: 20261001, To: 20261030}, 0); len(q) != 1 || q[0].Bucket != 20261022 {
		t.Fatalf("daily quality after retention = %+v", q)
	}
}

// Verify SQLite EXPLAIN QUERY PLAN uses indexes (no full table SCAN) for all
// primary replicated stats lookup patterns.
func TestReplicatedStatsExplainQueryPlans(t *testing.T) {
	st := newTestStore(t)
	h1, h2 := statsTestHour(22, 0), statsTestHour(23, 0)
	queries := []struct {
		name string
		sql  string
		args []any
	}{
		{
			"quality_hourly_tenant_range",
			`SELECT * FROM quality_hourly WHERE tenant_id = ? AND hour_ms >= ? AND hour_ms < ?`,
			[]any{1, h1, h2},
		},
		{
			"quality_hourly_deployment_range",
			`SELECT * FROM quality_hourly WHERE deployment_id = ? AND hour_ms >= ? AND hour_ms < ?`,
			[]any{1, h1, h2},
		},
		{
			"quality_daily_tenant_range",
			`SELECT * FROM quality_daily WHERE tenant_id = ? AND day >= ? AND day < ?`,
			[]any{1, 20261001, 20261030},
		},
		{
			"gpu_hourly_range",
			`SELECT node_uuid, gpu_index, gpu_uuid FROM gpu_hourly WHERE hour_ms >= ? AND hour_ms < ?`,
			[]any{h1, h2},
		},
		{
			"gpu_hourly_nodes",
			`SELECT node_uuid, gpu_index, gpu_uuid FROM gpu_hourly WHERE hour_ms IN (?, ?) AND node_uuid IN (?, ?)`,
			[]any{h1, h1 + statsHourSpanMS, "n1", "n2"},
		},
		{
			"gpu_node_hourly_range",
			`SELECT node_uuid, gpu_model FROM gpu_node_hourly WHERE hour_ms >= ? AND hour_ms < ?`,
			[]any{h1, h2},
		},
		{
			"gpu_model_hourly_range",
			`SELECT gpu_model FROM gpu_model_hourly WHERE hour_ms >= ? AND hour_ms < ?`,
			[]any{h1, h2},
		},
		{
			"sched_reason_hourly_range",
			`SELECT hour_ms, reason, events FROM sched_reason_hourly WHERE hour_ms >= ? AND hour_ms < ?`,
			[]any{h1, h2},
		},
		{
			"sched_card_hourly_range",
			`SELECT node_uuid, gpu_index, switches FROM sched_card_hourly WHERE hour_ms >= ? AND hour_ms < ?`,
			[]any{h1, h2},
		},
		{
			"sched_deployment_hourly_tenant_range",
			`SELECT deployment_id, awake_seconds FROM sched_deployment_hourly WHERE tenant_id = ? AND hour_ms >= ? AND hour_ms < ?`,
			[]any{1, h1, h2},
		},
		{
			"stats_rolled_days_range",
			`SELECT day FROM stats_rolled_days WHERE day >= ? AND day < ?`,
			[]any{20261001, 20261030},
		},
	}
	rawDB, err := st.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range queries {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := rawDB.Query("EXPLAIN QUERY PLAN "+tc.sql, tc.args...)
			if err != nil {
				t.Fatalf("explain %s: %v", tc.name, err)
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
			if !strings.Contains(joined, "SEARCH") {
				t.Fatalf("%s did not use an index SEARCH: %s", tc.name, joined)
			}
			if strings.Contains(joined, "SCAN ") {
				t.Fatalf("%s performed a full table SCAN: %s", tc.name, joined)
			}
		})
	}
}

func TestEventRetentionCutoffHour(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 22, 14, 35, 0, 0, time.UTC)

	// 1) Empty fresh DB: policy default (30 days) rounded up to next whole hour.
	policyCutoff := st.DeploymentPolicy().EventRetentionCutoff(now)
	wantPolicy := policyCutoff.UTC().Truncate(time.Hour).Add(time.Hour)
	got, err := st.EventRetentionCutoffHour(ctx, now)
	if err != nil || !got.Equal(wantPolicy) {
		t.Fatalf("fresh DB cutoff = %v, want %v (err=%v)", got, wantPolicy, err)
	}

	// 2) Unpruned DB (MIN(id) == 1): still uses policy bound.
	dep, err := st.InTenant(DefaultTenantID).createDeployment(&Deployment{OwnerAccountID: 1, Name: "ev", ServedName: "ev", State: DeployActive}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t1 := now.Add(-5 * 24 * time.Hour)
	t2 := now.Add(-2 * 24 * time.Hour)
	if err := acrossTenants(st.db).db.Create(&[]InstanceEvent{
		{DeploymentID: dep.ID, Kind: EventKindSchedule, Code: EventDeploymentUnschedulable, Data: "{}", CreatedAt: t1},
		{DeploymentID: dep.ID, Kind: EventKindSchedule, Code: EventDeploymentUnschedulable, Data: "{}", CreatedAt: t2},
	}).Error; err != nil {
		t.Fatal(err)
	}
	got, err = st.EventRetentionCutoffHour(ctx, now)
	if err != nil || !got.Equal(wantPolicy) {
		t.Fatalf("unpruned DB cutoff = %v, want %v (err=%v)", got, wantPolicy, err)
	}

	// 3) Delete the oldest row (MIN(id) > 1, simulating byte/age retention):
	// cutoff clamps up to nextWholeHour(t2).
	if err := acrossTenants(st.db).db.Where("id = ?", 1).Delete(&InstanceEvent{}).Error; err != nil {
		t.Fatal(err)
	}
	wantTrimmed := t2.UTC().Truncate(time.Hour).Add(time.Hour)
	got, err = st.EventRetentionCutoffHour(ctx, now)
	if err != nil || !got.Equal(wantTrimmed) {
		t.Fatalf("trimmed DB cutoff = %v, want %v (err=%v)", got, wantTrimmed, err)
	}

	// 4) Delete all remaining events (sqlite_sequence > 0, table empty):
	// cutoff is nextWholeHour(now) so no historical hour can be overwritten.
	if err := acrossTenants(st.db).db.Exec(`DELETE FROM instance_events`).Error; err != nil {
		t.Fatal(err)
	}
	wantAllTrimmed := now.UTC().Truncate(time.Hour).Add(time.Hour)
	got, err = st.EventRetentionCutoffHour(ctx, now)
	if err != nil || !got.Equal(wantAllTrimmed) {
		t.Fatalf("emptied DB cutoff = %v, want %v (err=%v)", got, wantAllTrimmed, err)
	}
	_ = fmt.Sprint(got)
}
