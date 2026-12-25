package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// Run with the tag the store's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestCommitMeteringMinute' ./internal/server/store/

const minuteMS = 60_000

func writeMeteringWriter(t *testing.T, st *Store, w MeteringWriter) {
	t.Helper()
	if err := st.db.Save(&w).Error; err != nil {
		t.Fatal(err)
	}
}

func periodsByHour(t *testing.T, st *Store) map[int64]MeteringPeriod {
	t.Helper()
	var rows []MeteringPeriod
	if err := st.db.Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := map[int64]MeteringPeriod{}
	for _, r := range rows {
		out[r.HourMS] = r
	}
	return out
}

func cardRows(t *testing.T, st *Store) []CardTimeHourly {
	t.Helper()
	var rows []CardTimeHourly
	if err := st.db.Order("hour_ms, tenant_id, deployment_id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

// cardSample is a minute's sample at the hour h of meteringHour plus
// minute minutes: tenant 1's deployment 17 on a whole card, tenant 2's
// deployment 21 on a quarter of one.
func cardSample(h, minute int) (time.Time, rollup.CardTimeSample) {
	at := time.UnixMilli(meteringHour(h) + int64(minute)*minuteMS)
	return at, rollup.SampleCardTime(at, time.Minute, []rollup.CardHolding{
		{TenantID: 1, OwnerAccountID: 4, DeploymentID: 17, Cards: []rollup.HeldCard{{Model: "H20", Share: 1}}},
		{TenantID: 2, OwnerAccountID: 9, DeploymentID: 21, Cards: []rollup.HeldCard{{Model: "H20", Share: 0.25}}},
	})
}

// Each minute adds its card time to the hour's rows, each tenant's through
// its handle, and counts one sample on the hour; the rows keep the tenant
// and owner they were sampled with.
func TestCommitMeteringMinuteAddsCardTimeAndCountsTheSample(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 10)
	for minute := 1; minute <= 2; minute++ {
		at, sample := cardSample(10, minute)
		out, err := st.CommitMeteringMinute(ctx, MeteringMinute{Writer: "leader", NowMS: at.UnixMilli(), MinuteMS: at.UnixMilli(), Sampled: true, Card: sample})
		if err != nil {
			t.Fatal(err)
		}
		if out.CardRows != 2 || out.LateCardRows != 0 || len(out.Closed) != 0 {
			t.Fatalf("minute %d = %+v", minute, out)
		}
	}
	rows := cardRows(t, st)
	if len(rows) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	if r := rows[0]; r.HourMS != meteringHour(10) || r.TenantID != 1 || r.OwnerAccountID != 4 || r.DeploymentID != 17 || r.GPUModel != "H20" ||
		r.CardMS != 120_000 || r.WholeCardSeconds != 120 || r.InstanceSeconds != 120 {
		t.Fatalf("tenant 1 = %+v", r)
	}
	if r := rows[1]; r.TenantID != 2 || r.OwnerAccountID != 9 || r.CardMS != 30_000 || r.WholeCardSeconds != 120 {
		t.Fatalf("tenant 2 = %+v", r)
	}
	if p := periodsByHour(t, st)[meteringHour(10)]; p.CardSamples != 2 || p.ClosedAtMS != nil {
		t.Fatalf("period = %+v, want 2 samples and open", p)
	}
}

// The hours before the anchor are not periods: a sample of one writes no
// card time and counts nowhere. A minute whose snapshot read failed counts
// no sample, so its hour shows the gap, and still closes what it can.
func TestCommitMeteringMinuteCountsNothingBeforeTheAnchorOrWithoutASample(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 10)
	at, sample := cardSample(9, 59)
	if out, err := st.CommitMeteringMinute(ctx, MeteringMinute{Writer: "leader", NowMS: at.UnixMilli(), MinuteMS: at.UnixMilli(), Sampled: true, Card: sample}); err != nil || out.CardRows != 0 {
		t.Fatalf("a sample before the anchor = %+v, %v", out, err)
	}
	at, _ = cardSample(10, 3)
	if _, err := st.CommitMeteringMinute(ctx, MeteringMinute{Writer: "leader", NowMS: at.UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	if rows := cardRows(t, st); len(rows) != 0 {
		t.Fatalf("card rows = %+v", rows)
	}
	periods := periodsByHour(t, st)
	if len(periods) != 1 || periods[meteringHour(10)].CardSamples != 0 {
		t.Fatalf("periods = %+v, want only the anchor with no sample", periods)
	}
}

// An hour closes once every live writer has written past it and a minute
// has passed since its end; a writer silent for more than five minutes no
// longer holds it, and one silent for more than a day is forgotten. Hours
// with no sample close too. A closed hour keeps its time and is never
// reopened, also when the clock steps back.
func TestCommitMeteringMinuteClosesTheHoursEveryWriterHasWritten(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 10)
	now := meteringHour(13) + 2*minuteMS
	writeMeteringWriter(t, st, MeteringWriter{ID: "leader", FlushedThroughMS: meteringHour(13), LastFlushMS: now})
	writeMeteringWriter(t, st, MeteringWriter{ID: "slow", FlushedThroughMS: meteringHour(12), LastFlushMS: now - minuteMS})
	writeMeteringWriter(t, st, MeteringWriter{ID: "stopped", FlushedThroughMS: meteringHour(10), LastFlushMS: now - 6*minuteMS})
	writeMeteringWriter(t, st, MeteringWriter{ID: "gone", FlushedThroughMS: meteringHour(1), LastFlushMS: now - 25*time.Hour.Milliseconds()})
	out, err := st.CommitMeteringMinute(ctx, MeteringMinute{Writer: "leader", NowMS: now})
	if err != nil {
		t.Fatal(err)
	}
	// The slow writer has written everything before 12:00.
	if len(out.Closed) != 2 || out.Closed[0] != meteringHour(10) || out.Closed[1] != meteringHour(11) || out.Forgotten != 1 {
		t.Fatalf("minute = %+v, want 10:00 and 11:00 closed and one writer forgotten", out)
	}
	periods := periodsByHour(t, st)
	for _, h := range []int{10, 11} {
		if p := periods[meteringHour(h)]; p.ClosedAtMS == nil || *p.ClosedAtMS != now {
			t.Fatalf("%d:00 = %+v, want closed at %d", h, p, now)
		}
	}
	if writers, _ := st.MeteringWriters(ctx); len(writers) != 3 {
		t.Fatalf("writers = %+v, want the one silent for a day gone", writers)
	}
	// The clock stepped back an hour: nothing reopens, nothing more closes,
	// and the closed hours keep their time.
	out, err = st.CommitMeteringMinute(ctx, MeteringMinute{Writer: "leader", NowMS: now - time.Hour.Milliseconds()})
	if err != nil || len(out.Closed) != 0 {
		t.Fatalf("after the clock stepped back = %+v, %v", out, err)
	}
	if through, _ := st.MeteringClosedThrough(ctx); through != meteringHour(11) {
		t.Fatalf("closed through %d, want 11:00", through)
	}
	if p := periodsByHour(t, st)[meteringHour(10)]; *p.ClosedAtMS != now {
		t.Fatalf("10:00 = %+v, want its first closing time", p)
	}
}

// The leader closes nothing while its own writer row is not alive: its own
// token writes are failing, and what it has not written would become late.
// A sample of a closed hour (a clock that stepped back) goes to the first
// open hour and is counted late.
func TestCommitMeteringMinuteClosesNothingWithoutItsOwnWriterAndMovesLateSamples(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 10)
	now := meteringHour(13) + 2*minuteMS
	writeMeteringWriter(t, st, MeteringWriter{ID: "leader", FlushedThroughMS: meteringHour(13), LastFlushMS: now - 6*minuteMS})
	writeMeteringWriter(t, st, MeteringWriter{ID: "other", FlushedThroughMS: meteringHour(13), LastFlushMS: now})
	if out, err := st.CommitMeteringMinute(ctx, MeteringMinute{Writer: "leader", NowMS: now}); err != nil || len(out.Closed) != 0 {
		t.Fatalf("a leader whose own row is stale closed %+v, %v", out, err)
	}
	writeMeteringWriter(t, st, MeteringWriter{ID: "leader", FlushedThroughMS: meteringHour(13), LastFlushMS: now})
	if out, err := st.CommitMeteringMinute(ctx, MeteringMinute{Writer: "leader", NowMS: now}); err != nil || len(out.Closed) != 3 {
		t.Fatalf("minute = %+v, %v, want 10:00 to 12:00 closed", out, err)
	}
	_, sample := cardSample(11, 30)
	out, err := st.CommitMeteringMinute(ctx, MeteringMinute{Writer: "leader", NowMS: now + minuteMS, MinuteMS: now + minuteMS, Sampled: true, Card: sample})
	if err != nil || out.CardRows != 2 || out.LateCardRows != 2 {
		t.Fatalf("a late sample = %+v, %v", out, err)
	}
	for _, r := range cardRows(t, st) {
		if r.HourMS != meteringHour(13) {
			t.Fatalf("card row %+v, want it in 13:00, the first open hour", r)
		}
	}
	periods := periodsByHour(t, st)
	if periods[meteringHour(11)].CardSamples != 0 || periods[meteringHour(13)].CardSamples != 1 {
		t.Fatalf("periods = %+v, want the sample counted in 13:00", periods)
	}
}

// A minute from a leader whose term another member took over writes
// nothing: no card time, no sample, no closing.
func TestCommitMeteringMinuteFromAStaleLeaderWritesNothing(t *testing.T) {
	name := "metering-stale-leader"
	old, err := Open(memdb.DSN(t, name), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	anchorMetering(t, old, 10)
	now := meteringHour(12) + 2*minuteMS
	writeMeteringWriter(t, old, MeteringWriter{ID: "leader", FlushedThroughMS: meteringHour(12), LastFlushMS: now})
	if err := old.BeginSchedulingLeadership(t.Context()); err != nil {
		t.Fatal(err)
	}
	current, err := Open(memdb.DSN(t, name), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = current.Close() })
	if err := current.BeginSchedulingLeadership(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, sample := cardSample(11, 30)
	out, err := old.CommitMeteringMinute(t.Context(), MeteringMinute{Writer: "leader", NowMS: now, MinuteMS: now, Sampled: true, Card: sample})
	if !errors.Is(err, ErrStaleSchedulingGeneration) || out.CardRows != 0 || len(out.Closed) != 0 {
		t.Fatalf("a stale leader's minute = %+v, %v, want ErrStaleSchedulingGeneration", out, err)
	}
	if rows := cardRows(t, current); len(rows) != 0 {
		t.Fatalf("card rows = %+v", rows)
	}
	periods := periodsByHour(t, current)
	if len(periods) != 1 || periods[meteringHour(10)].ClosedAtMS != nil || periods[meteringHour(10)].CardSamples != 0 {
		t.Fatalf("periods = %+v, want the anchor untouched", periods)
	}
}

// The minute counts card time rows, not tenants: one tenant's two
// deployments are two rows. When live accumulation began after the anchor,
// the hours between are not periods either: a sample of one writes nothing.
func TestCommitMeteringMinuteCountsRowsAndStartsAtTheFirstPeriod(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 10)
	at := time.UnixMilli(meteringHour(11) + 5*minuteMS)
	sample := rollup.SampleCardTime(at, time.Minute, []rollup.CardHolding{
		{TenantID: 1, OwnerAccountID: 4, DeploymentID: 17, Cards: []rollup.HeldCard{{Model: "H20", Share: 1}}},
		{TenantID: 1, OwnerAccountID: 4, DeploymentID: 18, Cards: []rollup.HeldCard{{Model: "H20", Share: 1}}},
		{TenantID: 2, OwnerAccountID: 9, DeploymentID: 21, Cards: []rollup.HeldCard{{Model: "H20", Share: 1}}},
	})
	out, err := st.CommitMeteringMinute(ctx, MeteringMinute{Writer: "leader", NowMS: at.UnixMilli(), MinuteMS: at.UnixMilli(), Sampled: true, Card: sample})
	if err != nil || out.CardRows != 3 {
		t.Fatalf("minute = %+v, %v, want 3 card rows", out, err)
	}
	// Live accumulation began at 11:30: 11:00 is no period, 12:00 is.
	live := meteringHour(11) + 30*minuteMS
	out, err = st.CommitMeteringMinute(ctx, MeteringMinute{Writer: "leader", NowMS: at.UnixMilli(), LiveSinceMS: live, MinuteMS: at.UnixMilli(), Sampled: true, Card: sample})
	if err != nil || out.CardRows != 0 {
		t.Fatalf("a sample before the first period = %+v, %v", out, err)
	}
	if p := periodsByHour(t, st)[meteringHour(11)]; p.CardSamples != 1 {
		t.Fatalf("11:00 = %+v, want only the first sample counted", p)
	}
	at12, sample12 := cardSample(12, 1)
	if out, err := st.CommitMeteringMinute(ctx, MeteringMinute{Writer: "leader", NowMS: at12.UnixMilli(), LiveSinceMS: live, MinuteMS: at12.UnixMilli(), Sampled: true, Card: sample12}); err != nil || out.CardRows != 2 {
		t.Fatalf("a sample of the first period = %+v, %v", out, err)
	}
}

// The state names the first period (the later of the anchor and the first
// whole hour of live accumulation), the hour the moment falls in with its
// sampled minutes (0 while it has no period row), and the last closed hour
// (0 before any).
func TestMeteringStateReadsTheLastClosedHourAndTheSampledMinutes(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 10)
	got, err := st.MeteringState(ctx, meteringHour(10)+30*minuteMS, meteringHour(9))
	if err != nil || got != (MeteringState{FirstPeriodMS: meteringHour(10), HourMS: meteringHour(10)}) {
		t.Fatalf("before any sample = %+v, %v", got, err)
	}
	now := meteringHour(12) + 5*minuteMS
	writeMeteringWriter(t, st, MeteringWriter{ID: "leader", FlushedThroughMS: meteringHour(12), LastFlushMS: now})
	// Live accumulation began at 10:01, so the first period, where closing
	// starts, is 11:00.
	liveSince := meteringHour(10) + minuteMS
	for minute := 3; minute <= 5; minute++ {
		_, sample := cardSample(12, minute)
		if _, err := st.CommitMeteringMinute(ctx, MeteringMinute{Writer: "leader", NowMS: meteringHour(12) + int64(minute)*minuteMS, LiveSinceMS: liveSince, MinuteMS: meteringHour(12) + int64(minute)*minuteMS, Sampled: true, Card: sample}); err != nil {
			t.Fatal(err)
		}
	}
	got, err = st.MeteringState(ctx, now+30_000, liveSince)
	if want := (MeteringState{FirstPeriodMS: meteringHour(11), ClosedThroughMS: meteringHour(11), HourMS: meteringHour(12), CardSamples: 3}); err != nil || got != want {
		t.Fatalf("state = %+v, %v; want %+v", got, err, want)
	}
	// The next hour has no row yet.
	if got, err := st.MeteringState(ctx, meteringHour(13), 0); err != nil || got.HourMS != meteringHour(13) || got.CardSamples != 0 || got.ClosedThroughMS != meteringHour(11) {
		t.Fatalf("next hour = %+v, %v", got, err)
	}
	// A failed read is an error, not a zero state.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.MeteringState(cancelled, now, 0); err == nil {
		t.Fatal("a read on a cancelled context succeeded")
	}
}

// A drop recorded on an open hour is kept as the hour is sampled and
// closed: neither touches dropped_rows. The drop is recorded on the hour the
// dropped usage belongs to when that hour is still open, and two dropped
// writes of the same row count it once.
//
//	CGO_ENABLED=0 go test -tags tenantguard -run '^TestARecordedDropSurvivesSamplingAndClosing$' ./internal/server/store/
func TestARecordedDropSurvivesSamplingAndClosing(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 10)
	at := meteringHour(10) + 5*minuteMS
	pending := []PendingUsage{{Stamp: at - 2*minuteMS, Delta: usageOf(17, meteringHour(10), 2)}, {Stamp: at - minuteMS, Delta: usageOf(17, meteringHour(10), 3)}}
	out, err := st.FlushTokenUsage(ctx, TokenFlush{Writer: "w9", AtMS: at, Stamp: at, RowSeen: true, Final: true, Pending: pending})
	if err != nil || out.Dropped != 2 || out.DroppedRows != 1 || out.DroppedRequests != 5 || out.DroppedRecordedHourMS != meteringHour(10) {
		t.Fatalf("drop = %+v, %v, want two writes of one row dropped and recorded on 10:00", out, err)
	}
	writeMeteringWriter(t, st, MeteringWriter{ID: "leader", FlushedThroughMS: meteringHour(10), LastFlushMS: at + minuteMS})
	_, sample := cardSample(10, 6)
	if _, err := st.CommitMeteringMinute(ctx, MeteringMinute{Writer: "leader", NowMS: at + minuteMS, MinuteMS: at + minuteMS, Sampled: true, Card: sample}); err != nil {
		t.Fatal(err)
	}
	now := meteringHour(12) + 2*minuteMS
	writeMeteringWriter(t, st, MeteringWriter{ID: "leader", FlushedThroughMS: meteringHour(12), LastFlushMS: now})
	minute, err := st.CommitMeteringMinute(ctx, MeteringMinute{Writer: "leader", NowMS: now})
	if err != nil || len(minute.Closed) != 2 || minute.Closed[0] != meteringHour(10) {
		t.Fatalf("closing = %+v, %v, want 10:00 and 11:00 closed", minute, err)
	}
	if p := periodsByHour(t, st)[meteringHour(10)]; p.ClosedAtMS == nil || p.CardSamples != 1 || p.DroppedRows != 1 {
		t.Fatalf("10:00 = %+v, want it closed with its sample and its recorded drop", p)
	}
	if state, err := st.MeteringState(ctx, now, 0); err != nil || state.DroppedRows != 1 || state.DroppedLatestRecordedHourMS != meteringHour(10) {
		t.Fatalf("state = %+v, %v", state, err)
	}
}
