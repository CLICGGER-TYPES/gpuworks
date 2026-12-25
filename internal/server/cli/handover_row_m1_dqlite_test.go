//go:build linux && dqlite && hamatrix

package cli

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// meteringState is the metering part of GET /api/v1/data-retention/status:
// where the metering periods stand (ADR 0103 decision 2).
type meteringState struct {
	FirstPeriodMS   int64 `json:"first_period_ms"`
	ClosedThroughMS int64 `json:"closed_through_ms"`
	HourMS          int64 `json:"hour_ms"`
	CardSamples     int64 `json:"card_samples"`
}

// begun reports whether the hour read is a metering period: an hour before
// the first is never sampled, so its count says nothing.
func (s meteringState) begun() bool { return s.HourMS >= s.FirstPeriodMS }

// meteringRead is a metering state, read between start (the request
// sent) and at (the answer in): the state is of some moment in between.
type meteringRead struct {
	start, at time.Time
	meteringState
}

// meteringNow reads the metering state through any live member.
func (c *handoverCluster) meteringNow() (meteringRead, error) {
	var got struct {
		Metering *meteringState `json:"metering"`
	}
	start := time.Now()
	if err := c.try(http.MethodGet, "/api/v1/data-retention/status", nil, http.StatusOK, &got); err != nil {
		return meteringRead{}, err
	}
	if got.Metering == nil {
		return meteringRead{}, errors.New("the data retention status has no metering block")
	}
	return meteringRead{start: start, at: time.Now(), meteringState: *got.Metering}, nil
}

// meteringResumeBound is how long after the check begins the new leader
// has to show a sample of its own: its first comes a minute into its term.
const meteringResumeBound = 3 * time.Minute

// meteringAcrossTheEvent is M1: the scheduling leader's metering worker
// samples card time once a minute and closes the hours every writer has
// written (ADR 0109, the handover table: Resumes). Just before the event the
// row reads where the periods stand. After it, read through any live
// member:
//   - the hour's sampled minutes grow again within meteringResumeBound, so
//     a leader samples after the event;
//   - the last closed hour never moves back;
//   - when the hour did not turn between the two reads, the minutes missing
//     from the hour's count, against the whole minutes surely between the
//     two states (from the first read's answer to the second's request),
//     are at most the minute the term end cut, the minutes from that answer
//     to when the test saw a leader after the event (ledAt), the new term's
//     first minute, one minute a busy database may drop (ADR 0103 Q4), and
//     one for counting whole minutes; and the count grew by at most one
//     more than the whole minutes that may lie between them (from the
//     first read's request to the second's answer), which a sample per
//     minute can reach without any minute counted twice (a single doubled
//     minute is within that bound; two are not).
//
// The cell is NO-DATA when the hour before the event was no metering period
// yet (a new cluster's first hour), or when the hour turned between the
// reads, since the count then belongs to another hour. Closing an hour
// across the event would need the event to straddle an hour boundary; the
// close rule's unit tests cover closing.
func (c *handoverCluster) meteringAcrossTheEvent(t *testing.T) func(t *testing.T) error {
	t.Helper()
	first, err := c.meteringNow()
	if err != nil {
		t.Fatalf("M1: read the metering state: %v", err)
	}
	var before meteringRead
	c.arm("M1", func() (string, error) {
		got, err := c.meteringNow()
		switch {
		case err != nil:
			return "", fmt.Errorf("read the metering state: %w", err)
		case got.ClosedThroughMS < first.ClosedThroughMS:
			return "", fmt.Errorf("the last closed hour moved back from %d to %d before the event", first.ClosedThroughMS, got.ClosedThroughMS)
		case got.begun() && got.HourMS == first.HourMS && got.at.Sub(first.at) > 2*time.Minute && got.CardSamples <= first.CardSamples:
			return "", fmt.Errorf("the hour's sampled minutes stayed at %d for %s before the event", got.CardSamples, got.at.Sub(first.at).Round(time.Second))
		}
		before = got
		if !got.begun() {
			return fmt.Sprintf("hour %d is before the first metering period %d", got.HourMS, got.FirstPeriodMS), nil
		}
		return fmt.Sprintf("hour %d has %d sampled minutes; closed through %d", got.HourMS, got.CardSamples, got.ClosedThroughMS), nil
	})
	return func(t *testing.T) error {
		if before.at.IsZero() {
			// The armed check failed, and the event reports that.
			return noData{errors.New("the metering state was not read just before the event")}
		}
		var prev *meteringRead
		var last meteringRead
		var lastErr error
		for deadline := time.Now().Add(meteringResumeBound); ; time.Sleep(5 * time.Second) {
			got, err := c.meteringNow()
			if err == nil {
				if got.ClosedThroughMS < before.ClosedThroughMS {
					return fmt.Errorf("the last closed hour moved back across the event, from %d to %d", before.ClosedThroughMS, got.ClosedThroughMS)
				}
				last = got
				switch {
				case !before.begun():
					return noData{fmt.Errorf("hour %d before the event was no metering period yet (the first is %d)", before.HourMS, before.FirstPeriodMS)}
				case prev == nil || prev.HourMS != got.HourMS:
					prev = &got
				case got.CardSamples > prev.CardSamples:
					return c.meteringGap(t, before, got)
				}
			}
			lastErr = err
			if time.Now().After(deadline) {
				return fmt.Errorf("no sample was counted within %s of the check after the event: last read %+v (%v)", meteringResumeBound, last, lastErr)
			}
		}
	}
}

// meteringGap checks the minutes missing from the hour's count between the
// read before the event and after, a read after the new leader sampled.
func (c *handoverCluster) meteringGap(t *testing.T, before, after meteringRead) error {
	if after.HourMS != before.HourMS {
		return noData{fmt.Errorf("the hour turned between the reads (%d to %d); a leader samples again, %d minutes in the new hour, closed through %d", before.HourMS, after.HourMS, after.CardSamples, after.ClosedThroughMS)}
	}
	// The states are of moments within each read: at most this many whole
	// minutes lie between them, and at least that many.
	most := int64(after.at.Sub(before.start) / time.Minute)
	least := int64(max(after.start.Sub(before.at), 0) / time.Minute)
	got := after.CardSamples - before.CardSamples
	leaderless := int64(max(c.ledAt.Sub(before.at), 0) / time.Minute)
	allowed := leaderless + 4
	switch {
	case got > most+1:
		return fmt.Errorf("the hour counted %d sampled minutes in at most %d whole minutes: a minute was counted twice", got, most)
	case least-got > allowed:
		return fmt.Errorf("the hour is missing %d of %d minutes across the event (at most %d: the cut minute, %d until a leader was seen, the new term's first, one dropped and one for counting)", least-got, least, allowed, leaderless)
	}
	t.Logf("M1: %d sampled minutes in %d to %d minutes across the event (%d until a leader was seen); closed through %d", got, least, most, leaderless, after.ClosedThroughMS)
	return nil
}
