package metering

import (
	"slices"
	"testing"
	"time"
)

// Run as make test does:
//
//	CGO_ENABLED=0 go test ./internal/server/metering/

var t0 = time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC).UnixMilli()

func at(h, m int) int64 { return t0 + int64(h)*hourMS + int64(m)*time.Minute.Milliseconds() }

func hours(hs ...int) []int64 {
	out := make([]int64, len(hs))
	for i, h := range hs {
		out[i] = at(h, 0)
	}
	return out
}

// started is a periods value of an installation whose metering began at
// hour 1 and whose live accumulation began before it.
var started = Periods{AnchorMS: at(1, 0), LiveSinceMS: at(0, 30)}

// An hour closes once every writer alive has written past its end, and at
// least a minute has passed since: the slower watermark decides.
func TestClosableWaitsForTheSlowestLiveWriter(t *testing.T) {
	now := at(4, 2)
	writers := []Writer{
		{ID: "leader", FlushedThroughMS: at(4, 0), LastFlushMS: at(4, 1)},
		{ID: "member-2", FlushedThroughMS: at(3, 0), LastFlushMS: at(4, 0)},
	}
	if got := Closable(now, "leader", writers, started); !slices.Equal(got, hours(1, 2)) {
		t.Fatalf("closable = %v, want hours 1 and 2 (member-2 has written up to 3)", got)
	}
	writers[1].FlushedThroughMS = at(4, 0)
	if got := Closable(now, "leader", writers, started); !slices.Equal(got, hours(1, 2, 3)) {
		t.Fatalf("closable = %v, want hours 1 to 3", got)
	}
}

// A writer that has not written for more than five minutes no longer holds
// an hour open: it crashed, was stopped or lost the database, and what it
// did not write is known lost.
func TestClosableIgnoresAWriterSilentForMoreThanFiveMinutes(t *testing.T) {
	now := at(4, 2)
	writers := []Writer{
		{ID: "leader", FlushedThroughMS: at(4, 0), LastFlushMS: at(4, 1)},
		{ID: "crashed", FlushedThroughMS: at(2, 0), LastFlushMS: now - WriterAlive.Milliseconds() - 1},
	}
	if got := Closable(now, "leader", writers, started); !slices.Equal(got, hours(1, 2, 3)) {
		t.Fatalf("closable = %v, want hours 1 to 3 without the silent writer", got)
	}
	writers[1].LastFlushMS = now - WriterAlive.Milliseconds()
	if got := Closable(now, "leader", writers, started); !slices.Equal(got, hours(1)) {
		t.Fatalf("closable = %v, want hour 1 only while the writer wrote five minutes ago", got)
	}
}

// A process that has just started registers its row with the watermark it
// can promise, the hour before its start, and holds that hour open until
// its first write.
func TestClosableWaitsForAWriterThatHasJustStarted(t *testing.T) {
	now := at(4, 2)
	writers := []Writer{
		{ID: "leader", FlushedThroughMS: at(4, 0), LastFlushMS: at(4, 1)},
		{ID: "new", FlushedThroughMS: at(3, 0), LastFlushMS: at(4, 1)},
	}
	if got := Closable(now, "leader", writers, started); !slices.Equal(got, hours(1, 2)) {
		t.Fatalf("closable = %v, want hours 1 and 2 while the new process has written nothing", got)
	}
}

// An idle hour closes: every process writes each minute, empty or not.
func TestClosableClosesAnIdleHour(t *testing.T) {
	writers := []Writer{{ID: "leader", FlushedThroughMS: at(2, 0), LastFlushMS: at(2, 1)}}
	if got := Closable(at(2, 1), "leader", writers, started); !slices.Equal(got, hours(1)) {
		t.Fatalf("closable = %v, want hour 1", got)
	}
}

// An hour never closes within the minute after its end, whatever the
// watermarks say: a card sample of the hour may still be on its way.
func TestClosableWaitsAMinutePastTheHour(t *testing.T) {
	writers := []Writer{{ID: "leader", FlushedThroughMS: at(2, 0), LastFlushMS: at(2, 0)}}
	if got := Closable(at(2, 0)+59_999, "leader", writers, started); len(got) != 0 {
		t.Fatalf("closable = %v within the minute after hour 1", got)
	}
}

// Closing continues after the last closed hour and never reopens or
// repeats one, even when the clock stepped back or a watermark is behind.
func TestClosableNeverReopensAClosedHour(t *testing.T) {
	writers := []Writer{{ID: "leader", FlushedThroughMS: at(6, 0), LastFlushMS: at(6, 1)}}
	p := started
	p.ClosedThroughMS = at(3, 0)
	if got := Closable(at(6, 2), "leader", writers, p); !slices.Equal(got, hours(4, 5)) {
		t.Fatalf("closable = %v, want hours 4 and 5", got)
	}
	// The clock stepped back to hour 2: nothing to close, nothing reopened.
	writers[0].LastFlushMS = at(2, 30)
	if got := Closable(at(2, 30), "leader", writers, p); len(got) != 0 {
		t.Fatalf("closable after the clock stepped back = %v", got)
	}
	// A watermark behind the closed hours closes nothing either.
	writers[0] = Writer{ID: "leader", FlushedThroughMS: at(2, 0), LastFlushMS: at(6, 1)}
	if got := Closable(at(6, 2), "leader", writers, p); len(got) != 0 {
		t.Fatalf("closable with a watermark behind = %v", got)
	}
}

// After a long shutdown one pass closes at most 24 hours; the next passes
// close the rest.
func TestClosableClosesAtMost24HoursAPass(t *testing.T) {
	writers := []Writer{{ID: "leader", FlushedThroughMS: at(100, 0), LastFlushMS: at(100, 1)}}
	got := Closable(at(100, 2), "leader", writers, started)
	if len(got) != MaxClosePerPass || got[0] != at(1, 0) || got[len(got)-1] != at(24, 0) {
		t.Fatalf("closable = %d hours from %d, want 24 from hour 1", len(got), got[0])
	}
	p := started
	p.ClosedThroughMS = got[len(got)-1]
	if next := Closable(at(100, 3), "leader", writers, p); len(next) != MaxClosePerPass || next[0] != at(25, 0) {
		t.Fatalf("next pass = %v, want 24 from hour 25", next)
	}
}

// Nothing closes before metering began: not before the anchor, and not
// before the hour after live accumulation began, which the backfill may
// still write.
func TestClosableStartsAtTheAnchorAndAfterLiveAccumulation(t *testing.T) {
	writers := []Writer{{ID: "leader", FlushedThroughMS: at(6, 0), LastFlushMS: at(6, 1)}}
	if got := Closable(at(6, 2), "leader", writers, Periods{AnchorMS: at(3, 0), LiveSinceMS: at(0, 10)}); !slices.Equal(got, hours(3, 4, 5)) {
		t.Fatalf("closable = %v, want hours 3 to 5 from the anchor", got)
	}
	if got := Closable(at(6, 2), "leader", writers, Periods{AnchorMS: at(1, 0), LiveSinceMS: at(3, 10)}); !slices.Equal(got, hours(4, 5)) {
		t.Fatalf("closable = %v, want hours 4 and 5 after live accumulation began within hour 3", got)
	}
	if got := Closable(at(6, 2), "leader", writers, Periods{AnchorMS: at(1, 0), LiveSinceMS: at(3, 0)}); !slices.Equal(got, hours(3, 4, 5)) {
		t.Fatalf("closable = %v, want hours 3 to 5 when live accumulation began on the hour", got)
	}
	if got := Closable(at(6, 2), "leader", writers, Periods{}); len(got) != 0 {
		t.Fatalf("closable without an anchor = %v", got)
	}
}

// The closer closes nothing while its own row is missing or silent: its
// writes are failing, so what it has not written would become late rows.
// Without any live writer nothing closes either.
func TestClosableNeedsTheClosersOwnLiveRow(t *testing.T) {
	now := at(4, 2)
	other := Writer{ID: "member-2", FlushedThroughMS: at(4, 0), LastFlushMS: at(4, 1)}
	if got := Closable(now, "leader", []Writer{other}, started); len(got) != 0 {
		t.Fatalf("closable without the closer's row = %v", got)
	}
	stale := Writer{ID: "leader", FlushedThroughMS: at(4, 0), LastFlushMS: now - WriterAlive.Milliseconds() - 1}
	if got := Closable(now, "leader", []Writer{other, stale}, started); len(got) != 0 {
		t.Fatalf("closable with the closer's row silent = %v", got)
	}
	if got := Closable(now, "leader", nil, started); len(got) != 0 {
		t.Fatalf("closable without writers = %v", got)
	}
}

// A row stamped a little ahead of the closer's clock (the stamp only
// increases, and clocks differ a little) is alive and holds its hours; one
// stamped more than five minutes ahead is not, so it never keeps hours open.
func TestClosableTakesARowStampedALittleAheadAsAlive(t *testing.T) {
	leader := Writer{ID: "leader", FlushedThroughMS: at(4, 0), LastFlushMS: at(4, 1)}
	near := Writer{ID: "ahead", FlushedThroughMS: at(2, 0), LastFlushMS: at(4, 7)}
	if got := Closable(at(4, 2), "leader", []Writer{leader, near}, started); !slices.Equal(got, hours(1)) {
		t.Fatalf("closable = %v, want hour 1 only: the row 5 minutes ahead still holds hour 2", got)
	}
	far := Writer{ID: "ahead", FlushedThroughMS: at(2, 0), LastFlushMS: at(4, 8)}
	if got := Closable(at(4, 2), "leader", []Writer{leader, far}, started); !slices.Equal(got, hours(1, 2, 3)) {
		t.Fatalf("closable = %v, want hours 1 to 3: a row more than 5 minutes ahead holds none", got)
	}
}

// The first period is the later of the anchor and the first whole hour of
// live accumulation: an hour the one-off fill may still write is never a
// period.
func TestFirstPeriodIsTheLaterOfTheAnchorAndLiveAccumulation(t *testing.T) {
	for _, tc := range []struct{ anchor, live, want int64 }{
		{at(1, 0), at(0, 30), at(1, 0)},
		{at(1, 0), at(2, 0), at(2, 0)},
		{at(1, 0), at(2, 1), at(3, 0)},
	} {
		if got := FirstPeriod(tc.anchor, tc.live); got != tc.want {
			t.Errorf("FirstPeriod(%d, %d) = %d, want %d", tc.anchor, tc.live, got, tc.want)
		}
	}
}
