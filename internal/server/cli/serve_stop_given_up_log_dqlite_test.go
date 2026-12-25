//go:build linux && dqlite

package cli

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// What the member stopped without a majority logged about the calls its stop
// gave up, read by TestServeStopWithoutAMajorityExitsCleanly and its
// slow-storage variant.

// givenUpCalls is the stop's summary of the calls it gave up: the totals
// over every class, and the metering writer's final token writes among them.
type givenUpCalls struct {
	writesNotSent, writesOutcomeUnknown, readsNotSent       int
	finalUsageWritesNotSent, finalUsageWritesOutcomeUnknown int
}

// otherWrites are the writes the stop gave up, not sent or of unknown
// outcome, that are not the final token write.
func (c givenUpCalls) otherWrites() int {
	return c.writesNotSent - c.finalUsageWritesNotSent + c.writesOutcomeUnknown - c.finalUsageWritesOutcomeUnknown
}

// finalUsageWrites are the final token writes the stop gave up, not sent or
// of unknown outcome.
func (c givenUpCalls) finalUsageWrites() int {
	return c.finalUsageWritesNotSent + c.finalUsageWritesOutcomeUnknown
}

// stopSummary reads the stop's summary line from logged, and whether there
// is one.
func stopSummary(logged string) (givenUpCalls, bool) {
	for _, line := range strings.Split(logged, "\n") {
		if !strings.Contains(line, `msg="the stopping member gave up database calls`) {
			continue
		}
		var calls givenUpCalls
		for _, field := range strings.Fields(line) {
			for prefix, count := range map[string]*int{"writes_not_sent=": &calls.writesNotSent,
				"writes_outcome_unknown=": &calls.writesOutcomeUnknown, "reads_not_sent=": &calls.readsNotSent,
				"final_usage_writes_not_sent=":        &calls.finalUsageWritesNotSent,
				"final_usage_writes_outcome_unknown=": &calls.finalUsageWritesOutcomeUnknown} {
				if v, ok := strings.CutPrefix(field, prefix); ok {
					*count, _ = strconv.Atoi(v)
				}
			}
		}
		return calls, true
	}
	return givenUpCalls{}, false
}

// firstGivenUp is the earliest time of the lines of logged that carry the
// error of a call the stop gave up waiting for a leader
// (cluster.ErrStopNotSent), and whether there is one. Loggers on several
// goroutines can write their lines a few milliseconds out of order, so the
// earliest is taken over all of them, not the first in the file.
func firstGivenUp(logged string) (time.Time, bool) {
	var first time.Time
	found := false
	for _, line := range strings.Split(logged, "\n") {
		if !strings.Contains(line, cluster.ErrStopNotSent.Error()) {
			continue
		}
		field, ok := strings.CutPrefix(strings.Fields(line)[0], "time=")
		if !ok {
			continue
		}
		if at, err := time.Parse(time.RFC3339Nano, field); err == nil && (!found || at.Before(first)) {
			first, found = at, true
		}
	}
	return first, found
}

// The summary's final token writes are read apart from its totals, and a
// summary without them counts every write given up as another write, so a
// binary that does not class its calls cannot pass for one that gives up no
// term write.
//
//	go test -tags dqlite,nosqlite3 ./internal/server/cli -count=1 -run '^TestStopSummaryReadsTheFinalUsageWritesApart$'
func TestStopSummaryReadsTheFinalUsageWritesApart(t *testing.T) {
	const msg = `time=2026-12-10T14:00:08.001+08:00 level=WARN msg="the stopping member gave up database calls it could not complete without a database leader" `
	for line, want := range map[string]givenUpCalls{
		msg + "writes_not_sent=3 writes_outcome_unknown=1 reads_not_sent=5 final_usage_writes_not_sent=1 final_usage_writes_outcome_unknown=1": {3, 1, 5, 1, 1},
		msg + "writes_not_sent=3 writes_outcome_unknown=0 reads_not_sent=5":                                                                    {3, 0, 5, 0, 0},
	} {
		got, ok := stopSummary("unrelated\n" + line + "\n")
		if !ok || got != want {
			t.Fatalf("stopSummary(%q) = %+v, %v; want %+v", line, got, ok, want)
		}
	}
	if got := (givenUpCalls{3, 1, 5, 1, 1}).otherWrites(); got != 2 {
		t.Fatalf("other writes %d, want 2", got)
	}
	if got := (givenUpCalls{3, 0, 5, 0, 0}).otherWrites(); got != 3 {
		t.Fatalf("other writes of a summary without classes %d, want every write (3)", got)
	}
}

// The first call given up is the earliest line that carries the stop's
// error, even where a logger wrote it after a later one.
//
//	go test -tags dqlite,nosqlite3 ./internal/server/cli -count=1 -run '^TestFirstGivenUpIsTheEarliestLine$'
func TestFirstGivenUpIsTheEarliestLine(t *testing.T) {
	cut := cluster.ErrStopNotSent.Error()
	logged := strings.Join([]string{
		`time=2026-12-10T14:00:05.020+08:00 level=WARN msg="read failed" err="` + cut + `"`,
		`time=2026-12-10T14:00:05.001+08:00 level=INFO msg="unrelated"`,
		`time=2026-12-10T14:00:05.004+08:00 level=WARN msg="flush failed" err="` + cut + `"`,
		`time=2026-12-10T14:00:05.011+08:00 level=WARN msg="route read failed" err="` + cut + `"`,
	}, "\n")
	got, ok := firstGivenUp(logged)
	want := time.Date(2026, 12, 10, 14, 0, 5, 4_000_000, time.FixedZone("", 8*3600))
	if !ok || !got.Equal(want) {
		t.Fatalf("firstGivenUp = %s, %v; want %s", got, ok, want)
	}
	if _, ok := firstGivenUp(`time=2026-12-10T14:00:05.001+08:00 level=INFO msg="unrelated"`); ok {
		t.Fatal("firstGivenUp found a call given up in a log without one")
	}
}
