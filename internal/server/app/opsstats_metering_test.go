package app

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/opsstats"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Run as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestMetering' ./internal/server/app/

// heldCardFixture is an online node with two cards, a deployment holding
// one whole and one holding a quarter of the other, and metering anchored
// at the hour of now, with live accumulation begun before it.
func heldCardFixture(t *testing.T, ops *opsstats.Service, st *store.Store, now time.Time) (whole, dgpu *store.Deployment) {
	t.Helper()
	ops.SetLiveSinceMS(now.Truncate(time.Hour).Add(-time.Hour).UnixMilli())
	node, err := st.RegisterNode("n1", store.HashToken("n1"), "n1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&store.Node{}).Where("id = ?", node.ID).Update("state", store.NodeStateOnline).Error; err != nil {
		t.Fatal(err)
	}
	for _, g := range []store.GPU{
		{NodeID: node.ID, Ident: "GPU-a", Name: "H20", MemoryTotal: 96 << 30},
		{NodeID: node.ID, Ident: "GPU-b", Index: 1, Name: "H20", MemoryTotal: 96 << 30},
	} {
		if err := st.DB().Create(&g).Error; err != nil {
			t.Fatal(err)
		}
	}
	whole, _ = createDeployment(st, &store.Deployment{Name: "whole", ServedName: "whole", State: store.DeployActive})
	dgpu, _ = createDeployment(st, &store.Deployment{Name: "dgpu", ServedName: "dgpu", State: store.DeployActive, VRAMLimitBytes: 24 << 30})
	for _, in := range []store.Instance{
		{UUID: "w", DeploymentID: whole.ID, NodeID: node.ID, State: "running", GPUIndexes: "[0]", GPUIdents: `["GPU-a"]`},
		{UUID: "d", DeploymentID: dgpu.ID, NodeID: node.ID, State: "running", GPUIndexes: "[1]", GPUIdents: `["GPU-b"]`},
	} {
		if _, err := st.CreateInstance(&in); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.DB().Exec(`DELETE FROM metering_periods`).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Create(&store.MeteringPeriod{HourMS: now.Truncate(time.Hour).UnixMilli()}).Error; err != nil {
		t.Fatal(err)
	}
	return whole, dgpu
}

func meteredCardTime(t *testing.T, st *store.Store) map[uint]store.CardTimeHourly {
	t.Helper()
	var rows []store.CardTimeHourly
	if err := st.DB().Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := map[uint]store.CardTimeHourly{}
	for _, r := range rows {
		out[r.DeploymentID] = r
	}
	return out
}

func cardSamples(t *testing.T, st *store.Store, hour time.Time) int64 {
	t.Helper()
	var p store.MeteringPeriod
	if err := st.DB().Where("hour_ms = ?", hour.Truncate(time.Hour).UnixMilli()).Take(&p).Error; err != nil {
		t.Fatal(err)
	}
	return p.CardSamples
}

// One reading of the held cards feeds both copies of card time: the metered
// rows, under each deployment's tenant and owner, with the sample counted
// on its hour, and the analytics of stats.db. Switching the analytics' card
// time off leaves metering as it was.
func TestMeteringMinuteFeedsTheMeteredAndTheAnalyticsCardTime(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 20, 0, 0, time.UTC)
	ops, st, _ := newTestOpsStats(t, &now)
	whole, dgpu := heldCardFixture(t, ops, st, now)
	ctx := context.Background()
	ops.MeteringMinute(ctx)
	rows := meteredCardTime(t, st)
	if w := rows[whole.ID]; w.TenantID != store.DefaultTenantID || w.OwnerAccountID != 1 || w.GPUModel != "H20" || w.CardMS != 60_000 || w.InstanceSeconds != 60 {
		t.Fatalf("whole = %+v", w)
	}
	if d := rows[dgpu.ID]; d.CardMS != 15_000 || d.WholeCardSeconds != 60 {
		t.Fatalf("dgpu = %+v", d)
	}
	if n := cardSamples(t, st, now); n != 1 {
		t.Fatalf("samples = %d", n)
	}
	times, _ := ops.TakeGPUTimes()
	if w := times[rollup.GPUTimeKey{HourMS: rollup.HourMS(now), DeploymentID: whole.ID, GPUModel: "H20"}]; w.GPUSeconds != 60 {
		t.Fatalf("analytics = %+v", times)
	}

	r := ops.Retention()
	r.GPUTime, r.GPU = false, false
	if err := ops.SetRetention(r); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	ops.MeteringMinute(ctx)
	if w := meteredCardTime(t, st)[whole.ID]; w.CardMS != 120_000 {
		t.Fatalf("metered with the analytics off = %+v", w)
	}
	if tt, _ := ops.TakeGPUTimes(); len(tt) != 0 {
		t.Fatal("the analytics counted while switched off")
	}
}

// A minute whose snapshot read fails counts nothing, and its hour shows
// it; a minute whose write fails is dropped, never given back to the next
// one, so no minute counts twice.
func TestMeteringMinuteDropsWhatItCouldNotReadOrWrite(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 20, 0, 0, time.UTC)
	ops, st, _ := newTestOpsStats(t, &now)
	whole, _ := heldCardFixture(t, ops, st, now)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	ops.MeteringMinute(cancelled)
	if rows := meteredCardTime(t, st); len(rows) != 0 || cardSamples(t, st, now) != 0 {
		t.Fatalf("a minute that failed to write left %+v", rows)
	}
	now = now.Add(time.Minute)
	ops.MeteringMinute(context.Background())
	if w := meteredCardTime(t, st)[whole.ID]; w.CardMS != 60_000 || cardSamples(t, st, now) != 1 {
		t.Fatalf("after a dropped minute = %+v, want one minute", w)
	}
	// The cards cannot be read: the minute counts no sample.
	if err := st.DB().Exec(`ALTER TABLE gpus RENAME TO gpus_away`).Error; err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	ops.MeteringMinute(context.Background())
	if w := meteredCardTime(t, st)[whole.ID]; w.CardMS != 60_000 || cardSamples(t, st, now) != 1 {
		t.Fatalf("after a failed read = %+v, want still one minute and one sample", w)
	}
}

// While the metering worker runs, this member's statistics loop does not
// sample on its own; once its term ends, it does again.
func TestMeteringWorkerTakesTheSampleOnlyWhileItRuns(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 20, 0, 0, time.UTC)
	ops, _, _ := newTestOpsStats(t, &now)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		ops.RunMetering(ctx)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for ops.MeteringSamplesActive() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the metering worker did not take the sample over")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the metering worker did not stop with its term")
	}
	if ops.MeteringSamplesActive() != 0 {
		t.Fatal("the statistics loop still leaves the sample to a stopped worker")
	}
}

// Two metering terms of this process that overlap (one ending after the
// next began) leave the sample to the one still running.
func TestMeteringWorkerKeepsTheSampleAcrossOverlappingTerms(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 20, 0, 0, time.UTC)
	ops, _, _ := newTestOpsStats(t, &now)
	start := func() (context.CancelFunc, chan struct{}) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			ops.RunMetering(ctx)
			close(done)
		}()
		return cancel, done
	}
	waitFor := func(n int32) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for ops.MeteringSamplesActive() != n {
			if time.Now().After(deadline) {
				t.Fatalf("metering workers = %d, want %d", ops.MeteringSamplesActive(), n)
			}
			time.Sleep(time.Millisecond)
		}
	}
	cancelOld, oldDone := start()
	waitFor(1)
	cancelNew, newDone := start()
	waitFor(2)
	cancelOld()
	<-oldDone
	if ops.MeteringSamplesActive() != 1 {
		t.Fatal("the ending term handed the sample back while the next one runs")
	}
	cancelNew()
	<-newDone
	waitFor(0)
}

// A minute's key rises above every key taken before it, whatever the clock
// says: a new term whose clock stands behind the last minute written, here
// by ten minutes, still adds its minute once instead of being taken for a
// minute already written, on the hour of its own clock, and warns that the
// keys lead its clock by more than metering.MinuteKeyLead (ADR 0103
// decision 2, amendment of 2026-12-10, and refinement 8.10).
func TestMeteringMinuteKeysRiseWhenTheClockStepsBack(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 20, 0, 0, time.UTC)
	ops, st, _ := newTestOpsStats(t, &now)
	var logged bytes.Buffer
	ops.SetLogger(slog.New(slog.NewTextHandler(&logged, nil)))
	whole, _ := heldCardFixture(t, ops, st, now)
	ctx := context.Background()
	ops.MeteringMinute(ctx)
	first, err := st.LastMeteringMinute(ctx)
	if err != nil || first != now.UnixMilli() {
		t.Fatalf("first key = %d, %v, want the clock's %d", first, err, now.UnixMilli())
	}
	if strings.Contains(logged.String(), "ahead of this leader's clock") {
		t.Fatalf("warned of a lead with keys on the clock: %s", logged.String())
	}
	// A new process: it knows no key of its own.
	ops.ResetMeteringMinuteKeys()
	now = now.Add(-10 * time.Minute)
	ops.MeteringMinute(ctx)
	if w := meteredCardTime(t, st)[whole.ID]; w.CardMS != 120_000 || w.LastMinuteMS != first+1 || cardSamples(t, st, now) != 2 {
		t.Fatalf("a minute behind the last key = %+v, samples %d, want two minutes keyed above %d", w, cardSamples(t, st, now), first)
	}
	if !strings.Contains(logged.String(), "ahead of this leader's clock") || !strings.Contains(logged.String(), "lead_ms=600000") {
		t.Fatalf("log = %s, want the ten-minute lead warned", logged.String())
	}
}

// A minute whose key cannot be read is dropped before it samples, with a
// warning, and the next minute reads the keys again and is counted.
func TestMeteringMinuteDropsAMinuteWhoseKeyCannotBeRead(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 20, 0, 0, time.UTC)
	ops, st, _ := newTestOpsStats(t, &now)
	var logged bytes.Buffer
	ops.SetLogger(slog.New(slog.NewTextHandler(&logged, nil)))
	whole, _ := heldCardFixture(t, ops, st, now)
	ctx := context.Background()
	if err := st.DB().Exec(`ALTER TABLE metering_periods RENAME TO metering_periods_away`).Error; err != nil {
		t.Fatal(err)
	}
	ops.MeteringMinute(ctx)
	if err := st.DB().Exec(`ALTER TABLE metering_periods_away RENAME TO metering_periods`).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logged.String(), "the last minute key could not be read") {
		t.Fatalf("log = %s, want the dropped minute warned", logged.String())
	}
	if times, _ := ops.TakeGPUTimes(); len(times) != 0 {
		t.Fatalf("a minute without a key sampled the analytics: %+v", times)
	}
	if rows := meteredCardTime(t, st); len(rows) != 0 || cardSamples(t, st, now) != 0 {
		t.Fatalf("a minute without a key wrote %+v", rows)
	}
	now = now.Add(time.Minute)
	ops.MeteringMinute(ctx)
	if w := meteredCardTime(t, st)[whole.ID]; w.CardMS != 60_000 || cardSamples(t, st, now) != 1 {
		t.Fatalf("the next minute = %+v, want one minute", w)
	}
}
