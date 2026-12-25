package metering

// Writer is a writer's row as the rule reads it (store.MeteringWriter).
type Writer struct {
	ID               string
	FlushedThroughMS int64
	LastFlushMS      int64
}

// Periods is what the closing transaction knows of the periods.
type Periods struct {
	// ClosedThroughMS is the start of the last closed hour; 0 before any
	// hour has closed.
	ClosedThroughMS int64
	// AnchorMS is the first period, the hour metering began at (the
	// migration's anchor row).
	AnchorMS int64
	// LiveSinceMS is when live token accumulation began: hours before it
	// are only known from the one-off fill out of the request log, which
	// writes them, so they are never periods.
	LiveSinceMS int64
}

// Alive reports whether a writer that last wrote at lastMS still holds
// hours open at nowMS, by the closer's clock. A row stamped a little ahead
// of that clock is alive (the stamp only increases, also when the writer's
// clock stepped back, and members' clocks differ a little); one stamped
// more than WriterAlive ahead is not, so a writer whose stamps ran ahead
// never holds hours open once it stops: its later writes are late, never
// lost (ADR 0103, refinement 8.9).
func Alive(nowMS, lastMS int64) bool {
	d := nowMS - lastMS
	return d <= WriterAlive.Milliseconds() && d >= -WriterAlive.Milliseconds()
}

// Closable returns the starts of the hours to close at nowMS, oldest first,
// as the closer self judges them from every writer's row (ADR 0103
// decision 2 and its refinements):
//
//   - only while self's own row is alive (refinement 8.5): when its writes
//     keep failing, what it has not written would become late rows, so it
//     closes nothing;
//   - an hour closes once every live writer's watermark is at or past its
//     end, and a minute has passed since its end;
//   - closing goes on after the last closed hour, and before any closed
//     from the later of the anchor and the first whole hour of live
//     accumulation, so a closed hour is never reopened or repeated, and
//     neither the hour the migration ran in nor an hour the backfill may
//     write is ever a period (refinement 8.1);
//   - at most MaxClosePerPass hours a pass (refinement 8.6).
func Closable(nowMS int64, self string, writers []Writer, p Periods) []int64 {
	horizon, own := int64(0), false
	first := true
	for _, w := range writers {
		if !Alive(nowMS, w.LastFlushMS) {
			continue
		}
		if w.ID == self {
			own = true
		}
		if first || w.FlushedThroughMS < horizon {
			horizon, first = w.FlushedThroughMS, false
		}
	}
	if !own {
		return nil
	}
	horizon = min(horizon, HourOf(nowMS-flushMargin.Milliseconds()))
	var next int64
	switch {
	case p.ClosedThroughMS > 0:
		next = p.ClosedThroughMS + hourMS
	case p.AnchorMS > 0:
		next = FirstPeriod(p.AnchorMS, p.LiveSinceMS)
	default:
		return nil
	}
	var out []int64
	for h := next; h+hourMS <= horizon && len(out) < MaxClosePerPass; h += hourMS {
		out = append(out, h)
	}
	return out
}

// FirstPeriod is the start of the first metering period: the later of the
// anchor and the first whole hour of live accumulation. An hour before it
// is never a period: it is neither closed nor sampled.
func FirstPeriod(anchorMS, liveSinceMS int64) int64 {
	return max(anchorMS, ceilHour(liveSinceMS))
}

// Forgotten returns the ids of the writers whose rows the closing
// transaction deletes: silent for more than WriterForgotten. The closer's
// own row is never among them.
func Forgotten(nowMS int64, self string, writers []Writer) []string {
	var out []string
	for _, w := range writers {
		if w.ID != self && nowMS-w.LastFlushMS > WriterForgotten.Milliseconds() {
			out = append(out, w.ID)
		}
	}
	return out
}
