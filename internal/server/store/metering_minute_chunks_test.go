package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/metering"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// A minute is written in transactions of at most cardTimeMinuteChunk card
// time rows, each row taking the minute once (ADR 0103 decision 2,
// amendment of 2026-12-10):
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestAMeteringMinute|TestAMinute|TestASampledMinute|TestALateMinute|TestAStaleLeaderStops|TestATermAfterALeader|TestLastMeteringMinute' ./internal/server/store/

// wideSample is a minute's sample at hour h plus minute minutes: n
// deployments, each on one whole card, alternately in tenants 1 and 2.
func wideSample(h, minute, n int) (time.Time, rollup.CardTimeSample) {
	at := time.UnixMilli(meteringHour(h) + int64(minute)*minuteMS)
	holdings := make([]rollup.CardHolding, n)
	for i := range holdings {
		holdings[i] = rollup.CardHolding{TenantID: uint(1 + i%2), OwnerAccountID: 4, DeploymentID: uint(100 + i), Cards: []rollup.HeldCard{{Model: "H20", Share: 1}}}
	}
	return at, rollup.SampleCardTime(at, time.Minute, holdings)
}

// assertMinutesWithinSamples checks that no card time row of hour h holds
// more minutes than the hour counted, whole and partial, that the hour
// counts samples whole and partial, and, unless want is nil, that each row
// holds want minutes by deployment (a deployment missing from want holds
// none).
func assertMinutesWithinSamples(t *testing.T, st *Store, h int, samples, partial int64, want map[uint]int64) {
	t.Helper()
	p := periodsByHour(t, st)[meteringHour(h)]
	if p.CardSamples != samples || p.PartialSamples != partial {
		t.Fatalf("hour %d = %+v, want %d samples and %d partial", h, p, samples, partial)
	}
	got := map[uint]int64{}
	for _, r := range cardRows(t, st) {
		if r.HourMS != meteringHour(h) {
			continue
		}
		minutes := r.CardMS / minuteMS
		if minutes > p.CardSamples+p.PartialSamples {
			t.Fatalf("deployment %d holds %d minutes, its hour counted %d and %d partial", r.DeploymentID, minutes, p.CardSamples, p.PartialSamples)
		}
		got[r.DeploymentID] = minutes
	}
	if want == nil {
		return
	}
	for dep, n := range want {
		if got[dep] != n {
			t.Fatalf("deployment %d holds %d minutes, want %d (rows %v)", dep, got[dep], n, got)
		}
	}
	for dep, n := range got {
		if _, ok := want[dep]; !ok && n != 0 {
			t.Fatalf("deployment %d holds %d minutes, want none", dep, n)
		}
	}
}

// all5 is n minutes on each of wideSample's five deployments.
func all5(n int64) map[uint]int64 {
	return map[uint]int64{100: n, 101: n, 102: n, 103: n, 104: n}
}

// Five rows in chunks of two are three transactions; together they add the
// minute once, as one transaction would, count one whole sample, and the
// last one closes the hours. Written again, the minute changes nothing.
func TestAMeteringMinuteIsWrittenInChunksThatAddUpToOneMinute(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 10)
	at, sample := wideSample(11, 3, 5)
	now := at.UnixMilli()
	writeMeteringWriter(t, st, MeteringWriter{ID: "leader", FlushedThroughMS: meteringHour(11), LastFlushMS: now})
	minute := MeteringMinute{Writer: "leader", NowMS: now, MinuteMS: now, Sampled: true, Card: sample}
	var between []int
	out, err := st.commitMeteringMinuteIn(ctx, minute, 2, func(committed int) error {
		between = append(between, committed)
		// Between two transactions the minute is begun and not finished.
		assertMinutesWithinSamples(t, st, 11, 0, 1, nil)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(between) != 2 || between[0] != 1 || between[1] != 2 {
		t.Fatalf("calls between transactions = %v, want [1 2]: three transactions", between)
	}
	if out.CardRows != 5 || out.LateCardRows != 0 || len(out.Closed) != 1 || out.Closed[0] != meteringHour(10) {
		t.Fatalf("minute = %+v, want 5 rows and 10:00 closed", out)
	}
	if p := periodsByHour(t, st)[meteringHour(11)]; p.StartedMinuteMS != now || p.FinishedMinuteMS != now || p.ClosedAtMS != nil {
		t.Fatalf("11:00 = %+v, want the minute keyed %d begun and finished, open", p, now)
	}
	assertMinutesWithinSamples(t, st, 11, 1, 0, all5(1))
	for _, r := range cardRows(t, st) {
		if r.LastMinuteMS != now {
			t.Fatalf("row %+v, want last_minute_ms %d", r, now)
		}
	}
	if _, err := st.commitMeteringMinuteIn(ctx, minute, 2, nil); err != nil {
		t.Fatal(err)
	}
	assertMinutesWithinSamples(t, st, 11, 1, 0, all5(1))
}

// A minute cut after its first transaction has counted itself partial and
// written that chunk's rows, so no row holds more minutes than its hour
// counted. Written again with its key, every chunk again, it completes the
// rows it missed, moves to a whole sample and adds nothing twice; the next
// minute counts as usual.
func TestAMinuteCutAfterItsFirstChunkCountsNothingTwice(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 10)
	at, sample := wideSample(11, 3, 5)
	key := at.UnixMilli()
	minute := MeteringMinute{Writer: "leader", NowMS: key, MinuteMS: key, Sampled: true, Card: sample}
	cut := errors.New("the leader stopped")
	out, err := st.commitMeteringMinuteIn(ctx, minute, 2, func(int) error { return cut })
	if !errors.Is(err, cut) || out.CardRows != 2 {
		t.Fatalf("a cut minute = %+v, %v, want the first chunk's 2 rows and the cut", out, err)
	}
	// Rows are written by tenant: tenant 1's deployments 100, 102, 104 come
	// first, and the first chunk is two of them.
	assertMinutesWithinSamples(t, st, 11, 0, 1, map[uint]int64{100: 1, 102: 1})
	if state, err := st.MeteringState(ctx, key, 0); err != nil || state.CardSamples != 0 || state.PartialSamples != 1 || state.MinuteKeyLeadMS != 0 {
		t.Fatalf("state after a cut minute = %+v, %v, want it partial", state, err)
	}

	again, err := st.commitMeteringMinuteIn(ctx, minute, 2, nil)
	if err != nil || again.CardRows != 5 {
		t.Fatalf("the minute written again = %+v, %v", again, err)
	}
	assertMinutesWithinSamples(t, st, 11, 1, 0, all5(1))

	next := MeteringMinute{Writer: "leader", NowMS: key + minuteMS, MinuteMS: key + minuteMS, Sampled: true, Card: sample}
	if _, err := st.commitMeteringMinuteIn(ctx, next, 2, nil); err != nil {
		t.Fatal(err)
	}
	if p := periodsByHour(t, st)[meteringHour(11)]; p.StartedMinuteMS != key+minuteMS || p.FinishedMinuteMS != key+minuteMS {
		t.Fatalf("11:00 = %+v, want the next minute begun and finished", p)
	}
	assertMinutesWithinSamples(t, st, 11, 2, 0, all5(2))
}

// A minute whose last transaction fails, after its last card time rows and
// before its sample would count whole, takes both back: they commit
// together. It stays partial, and the next minute is counted whole on its
// own, so the hour shows one whole and one partial minute.
func TestAMinuteCutInItsLastTransactionStaysPartial(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 10)
	at, sample := wideSample(11, 3, 5)
	key := at.UnixMilli()
	if err := st.db.Exec(`CREATE TRIGGER fail_whole_sample BEFORE UPDATE OF card_samples ON metering_periods BEGIN SELECT RAISE(ABORT, 'the sample could not be counted'); END`).Error; err != nil {
		t.Fatal(err)
	}
	out, err := st.commitMeteringMinuteIn(ctx, MeteringMinute{Writer: "leader", NowMS: key, MinuteMS: key, Sampled: true, Card: sample}, 2, nil)
	if err == nil || out.CardRows != 4 {
		t.Fatalf("a minute whose last transaction failed = %+v, %v, want the first two chunks' 4 rows and the error", out, err)
	}
	// Tenant 1's rows 100, 102 and 104 come first: the last chunk is
	// tenant 2's 103.
	assertMinutesWithinSamples(t, st, 11, 0, 1, map[uint]int64{100: 1, 101: 1, 102: 1, 104: 1})
	if err := st.db.Exec(`DROP TRIGGER fail_whole_sample`).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := st.commitMeteringMinuteIn(ctx, MeteringMinute{Writer: "leader", NowMS: key + minuteMS, MinuteMS: key + minuteMS, Sampled: true, Card: sample}, 2, nil); err != nil {
		t.Fatal(err)
	}
	assertMinutesWithinSamples(t, st, 11, 1, 1, map[uint]int64{100: 2, 101: 2, 102: 2, 103: 1, 104: 2})
	// The cut minute written again after a later one is refused and
	// changes nothing.
	if _, err := st.commitMeteringMinuteIn(ctx, MeteringMinute{Writer: "leader", NowMS: key, MinuteMS: key, Sampled: true, Card: sample}, 2, nil); !errors.Is(err, errMeteringMinuteSuperseded) {
		t.Fatalf("the cut minute written again after a later one = %v, want errMeteringMinuteSuperseded", err)
	}
	assertMinutesWithinSamples(t, st, 11, 1, 1, map[uint]int64{100: 2, 101: 2, 102: 2, 103: 1, 104: 2})
}

// A leader whose term another member takes between two transactions of a
// minute writes nothing more: the later chunks are refused, and what the
// first wrote stays counted partial. The new leader's minutes count whole,
// and the hour closes with the cut minute still partial.
func TestAStaleLeaderStopsBetweenTheChunksOfItsMinute(t *testing.T) {
	name := "metering-stale-mid-minute"
	old, err := Open(memdb.DSN(t, name), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	anchorMetering(t, old, 10)
	if err := old.BeginSchedulingLeadership(t.Context()); err != nil {
		t.Fatal(err)
	}
	current, err := Open(memdb.DSN(t, name), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = current.Close() })
	at, sample := wideSample(11, 3, 5)
	key := at.UnixMilli()
	out, err := old.commitMeteringMinuteIn(t.Context(), MeteringMinute{Writer: "old", NowMS: key, MinuteMS: key, Sampled: true, Card: sample}, 2,
		func(int) error { return current.BeginSchedulingLeadership(t.Context()) })
	if !errors.Is(err, ErrStaleSchedulingGeneration) || out.CardRows != 2 || len(out.Closed) != 0 {
		t.Fatalf("a minute whose leader lost its term = %+v, %v, want ErrStaleSchedulingGeneration after one chunk", out, err)
	}
	assertMinutesWithinSamples(t, current, 11, 0, 1, map[uint]int64{100: 1, 102: 1})

	last, err := current.LastMeteringMinute(t.Context())
	if err != nil || last != key {
		t.Fatalf("the new leader's keys begin above %d, %v, want the cut minute's %d", last, err, key)
	}
	next := key + minuteMS
	writeMeteringWriter(t, current, MeteringWriter{ID: "current", FlushedThroughMS: meteringHour(11), LastFlushMS: next})
	if _, err := current.commitMeteringMinuteIn(t.Context(), MeteringMinute{Writer: "current", NowMS: next, MinuteMS: next, Sampled: true, Card: sample}, 2, nil); err != nil {
		t.Fatal(err)
	}
	assertMinutesWithinSamples(t, current, 11, 1, 1, map[uint]int64{100: 2, 102: 2, 101: 1, 103: 1, 104: 1})

	// An hour later, every writer past 11:00, the hour closes as it stands.
	at12, sample12 := wideSample(12, 1, 5)
	now12 := at12.UnixMilli()
	writeMeteringWriter(t, current, MeteringWriter{ID: "current", FlushedThroughMS: meteringHour(12), LastFlushMS: now12})
	out, err = current.commitMeteringMinuteIn(t.Context(), MeteringMinute{Writer: "current", NowMS: now12, MinuteMS: now12, Sampled: true, Card: sample12}, 2, nil)
	if err != nil || !slices.Contains(out.Closed, meteringHour(11)) {
		t.Fatalf("the minute at 12:01 = %+v, %v, want 11:00 closed", out, err)
	}
	assertMinutesWithinSamples(t, current, 11, 1, 1, map[uint]int64{100: 2, 102: 2, 101: 1, 103: 1, 104: 1})
}

// A term after a leader whose clock ran an hour ahead goes on above its
// keys, so its minutes are each written once, on the hours of its own
// clock, and the lead shows in the metering state until the keys rejoin
// the clock.
func TestATermAfterALeaderAnHourAheadCountsEachMinuteOnce(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 10)
	// The predecessor's clock read 12:03 when this leader's reads 11:03.
	aheadAt, aheadSample := wideSample(12, 3, 5)
	ahead := aheadAt.UnixMilli()
	if _, err := st.CommitMeteringMinute(ctx, MeteringMinute{Writer: "old", NowMS: ahead, MinuteMS: ahead, Sampled: true, Card: aheadSample}); err != nil {
		t.Fatal(err)
	}
	last, err := st.LastMeteringMinute(ctx)
	if err != nil || last != ahead {
		t.Fatalf("last key = %d, %v", last, err)
	}
	for i := range 3 {
		at, sample := wideSample(11, 4+i, 5)
		key := metering.NextStamp(at.UnixMilli(), last)
		if key != ahead+int64(i)+1 {
			t.Fatalf("key %d = %d, want one above the last", i, key)
		}
		last = key
		if _, err := st.CommitMeteringMinute(ctx, MeteringMinute{Writer: "leader", NowMS: at.UnixMilli(), MinuteMS: key, Sampled: true, Card: sample}); err != nil {
			t.Fatal(err)
		}
		// No minute is skipped while the keys catch up: each adds one.
		assertMinutesWithinSamples(t, st, 11, int64(i)+1, 0, all5(int64(i)+1))
		state, err := st.MeteringState(ctx, at.UnixMilli(), 0)
		if err != nil || state.HourMS != meteringHour(11) || state.MinuteKeyLeadMS != key-at.UnixMilli() {
			t.Fatalf("state at 11:0%d = %+v, %v, want the key's lead %d", 4+i, state, err, key-at.UnixMilli())
		}
	}
	assertMinutesWithinSamples(t, st, 11, 3, 0, all5(3))
	assertMinutesWithinSamples(t, st, 12, 1, 0, all5(1))
	// Once the clock passes the keys, they follow it again.
	at, _ := wideSample(12, 10, 5)
	if key := metering.NextStamp(at.UnixMilli(), last); key != at.UnixMilli() {
		t.Fatalf("key at 12:10 = %d, want the clock's %d", key, at.UnixMilli())
	}
}

// Two metering terms of one process can overlap, the older one ending
// after the newer began. A minute of the older term whose hour has begun a
// later minute is refused before it writes any card time, so a row the
// later minute did not hold takes no minute that no sample count covers.
func TestAMinuteOvertakenOnItsHourWritesNothing(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 10)
	at, sample := wideSample(11, 3, 5)
	key := at.UnixMilli()
	if _, err := st.commitMeteringMinuteIn(ctx, MeteringMinute{Writer: "leader", NowMS: key, MinuteMS: key + 1, Sampled: true, Card: sample}, 2, nil); err != nil {
		t.Fatal(err)
	}
	// The older term's minute held one more deployment.
	older := rollup.SampleCardTime(at, time.Minute, []rollup.CardHolding{
		{TenantID: 1, OwnerAccountID: 4, DeploymentID: 100, Cards: []rollup.HeldCard{{Model: "H20", Share: 1}}},
		{TenantID: 1, OwnerAccountID: 4, DeploymentID: 200, Cards: []rollup.HeldCard{{Model: "H20", Share: 1}}},
	})
	out, err := st.commitMeteringMinuteIn(ctx, MeteringMinute{Writer: "leader", NowMS: key, MinuteMS: key, Sampled: true, Card: older}, 2, nil)
	if !errors.Is(err, errMeteringMinuteSuperseded) || out.CardRows != 0 {
		t.Fatalf("an overtaken minute = %+v, %v, want errMeteringMinuteSuperseded and no rows", out, err)
	}
	assertMinutesWithinSamples(t, st, 11, 1, 0, all5(1))
}

// A sampled minute in which no card was held writes no row and still counts
// a whole sample: the hour shows "no card held", not "not observed".
func TestASampledMinuteWithoutCardsCountsAWholeSample(t *testing.T) {
	st := newTestStore(t)
	anchorMetering(t, st, 10)
	at, sample := wideSample(11, 3, 0)
	out, err := st.commitMeteringMinuteIn(context.Background(), MeteringMinute{Writer: "leader", NowMS: at.UnixMilli(), MinuteMS: at.UnixMilli(), Sampled: true, Card: sample}, 2, nil)
	if err != nil || out.CardRows != 0 {
		t.Fatalf("a minute without cards = %+v, %v", out, err)
	}
	assertMinutesWithinSamples(t, st, 11, 1, 0, map[uint]int64{})
}

// A minute whose hour closed between two of its transactions writes no
// more of it: a closed hour's rows never change, and the cut minute stays
// partial.
func TestAMinuteStopsWhenItsHourClosesBetweenItsChunks(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 10)
	at, sample := wideSample(11, 3, 5)
	key := at.UnixMilli()
	out, err := st.commitMeteringMinuteIn(ctx, MeteringMinute{Writer: "leader", NowMS: key, MinuteMS: key, Sampled: true, Card: sample}, 2,
		func(int) error {
			return st.db.Model(&MeteringPeriod{}).Where("hour_ms = ?", meteringHour(11)).Update("closed_at_ms", key).Error
		})
	if !errors.Is(err, errMeteringHourClosedMidMinute) || out.CardRows != 2 {
		t.Fatalf("a minute whose hour closed part-way = %+v, %v, want the first chunk and errMeteringHourClosedMidMinute", out, err)
	}
	assertMinutesWithinSamples(t, st, 11, 0, 1, map[uint]int64{100: 1, 102: 1})
}

// A minute of a closed hour goes to the first open one in every chunk, and
// all its rows are counted late.
func TestALateMinuteGoesToTheFirstOpenHourInEveryChunk(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 10)
	closedAt := meteringHour(12)
	if err := st.db.Create(&MeteringPeriod{HourMS: meteringHour(11), ClosedAtMS: &closedAt}).Error; err != nil {
		t.Fatal(err)
	}
	at, sample := wideSample(11, 3, 5)
	out, err := st.commitMeteringMinuteIn(ctx, MeteringMinute{Writer: "leader", NowMS: at.UnixMilli(), MinuteMS: at.UnixMilli(), Sampled: true, Card: sample}, 2, nil)
	if err != nil || out.CardRows != 5 || out.LateCardRows != 5 {
		t.Fatalf("a late minute = %+v, %v, want 5 rows, all late", out, err)
	}
	assertMinutesWithinSamples(t, st, 12, 1, 0, all5(1))
	assertMinutesWithinSamples(t, st, 11, 0, 0, map[uint]int64{})
}

// A sampled minute without a key is refused before it writes anything.
func TestAMeteringMinuteWithoutAKeyWritesNothing(t *testing.T) {
	st := newTestStore(t)
	anchorMetering(t, st, 10)
	at, sample := wideSample(11, 3, 2)
	_, err := st.CommitMeteringMinute(context.Background(), MeteringMinute{Writer: "leader", NowMS: at.UnixMilli(), Sampled: true, Card: sample})
	if !errors.Is(err, errMeteringMinuteWithoutKey) {
		t.Fatalf("a minute without a key = %v", err)
	}
	if rows := cardRows(t, st); len(rows) != 0 {
		t.Fatalf("rows = %+v", rows)
	}
	if p := periodsByHour(t, st)[meteringHour(11)]; p.CardSamples != 0 || p.PartialSamples != 0 {
		t.Fatalf("11:00 = %+v", p)
	}
}

// LastMeteringMinute is the newest key any minute started with, over every
// period, including one a late sample went to: 0 before any.
func TestLastMeteringMinuteIsTheNewestStartedKey(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	anchorMetering(t, st, 10)
	if last, err := st.LastMeteringMinute(ctx); err != nil || last != 0 {
		t.Fatalf("before any minute = %d, %v", last, err)
	}
	_, s12 := wideSample(12, 1, 1)
	_, s11 := wideSample(11, 59, 1)
	for _, m := range []MeteringMinute{
		{Writer: "leader", NowMS: meteringHour(12) + minuteMS, MinuteMS: 5000, Sampled: true, Card: s12},
		// A later key on an earlier hour: the leader's clock stepped back.
		{Writer: "leader", NowMS: meteringHour(11) + 59*minuteMS, MinuteMS: 7000, Sampled: true, Card: s11},
	} {
		if _, err := st.CommitMeteringMinute(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if last, err := st.LastMeteringMinute(ctx); err != nil || last != 7000 {
		t.Fatalf("newest key = %d, %v, want 7000", last, err)
	}
}
