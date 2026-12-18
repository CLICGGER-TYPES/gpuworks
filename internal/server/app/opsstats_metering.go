package app

import (
	"context"
	"errors"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/metering"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The scheduling leader's minute of metering (ADR 0103 decision 2 and the
// owner's Q5): the metering worker reads the held cards once a minute, hands
// the same reading to the metered card time and to the analytics of
// stats.db, and writes the minute in fenced transactions of at most a
// chunk of card time rows each, the last of which closes the hours every
// writer has written (ADR 0103 decision 2, amendment of 2026-12-10). While
// it runs, this member's
// ops_statistics loop does not sample on its own; the other members do, for
// their stats.db.

// runMetering samples and writes a minute of metering every gpuTimeEvery,
// for one leadership term.
func (o *opsStats) runMetering(ctx context.Context) {
	o.meteringSamples.Add(1)
	defer o.meteringSamples.Add(-1)
	// A new term reads where the keys stand: another leader may have taken
	// minutes since this process last did.
	o.minuteKeys.forget()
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
			o.meteringMinute(ctx)
		}
	}
}

// meteringMinute is one minute of runMetering. The sample is taken at the
// read, not at the tick, so a late tick names the hour it observed. Any
// failure of the write drops the minute: what it wrote stays, the rest of
// its card time is not given back, and no part of it is counted twice; a
// minute cut part-way stays counted in its hour's partial_samples, where
// its first transaction put it (ADR 0103 Q4 and the amendment of
// 2026-12-10).
func (o *opsStats) meteringMinute(ctx context.Context) {
	at := o.now()
	key, lead, err := o.minuteKeys.next(ctx, o.term, at.UnixMilli())
	if err != nil {
		if ctx.Err() == nil {
			o.log.Warn("metering minute dropped: the last minute key could not be read", "err", err)
		}
		return
	}
	if lead > metering.MinuteKeyLead.Milliseconds() {
		o.log.Warn("metering minute keys are ahead of this leader's clock: a previous leader's clock ran ahead; minutes are still written once, on this clock's hours",
			"lead_ms", lead, "key_ms", key)
	}
	minute := store.MeteringMinute{Writer: o.tokens.id, NowMS: at.UnixMilli(), LiveSinceMS: o.liveSinceMS, MinuteMS: key}
	snap, err := o.term.GPUTimeSnapshot(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		o.log.Warn("card time sample failed; the minute is not counted", "err", err)
	} else {
		held := readHeldCards(snap)
		o.sampleAnalytics(at, gpuTimeEvery, held, o.Retention())
		minute.Sampled, minute.Card = true, rollup.SampleCardTime(at, gpuTimeEvery, held.instances)
	}
	out, err := o.term.CommitMeteringMinute(ctx, minute)
	o.mu.Lock()
	o.last.lateRows += int64(out.LateCardRows)
	o.mu.Unlock()
	switch {
	case err == nil:
	case ctx.Err() != nil:
	case errors.Is(err, store.ErrStaleSchedulingGeneration):
		o.log.Info("metering minute dropped: this member no longer schedules", "err", err)
	default:
		o.log.Warn("metering minute dropped", "err", err)
	}
}

// meteringMinuteKeys hands out the keys of a leader's metering minutes
// (store.MeteringMinute.MinuteMS): each above the last one taken, by this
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

// next is the key of a minute taken at nowMS. A key is never handed out
// twice, even to a minute whose write then fails. When it read where the
// keys stand, it also returns how far the newest stored key was ahead of
// nowMS (0 otherwise, or when it was not ahead).
func (k *meteringMinuteKeys) next(ctx context.Context, st *store.Store, nowMS int64) (key, lead int64, err error) {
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
