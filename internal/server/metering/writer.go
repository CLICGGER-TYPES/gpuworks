package metering

// NextStamp is the last_flush_ms a writer's next write records at nowMS
// after its previous committed one prevMS: the clock, or one more than the
// previous stamp when the clock stepped back. Stamps increase strictly, so
// a write whose outcome was unknown committed exactly when the row holds
// its stamp (the ADR 0120 addendum to ADR 0103).
func NextStamp(nowMS, prevMS int64) int64 {
	return max(nowMS, prevMS+1)
}

// Watermark is what a write that took its delta at flushMS promises: every
// hour that ends no later than the returned start has everything this
// process will ever add to it. The minute of margin covers a request whose
// end was computed before it reached the accumulator.
func Watermark(flushMS int64) int64 {
	return HourOf(flushMS - flushMargin.Milliseconds())
}

// Advance is a writer's watermark after a write at flushMS: it never moves
// back, also when the clock did.
func Advance(oldMS, flushMS int64) int64 {
	return max(oldMS, Watermark(flushMS))
}

// LateHour is where a write of the hour starting at hour goes when
// metering began at anchorMS and the last closed hour starts at
// closedThroughMS (0 before any closed): a closed hour never changes, so a
// write of it or of an earlier period goes to the first open hour after the
// closed ones, and late reports so. Nothing moves before any hour closed,
// and an hour before the anchor is no period and stays where it is (the
// history an experience environment seeds, ADR 0103 refinement 8.1).
func LateHour(hour, anchorMS, closedThroughMS int64) (to int64, late bool) {
	if closedThroughMS > 0 && hour >= anchorMS && hour <= closedThroughMS {
		return closedThroughMS + hourMS, true
	}
	return hour, false
}

// OpenHour is the hour a write made at atMS adds to when metering began at
// anchorMS and the last closed hour starts at closedThroughMS (0 before any
// closed): its own hour, unless that is before the anchor or closed, when
// it is the first open period.
func OpenHour(atMS, anchorMS, closedThroughMS int64) int64 {
	h := max(HourOf(atMS), anchorMS)
	if closedThroughMS > 0 && h <= closedThroughMS {
		return closedThroughMS + hourMS
	}
	return h
}

// MayBeForgotten reports whether a pending write stamped stampMS, retried
// at atMS by a writer whose row is gone, could have committed before the
// row was forgotten (WriterForgotten after its last stamp, judged by the
// closer's clock; an hour of margin covers the two clocks disagreeing).
// Such a write cannot be told committed or not: the writer drops it rather
// than risk counting it twice (ADR 0103 refinement 8.8). A newer one did not
// commit, since its row would still be there.
func MayBeForgotten(stampMS, atMS int64) bool {
	return atMS-stampMS > (WriterForgotten - Hour).Milliseconds()
}
