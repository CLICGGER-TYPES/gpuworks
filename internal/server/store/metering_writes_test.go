package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/rollup"
)

// Run with the tag the store's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestFlushTokenUsage|TestUsage' ./internal/server/store/

// meteringHour is the start of the hour h of 2026-06-01 UTC, in ms: well
// before the anchor the migration wrote, so the hours these tests close are
// free.
func meteringHour(h int) int64 {
	return time.Date(2026, 6, 1, h, 0, 0, 0, time.UTC).UnixMilli()
}

// anchorMetering replaces the anchor the migration wrote (the next whole hour
// of the real clock) with the hour h of meteringHour.
func anchorMetering(t *testing.T, st *Store, h int) {
	t.Helper()
	if err := st.db.Exec(`DELETE FROM metering_periods`).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.db.Create(&MeteringPeriod{HourMS: meteringHour(h)}).Error; err != nil {
		t.Fatal(err)
	}
}

func meteringWriter(t *testing.T, st *Store, id string) MeteringWriter {
	t.Helper()
	var row MeteringWriter
	if err := st.db.Where("id = ?", id).Take(&row).Error; err != nil {
		t.Fatalf("writer %s: %v", id, err)
	}
	return row
}

// usageRequests is the requests of each usage hour row of a deployment, by
// hour, in the default tenant.
func usageRequests(t *testing.T, st *Store, deployment uint) map[int64]int64 {
	t.Helper()
	var rows []UsageHourly
	if err := st.db.Where("deployment_id = ?", deployment).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := map[int64]int64{}
	for _, r := range rows {
		if r.TenantID != DefaultTenantID {
			t.Fatalf("row %+v is not the default tenant's", r)
		}
		out[r.HourMS] += r.Requests
	}
	return out
}

func closeMeteringHours(t *testing.T, st *Store, hours ...int64) {
	t.Helper()
	for _, h := range hours {
		closed := h + time.Hour.Milliseconds() + time.Minute.Milliseconds()
		if err := st.db.Create(&MeteringPeriod{HourMS: h, ClosedAtMS: &closed}).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func usageOf(deployment uint, hour int64, requests int64) map[rollup.UsageKey]rollup.Usage {
	return map[rollup.UsageKey]rollup.Usage{{HourMS: hour, UserID: 1, DeploymentID: deployment}: {Requests: requests}}
}

// A final write marks the writer done, holding no hour open; a later write
// that is not final (the process serves again) starts it at the watermark
// of that write, also when the clock stepped back since.
func TestFlushTokenUsageFinalMarksTheWriterDone(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	at := meteringHour(11) + 30*time.Second.Milliseconds()
	if _, err := st.FlushTokenUsage(ctx, TokenFlush{Writer: "w1", AtMS: at, Stamp: 10, Final: true}); err != nil {
		t.Fatal(err)
	}
	if got := meteringWriter(t, st, "w1"); got.FlushedThroughMS != MeteringWriterDone || got.LastFlushMS != 10 {
		t.Fatalf("after a final write %+v, want it done with stamp 10", got)
	}
	// Half a minute into 10:00 the 9:00 hour may still get a request.
	if _, err := st.FlushTokenUsage(ctx, TokenFlush{Writer: "w1", MemberID: 3, AtMS: meteringHour(10) + 30_000, Stamp: 11}); err != nil {
		t.Fatal(err)
	}
	if got := meteringWriter(t, st, "w1"); got.FlushedThroughMS != meteringHour(9) || got.LastFlushMS != 11 || got.MemberID != 3 {
		t.Fatalf("started again = %+v, want watermark 9:00, stamp 11, member 3", got)
	}
}

// Every write writes the writer's row, an empty one too, so an hour nobody
// served still closes. The watermark follows the time the delta was taken
// and never moves back when the clock does; the stamp is what the writer
// gave.
func TestFlushTokenUsageWritesTheRowAndNeverMovesTheWatermarkBack(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	out, err := st.FlushTokenUsage(ctx, TokenFlush{Writer: "w1", MemberID: 2, AtMS: meteringHour(10) + 2*60_000, Stamp: 500})
	if err != nil || out != (TokenFlushResult{}) {
		t.Fatalf("empty write = %+v, %v", out, err)
	}
	if got := meteringWriter(t, st, "w1"); got.FlushedThroughMS != meteringHour(10) || got.LastFlushMS != 500 || got.MemberID != 2 {
		t.Fatalf("after an empty write %+v, want watermark 10:00 and stamp 500", got)
	}
	// The clock stepped back an hour: the watermark stays, the stamp moves on.
	if _, err := st.FlushTokenUsage(ctx, TokenFlush{Writer: "w1", MemberID: 2, AtMS: meteringHour(9) + 30*60_000, Stamp: 501, Delta: usageOf(17, meteringHour(9), 2)}); err != nil {
		t.Fatal(err)
	}
	if got := meteringWriter(t, st, "w1"); got.FlushedThroughMS != meteringHour(10) || got.LastFlushMS != 501 {
		t.Fatalf("after the clock stepped back %+v, want watermark 10:00 and stamp 501", got)
	}
	if got := usageRequests(t, st, 17); got[meteringHour(9)] != 2 {
		t.Fatalf("usage = %v, want 2 requests at 9:00 (no hour closed yet)", got)
	}
	if _, err := st.FlushTokenUsage(ctx, TokenFlush{}); !errors.Is(err, ErrTokenWriteRolledBack) {
		t.Fatalf("a write without a writer = %v, want it refused as rolled back", err)
	}
}

// A closed hour never changes: a delta of it, or of an hour before it, goes
// to the first open hour and is counted late; a delta of an open hour stays.
// Rows that meet in the open hour add up.
func TestFlushTokenUsageMovesClosedHoursToTheFirstOpenOne(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 0)
	closeMeteringHours(t, st, meteringHour(9), meteringHour(10))
	if through, err := st.MeteringClosedThrough(ctx); err != nil || through != meteringHour(10) {
		t.Fatalf("closed through = %d, %v, want 10:00", through, err)
	}
	delta := usageOf(17, meteringHour(8), 1)
	for k, u := range usageOf(17, meteringHour(10), 2) {
		delta[k] = u
	}
	for k, u := range usageOf(17, meteringHour(11), 4) {
		delta[k] = u
	}
	for k, u := range usageOf(18, meteringHour(10), 8) {
		delta[k] = u
	}
	out, err := st.FlushTokenUsage(ctx, TokenFlush{Writer: "w1", AtMS: meteringHour(11) + 5*60_000, Stamp: 1, Delta: delta})
	if err != nil {
		t.Fatal(err)
	}
	// Three rows moved (17 at 8:00 and 10:00, 18 at 10:00) into two.
	if out.Rows != 2 || out.LateRows != 3 {
		t.Fatalf("result = %+v, want 2 rows written and the 3 rows that moved counted late", out)
	}
	if got := usageRequests(t, st, 17); len(got) != 1 || got[meteringHour(11)] != 7 {
		t.Fatalf("deployment 17 = %v, want 7 requests at 11:00 only", got)
	}
	if got := usageRequests(t, st, 18); len(got) != 1 || got[meteringHour(11)] != 8 {
		t.Fatalf("deployment 18 = %v, want 8 requests at 11:00 only", got)
	}
}

// A write whose outcome was unknown is resolved by the next one from the
// writer's row: every write carries the pending ones before it, so a pending
// write with a stamp at or below the row's committed and is left out, and
// one above it did not and is added. Here write 100 committed though its
// caller saw an error, write 101 failed before it committed, and write 102
// carries both.
func TestFlushTokenUsageDropsAPendingWriteThatCommitted(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	at := meteringHour(10) + 5*60_000
	first := usageOf(17, meteringHour(10), 1)
	if _, err := st.FlushTokenUsage(ctx, TokenFlush{Writer: "w1", AtMS: at, Stamp: 100, Delta: first}); err != nil {
		t.Fatal(err)
	}
	pending := []PendingUsage{{Stamp: 100, Delta: first}, {Stamp: 101, Delta: usageOf(17, meteringHour(10), 2)}}
	out, err := st.FlushTokenUsage(ctx, TokenFlush{Writer: "w1", AtMS: at + 120_000, Stamp: 102, Delta: usageOf(17, meteringHour(10), 4), Pending: pending})
	if err != nil {
		t.Fatal(err)
	}
	if out.Resolved != 1 {
		t.Fatalf("result = %+v, want the write that committed resolved", out)
	}
	if got := usageRequests(t, st, 17); got[meteringHour(10)] != 7 {
		t.Fatalf("usage = %v, want 1+2+4 requests, the committed write counted once", got)
	}
	if got := meteringWriter(t, st, "w1"); got.LastFlushMS != 102 {
		t.Fatalf("writer = %+v, want stamp 102", got)
	}
	// A writer without a row whose pending write is recent: had it
	// committed, the row would be there, so it is added.
	out, err = st.FlushTokenUsage(ctx, TokenFlush{Writer: "w2", AtMS: at, Stamp: at, Pending: []PendingUsage{{Stamp: at - 60_000, Delta: usageOf(18, meteringHour(10), 3)}}})
	if err != nil || out.Resolved != 0 || out.Dropped != 0 || out.Rows != 1 {
		t.Fatalf("a writer without a row = %+v, %v, want its recent pending write added", out, err)
	}
	if got := usageRequests(t, st, 18); got[meteringHour(10)] != 3 {
		t.Fatalf("usage = %v, want the recent pending write's 3 requests", got)
	}
	// A writer cut off for a day: its row was forgotten, and a pending
	// write as old as that may have committed before. It is dropped, not
	// counted a second time; the newer one is added.
	late := at + 25*time.Hour.Milliseconds()
	pending = []PendingUsage{{Stamp: at, Delta: usageOf(19, meteringHour(10), 5)}, {Stamp: late - 60_000, Delta: usageOf(19, meteringHour(10), 6)}}
	out, err = st.FlushTokenUsage(ctx, TokenFlush{Writer: "w3", AtMS: late, Stamp: late, Pending: pending})
	if err != nil || out.Dropped != 1 || out.DroppedRows != 1 || out.DroppedRequests != 5 || out.Resolved != 0 {
		t.Fatalf("a forgotten writer = %+v, %v, want the day-old pending write dropped", out, err)
	}
	if got := usageRequests(t, st, 19); got[meteringHour(10)] != 6 {
		t.Fatalf("usage = %v, want only the newer pending write's 6 requests", got)
	}
	// A writer that saw its row before and finds it gone was forgotten
	// (here by a closer whose clock ran a day ahead): even a recent pending
	// write may have committed before, and is dropped.
	out, err = st.FlushTokenUsage(ctx, TokenFlush{Writer: "w4", AtMS: at, Stamp: at, RowSeen: true, Pending: []PendingUsage{{Stamp: at - 60_000, Delta: usageOf(20, meteringHour(10), 7)}}})
	if err != nil || out.Dropped != 1 || out.DroppedRequests != 7 || out.Rows != 0 {
		t.Fatalf("a writer whose seen row is gone = %+v, %v, want its pending write dropped", out, err)
	}
	if got := usageRequests(t, st, 20); len(got) != 0 {
		t.Fatalf("usage = %v, want the dropped write counted nowhere", got)
	}
	// Both drops went to the open hour their writes added to, the anchor
	// (nothing is closed): the second added to the count of the first.
	var anchor MeteringPeriod
	if err := st.db.Order("hour_ms").Take(&anchor).Error; err != nil || anchor.DroppedRows != 2 || anchor.ClosedAtMS != nil {
		t.Fatalf("anchor period = %+v, %v, want it open with the 2 dropped rows of w3 and w4", anchor, err)
	}
}

// A write that fails leaves nothing: no usage and the writer's row as it
// was. One that failed before its commit was asked for says so, so the
// writer gives its delta back instead of keeping it pending.
func TestFlushTokenUsageThatFailsWritesNothing(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	if _, err := st.FlushTokenUsage(ctx, TokenFlush{Writer: "w1", AtMS: meteringHour(10), Stamp: 1}); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.FlushTokenUsage(cancelled, TokenFlush{Writer: "w1", AtMS: meteringHour(11), Stamp: 2, Delta: usageOf(17, meteringHour(10), 1)}); !errors.Is(err, ErrTokenWriteRolledBack) || !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled write = %v, want it rolled back for the cancellation", err)
	}
	if got := usageRequests(t, st, 17); len(got) != 0 {
		t.Fatalf("usage = %v after a failed write", got)
	}
	if got := meteringWriter(t, st, "w1"); got.LastFlushMS != 1 {
		t.Fatalf("writer = %+v after a failed write, want stamp 1", got)
	}
}

// The other writer of token usage, the seeding of an experience
// environment's history (AddUsage), keeps closed hours as they are too; the
// history before the anchor is no period and lands where it was, also once
// hours have closed. A late write of an hour before the anchor stays there
// too.
func TestFlushTokenUsageAndAddUsageLeaveClosedHoursAlone(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 8)
	closeMeteringHours(t, st, meteringHour(9))
	if err := st.AddUsage(ctx, usageOf(17, meteringHour(9), 3)); err != nil {
		t.Fatal(err)
	}
	if got := usageRequests(t, st, 17); len(got) != 1 || got[meteringHour(10)] != 3 {
		t.Fatalf("usage = %v, want 3 requests at 10:00, none in the closed 9:00", got)
	}
	if err := st.AddUsage(ctx, usageOf(18, meteringHour(6), 2)); err != nil {
		t.Fatal(err)
	}
	if got := usageRequests(t, st, 18); len(got) != 1 || got[meteringHour(6)] != 2 {
		t.Fatalf("seeded history = %v, want 2 requests at 6:00, before the anchor", got)
	}
	out, err := st.FlushTokenUsage(ctx, TokenFlush{Writer: "w1", AtMS: meteringHour(11), Stamp: 1, Delta: usageOf(19, meteringHour(7), 1)})
	if err != nil || out.LateRows != 0 {
		t.Fatalf("a write before the anchor = %+v, %v, want it not late", out, err)
	}
}

// A pending write dropped because its writer's row was forgotten is counted
// on the period row of the open hour the dropping write adds to, so the
// undercount stays readable after the process is gone. Here the write
// committed though its caller saw an error, and a closer whose clock ran a
// day ahead forgot the row a minute later.
//
//	CGO_ENABLED=0 go test -tags tenantguard -run '^TestADroppedPendingWriteIsCountedOnTheOpenPeriod$' ./internal/server/store/
func TestADroppedPendingWriteIsCountedOnTheOpenPeriod(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 10)
	at := meteringHour(10) + 5*60_000
	if _, err := st.FlushTokenUsage(ctx, TokenFlush{Writer: "w1", AtMS: at, Stamp: at}); err != nil {
		t.Fatal(err)
	}
	pending := usageOf(17, meteringHour(10), 3)
	for k, u := range usageOf(18, meteringHour(10), 4) {
		pending[k] = u
	}
	if _, err := st.FlushTokenUsage(ctx, TokenFlush{Writer: "w1", AtMS: at + 60_000, Stamp: at + 60_000, Delta: pending}); err != nil {
		t.Fatal(err)
	}
	ahead := at + 25*time.Hour.Milliseconds()
	if _, err := st.FlushTokenUsage(ctx, TokenFlush{Writer: "leader", AtMS: ahead, Stamp: ahead}); err != nil {
		t.Fatal(err)
	}
	minute, err := st.CommitMeteringMinute(ctx, MeteringMinute{Writer: "leader", NowMS: ahead})
	if err != nil || minute.Forgotten != 1 || len(minute.Closed) == 0 {
		t.Fatalf("the closer a day ahead = %+v, %v, want w1 forgotten and hours closed", minute, err)
	}
	closed, err := st.MeteringClosedThrough(ctx)
	if err != nil {
		t.Fatal(err)
	}
	out, err := st.FlushTokenUsage(ctx, TokenFlush{Writer: "w1", AtMS: at + 120_000, Stamp: at + 120_000, RowSeen: true, Pending: []PendingUsage{{Stamp: at + 60_000, Delta: pending}}})
	if err != nil || out.Dropped != 1 || out.DroppedRows != 2 || out.DroppedRequests != 7 || out.DroppedRecordedHourMS != closed+time.Hour.Milliseconds() {
		t.Fatalf("result = %+v, %v; want 2 rows of 7 requests dropped, counted on %d", out, err, closed+time.Hour.Milliseconds())
	}
	if got := usageRequests(t, st, 17); got[meteringHour(10)] != 3 || len(got) != 1 {
		t.Fatalf("deployment 17 = %v, want its 3 requests once", got)
	}
	state, err := st.MeteringState(ctx, ahead, 0)
	if err != nil || state.DroppedRows != 2 || state.DroppedLatestRecordedHourMS != out.DroppedRecordedHourMS {
		t.Fatalf("state = %+v, %v; want 2 dropped rows, latest at %d", state, err, out.DroppedRecordedHourMS)
	}
	if p := periodsByHour(t, st)[out.DroppedRecordedHourMS]; p.ClosedAtMS != nil || p.DroppedRows != 2 {
		t.Fatalf("period %d = %+v, want it open with 2 dropped rows", out.DroppedRecordedHourMS, p)
	}
}
