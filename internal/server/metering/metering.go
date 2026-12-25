// Package metering holds the rules of the metering periods (ADR 0103
// decision 2) as pure functions of the writers' rows and a clock: when an
// hour may close, where a write of a closed hour goes, and how a writer
// stamps and advances its rows. It imports nothing of the server, so the
// store applies the rules inside its transactions and tests reach them
// without a database.
package metering

import "time"

// Rule constants of ADR 0103 decision 2 and refinements 8.6 and 8.10.
const (
	// Hour is the length of a period.
	Hour = time.Hour
	// WriterAlive is how recently a writer must have written to keep an
	// hour open: five write intervals.
	WriterAlive = 5 * time.Minute
	// WriterForgotten is how long a writer's row stays after it stopped
	// writing; the closing transaction deletes older ones.
	WriterForgotten = 24 * time.Hour
	// MaxClosePerPass bounds the hours one closing transaction closes, so
	// catching up after a long shutdown is spread over the minutes after.
	MaxClosePerPass = 24
	// MinuteKeyLead is how far a new term's first minute key may lie ahead
	// of the leader's clock before the server warns (refinement 8.10): the
	// clock agreement writers are held to. Keys only order minutes, so one
	// further ahead is still used, never clamped.
	MinuteKeyLead = 5 * time.Minute
	// flushMargin covers a request whose end the gateway computed before
	// handing it to the accumulator: a write at T has everything ending
	// before T less this margin.
	flushMargin = time.Minute
)

var hourMS = Hour.Milliseconds()

// HourOf is the start of the hour ms falls in.
func HourOf(ms int64) int64 {
	h := ms / hourMS * hourMS
	if ms < 0 && ms%hourMS != 0 {
		h -= hourMS
	}
	return h
}

// ceilHour is the start of the first hour that begins at or after ms.
func ceilHour(ms int64) int64 {
	h := HourOf(ms)
	if h < ms {
		h += hourMS
	}
	return h
}
