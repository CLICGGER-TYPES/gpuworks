package opsstats

import (
	"context"
	"errors"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/metering"
	"gpuworks.ai/gpuworks/internal/server/rollup"
)

// RunMetering samples and writes a minute of metering every gpuTimeEvery,
// for one leadership term.
func (s *Service) RunMetering(ctx context.Context) {
	s.meteringSamples.Add(1)
	defer s.meteringSamples.Add(-1)
	// A new term reads where the keys stand: another leader may have taken
	// minutes since this process last did.
	s.minuteKeys.forget()
	tick := time.NewTicker(gpuTimeEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if ctx.Err() != nil {
				return
			}
			s.MeteringMinute(ctx)
		}
	}
}

// MeteringMinute is one minute of RunMetering. The sample is taken at the
// read, not at the tick, so a late tick names the hour it observed. Any
// failure of the write drops the minute: what it wrote stays, the rest of
// its card time is not given back, and no part of it is counted twice; a
// minute cut part-way stays counted in its hour's partial_samples, where
// its first transaction put it (ADR 0103 Q4 and the amendment of
// 2026-12-10).
func (s *Service) MeteringMinute(ctx context.Context) {
	at := s.now()
	key, lead, err := s.minuteKeys.next(ctx, s.term, at.UnixMilli())
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("metering minute dropped: the last minute key could not be read", "err", err)
		}
		return
	}
	if lead > metering.MinuteKeyLead.Milliseconds() {
		s.log.Warn("metering minute keys are ahead of this leader's clock: a previous leader's clock ran ahead; minutes are still written once, on this clock's hours",
			"lead_ms", lead, "key_ms", key)
	}
	minute := MeteringMinute{Writer: s.tokens.id, NowMS: at.UnixMilli(), LiveSinceMS: s.liveSinceMS, MinuteMS: key}
	snap, err := s.term.GPUTimeSnapshot(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		s.log.Warn("card time sample failed; the minute is not counted", "err", err)
	} else {
		held := ReadHeldCards(snap)
		s.sampleAnalytics(at, gpuTimeEvery, held, s.Retention())
		minute.Sampled, minute.Card = true, rollup.SampleCardTime(at, gpuTimeEvery, held.Instances)
	}
	out, err := s.term.CommitMeteringMinute(ctx, minute)
	s.mu.Lock()
	s.last.LateRows += int64(out.LateCardRows)
	s.mu.Unlock()
	switch {
	case err == nil:
	case ctx.Err() != nil:
	case errors.Is(err, ErrStaleSchedulingGeneration):
		s.log.Info("metering minute dropped: this member no longer schedules", "err", err)
	default:
		s.log.Warn("metering minute dropped", "err", err)
	}
}

// meteringMinuteKeys hands out the keys of a leader's metering minutes
// (MeteringMinute.MinuteMS): each above the last one taken, by this
// process or, read once a term, by any leader, whatever the clocks do.
type meteringMinuteKeys struct {
	mu    sync.Mutex
	known bool
	last  int64
}

// forget makes the next key read where the keys stand.
func (k *meteringMinuteKeys) forget() {
	k.mu.Lock()
	k.known = false
	k.mu.Unlock()
}

// reset clears both known and last (used in tests simulating a fresh leader).
func (k *meteringMinuteKeys) reset() {
	k.mu.Lock()
	k.known = false
	k.last = 0
	k.mu.Unlock()
}

// next is the key of a minute taken at nowMS. A key is never handed out
// twice, even to a minute whose write then fails. When it read where the
// keys stand, it also returns how far the newest stored key was ahead of
// nowMS (0 otherwise, or when it was not ahead).
func (k *meteringMinuteKeys) next(ctx context.Context, st TermStore, nowMS int64) (key, lead int64, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.known {
		stored, err := st.LastMeteringMinute(ctx)
		if err != nil {
			return 0, 0, err
		}
		k.last, k.known = max(k.last, stored), true
		lead = max(stored-nowMS, 0)
	}
	k.last = metering.NextStamp(nowMS, k.last)
	return k.last, lead, nil
}
