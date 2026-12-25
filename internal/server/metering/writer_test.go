package metering

import "testing"

// A writer's stamp increases strictly, the clock's value or one more than
// the previous stamp when the clock stepped back.
func TestNextStampIncreasesStrictly(t *testing.T) {
	for _, c := range []struct{ now, prev, want int64 }{
		{at(2, 0), 0, at(2, 0)},
		{at(2, 1), at(2, 0), at(2, 1)},
		{at(2, 0), at(2, 0), at(2, 0) + 1},
		{at(1, 0), at(2, 0), at(2, 0) + 1},
	} {
		if got := NextStamp(c.now, c.prev); got != c.want {
			t.Fatalf("NextStamp(%d, %d) = %d, want %d", c.now, c.prev, got, c.want)
		}
	}
}

// A write's watermark is the start of the hour a minute before it, and a
// writer's never moves back.
func TestWatermarkKeepsAMinuteAndNeverMovesBack(t *testing.T) {
	for _, c := range []struct{ flush, want int64 }{
		{at(3, 0), at(2, 0)},
		{at(3, 0) + 59_999, at(2, 0)},
		{at(3, 1), at(3, 0)},
		{at(3, 59), at(3, 0)},
	} {
		if got := Watermark(c.flush); got != c.want {
			t.Fatalf("Watermark(%d) = %d, want %d", c.flush, got, c.want)
		}
	}
	if got := Advance(at(5, 0), at(3, 30)); got != at(5, 0) {
		t.Fatalf("a write after the clock stepped back moved the watermark to %d", got)
	}
	if got := Advance(at(2, 0), at(3, 30)); got != at(3, 0) {
		t.Fatalf("Advance = %d, want hour 3", got)
	}
}

// A write of a closed hour, or of one before it, goes to the first open
// hour; any other stays; before any hour closed nothing moves.
func TestLateHourGoesToTheFirstOpenHour(t *testing.T) {
	for _, c := range []struct {
		hour, closed, want int64
		late               bool
	}{
		{at(4, 0), at(3, 0), at(4, 0), false},
		{at(3, 0), at(3, 0), at(4, 0), true},
		{at(1, 0), at(3, 0), at(4, 0), true},
		{at(1, 0), 0, at(1, 0), false},
		// Before the anchor (hour 1 here) no hour is a period.
		{at(0, 0), at(3, 0), at(0, 0), false},
	} {
		if got, late := LateHour(c.hour, at(1, 0), c.closed); got != c.want || late != c.late {
			t.Fatalf("LateHour(%d, %d) = %d %v, want %d %v", c.hour, c.closed, got, late, c.want, c.late)
		}
	}
}

// The closing transaction forgets writers silent for more than a day,
// never the closer itself.
func TestForgottenWritersAreSilentForADay(t *testing.T) {
	now := at(30, 0)
	writers := []Writer{
		{ID: "leader", LastFlushMS: at(1, 0)},
		{ID: "old", LastFlushMS: now - WriterForgotten.Milliseconds() - 1},
		{ID: "day", LastFlushMS: now - WriterForgotten.Milliseconds()},
		{ID: "live", LastFlushMS: now},
	}
	if got := Forgotten(now, "leader", writers); len(got) != 1 || got[0] != "old" {
		t.Fatalf("forgotten = %v, want old only", got)
	}
}

// A pending write could have committed before its row was forgotten only
// once it is nearly as old as the forgetting delay; a newer one could not.
func TestMayBeForgottenOnlyNearTheForgettingDelay(t *testing.T) {
	stamp := at(2, 0)
	for _, c := range []struct {
		after int64
		want  bool
	}{
		{0, false},
		{(WriterForgotten - Hour).Milliseconds(), false},
		{(WriterForgotten - Hour).Milliseconds() + 1, true},
		{(WriterForgotten + Hour).Milliseconds(), true},
	} {
		if got := MayBeForgotten(stamp, stamp+c.after); got != c.want {
			t.Fatalf("MayBeForgotten after %d ms = %v, want %v", c.after, got, c.want)
		}
	}
}

// A write adds to its own hour while it is a period and open; before the
// anchor it adds to the anchor, and to the first open hour once its hour
// has closed.
func TestOpenHourIsTheFirstOpenPeriodAtOrAfterTheWrite(t *testing.T) {
	for _, c := range []struct {
		at, anchor, closed, want int64
	}{
		{at(5, 30), at(2, 0), 0, at(5, 0)},
		{at(5, 30), at(2, 0), at(4, 0), at(5, 0)},
		{at(5, 30), at(2, 0), at(5, 0), at(6, 0)},
		{at(5, 30), at(2, 0), at(7, 0), at(8, 0)},
		{at(1, 30), at(2, 0), 0, at(2, 0)},
	} {
		if got := OpenHour(c.at, c.anchor, c.closed); got != c.want {
			t.Fatalf("OpenHour(%d, %d, %d) = %d, want %d", c.at, c.anchor, c.closed, got, c.want)
		}
	}
}
