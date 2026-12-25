//go:build linux && dqlite

package materials

import (
	"context"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// A row committed since this member's last derivation names a file the
// wanted set in memory does not. While the member that wrote the file is up
// it serves its own copy (materialHold.own); once it is gone, the members it
// pushed the file to are the only holders, and they would refuse a joining
// member until their next periodic derivation. So before a read is refused
// for a digest no servable class covers, the wanted set is derived again
// from the rows and the read is decided on that: it is served what the next
// periodic derivation would have let it have, and nothing else (ADR 0148
// decision 1).
//
// The derivations are bounded per member, whatever the callers ask: one at a
// time, shared by every read that waits, with a pause after each. The pause
// never turns into a 403: a read is refused only on a set whose derivation
// began after the read was asked, and one that cannot wait that long is
// answered without a verdict.

const (
	// missedWantedPause is the shortest pause after a derivation a read
	// asked for. A slow one is followed by missedWantedRest times what it
	// took, at most missedWantedLongestPause.
	missedWantedPause        = 250 * time.Millisecond
	missedWantedRest         = 4
	missedWantedLongestPause = 4 * time.Second
	// missedWantedWait bounds a read's wait for the pause and for another
	// read's derivation, missedWantedDerivation its own derivation after
	// that. Together they stay under the 15 s in which the listener has to
	// write its answer and a caller waits for the headers.
	missedWantedWait       = 5 * time.Second
	missedWantedDerivation = 5 * time.Second
)

// materialSnapshot runs its function in one read-only snapshot of the
// replicated rows: materialmodel.Repo.WithMaterialReadTx.
type materialSnapshot func(context.Context, func(materialmodel.ReadTx) error) error

// missedWanted is the derivation reads of unwanted digests share.
type missedWanted struct {
	// running is the one under way, nil for none.
	running *missedDerivation
	// next is the earliest the next one may begin.
	next time.Time
}

// missedDerivation is one derivation: err is its outcome once done is closed.
type missedDerivation struct {
	done chan struct{}
	err  error
}

// servableDeriving is servable for a request: a digest it would refuse only
// because no servable class covers it is decided on a wanted set whose
// derivation began after the request asked. A secret or a malformed digest
// is refused first and derives nothing. A derivation that failed, or did not
// come within the bounds above, is no verdict.
func (h *Holders) servableDeriving(ctx context.Context, read materialSnapshot, caller string, published materialPublished, digests []string) *ReadRefusal {
	asked := time.Now()
	waiting, cancel := context.WithTimeout(ctx, missedWantedWait)
	defer cancel()
	for {
		now := time.Now()
		h.mu.Lock()
		refusal, unwanted := h.servableLocked(caller, published, digests, now)
		if !unwanted || !h.wantedReadAt.Before(asked) {
			h.mu.Unlock()
			return refusal
		}
		derivation, pause := h.missed.running, h.missed.next.Sub(now)
		mine := derivation == nil && pause <= 0
		if mine {
			derivation = &missedDerivation{done: make(chan struct{})}
			h.missed.running = derivation
		}
		h.mu.Unlock()

		if mine {
			if h.deriveMissed(ctx, read, derivation); derivation.err != nil {
				return ErrMaterialReadNoAnswer
			}
			continue
		}
		if derivation == nil {
			timer := time.NewTimer(pause)
			select {
			case <-timer.C:
				continue
			case <-waiting.Done():
				timer.Stop()
				return ErrMaterialReadNoAnswer
			}
		}
		select {
		case <-derivation.done:
			if derivation.err != nil {
				return ErrMaterialReadNoAnswer
			}
		case <-waiting.Done():
			return ErrMaterialReadNoAnswer
		}
	}
}

// deriveMissed runs derivation, takes its set, and lets the next one begin
// after the pause.
func (h *Holders) deriveMissed(ctx context.Context, read materialSnapshot, derivation *missedDerivation) {
	readAt := time.Now()
	// What the readers waiting for it see if the derivation panics.
	derivation.err = ErrMaterialReadNoAnswer
	defer func() {
		ended := time.Now()
		pause := min(max(missedWantedPause, missedWantedRest*ended.Sub(readAt)), missedWantedLongestPause)
		h.mu.Lock()
		h.missed = missedWanted{next: ended.Add(pause)}
		h.mu.Unlock()
		close(derivation.done)
	}()
	ctx, cancel := context.WithTimeout(ctx, missedWantedDerivation)
	defer cancel()
	var wanted Wanted
	err := read(ctx, func(tx materialmodel.ReadTx) error {
		var err error
		wanted, err = WantedAt(ctx, tx)
		return err
	})
	if err == nil {
		wanted.readAt = readAt
		h.rememberWanted(wanted)
	}
	derivation.err = err
}
