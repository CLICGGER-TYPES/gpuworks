package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

const (
	// refusalFlushEvery is how long a refusal waits for others, so that a
	// looping script costs one transaction a second and not one a request.
	refusalFlushEvery = time.Second
	// maxWaitingRefusals bounds the memory a storage that does not answer
	// can cost.
	maxWaitingRefusals = 1000
)

// auditRefusals holds the refused and failed events of the last second (ADR
// 0104 decision 3). They changed nothing, so they are evidence of best effort:
// each batch is appended once, and what is not stored is counted and gone.
// Nothing is kept on disk and nothing is tried again. The event of a change
// never comes here.
type auditRefusals struct {
	counters *auditCounters

	mu      sync.Mutex
	limits  refusalLimits
	waiting []auditlog.Event
	storage auditlog.Storage // of the newest event
	wake    chan struct{}
	stop    chan struct{}
	done    chan struct{} // nil until the first event starts the flusher
	closed  bool
	closeBy time.Time // set with closed: when the last batch must be done
}

func newAuditRefusals(counters *auditCounters) *auditRefusals {
	return &auditRefusals{counters: counters, wake: make(chan struct{}, 1), stop: make(chan struct{})}
}

// RecordRefusal keeps one refused or failed event for the next batch. It never
// waits for the storage and reports nothing: an event that is not kept is
// counted (AuditCounters). Nothing else in the store records the request's
// refusal again: a.Mark says so even when the event was dropped.
func (s *Store) RecordRefusal(a Audit, obj AuditObject, result, code string, key RefusalKey) {
	if !s.KeepsAudit() {
		return
	}
	a.Mark.NoteNotOK()
	storage, err := s.auditStorage()
	if err == nil && result != AuditResultRefused && result != AuditResultFailed {
		err = fmt.Errorf("%w: a refusal with the result %q", auditlog.ErrInvalidEvent, result)
	}
	if _, known := key.budget(); err == nil && !known {
		err = fmt.Errorf("%w: a refusal that counts against nobody", auditlog.ErrInvalidEvent)
	}
	var e auditlog.Event
	if err == nil {
		e, err = a.event(time.Now().UTC(), obj, result, code)
	}
	if err != nil {
		_ = s.audit.counters.drop(context.Background(), a, AuditDropInvalid, 1, err)
		return
	}
	s.audit.refusals.add(storage, e, key, elapsedClock())
}

// add keeps e, or counts why not. An event that is dropped uses up no budget.
func (r *auditRefusals) add(storage auditlog.Storage, e auditlog.Event, key RefusalKey, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		r.counters.count(AuditDropShutdown, 1)
		return
	}
	need, ok := r.limits.draw(key, now)
	switch {
	case !ok:
		r.counters.count(AuditDropRateLimited, 1)
		return
	case len(r.waiting) >= maxWaitingRefusals:
		r.counters.count(AuditDropBufferFull, 1)
		return
	}
	for _, b := range need {
		b.tokens--
	}
	r.waiting, r.storage = append(r.waiting, e), storage
	if r.done == nil {
		r.done = make(chan struct{})
		go r.run()
	}
	r.signal()
}

func (r *auditRefusals) signal() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// run appends a batch one second after the first waiting event, until close.
func (r *auditRefusals) run() {
	defer close(r.done)
	for {
		select {
		case <-r.stop:
			r.last()
			return
		case <-r.wake:
		}
		select {
		case <-r.stop:
			r.last()
			return
		case <-time.After(refusalFlushEvery):
		}
		if batch, storage := r.take(); len(batch) > 0 {
			r.flush(storage, batch, auditAppendLimit)
		}
	}
}

// take removes the next batch from the waiting events. What it leaves is taken
// a second later.
func (r *auditRefusals) take() ([]auditlog.Event, auditlog.Storage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.limits.forgetFull(elapsedClock())
	n := min(len(r.waiting), auditlog.MaxBatch)
	batch := r.waiting[:n:n]
	r.waiting = append([]auditlog.Event(nil), r.waiting[n:]...)
	if len(r.waiting) > 0 {
		r.signal()
	}
	return batch, r.storage
}

// flush appends batch once. After any error it is dropped, also when its
// commit may have happened: a second attempt could store it twice.
func (r *auditRefusals) flush(storage auditlog.Storage, batch []auditlog.Event, limit time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	if reason, err := appendRecovered(ctx, storage, batch); err != nil {
		r.counters.count(reason, len(batch))
		slog.Error("refused and failed requests were not recorded", "reason", reason, "events", len(batch), "err", err)
	}
}

// appendRecovered is appendOnce for the flusher, which no request's recovery
// stands around: a storage that panics loses the batch, not the server.
func appendRecovered(ctx context.Context, storage auditlog.Storage, batch []auditlog.Event) (reason string, err error) {
	defer func() {
		if p := recover(); p != nil {
			reason, err = AuditDropFailed, fmt.Errorf("the audit storage panicked: %v\n%s", p, debug.Stack())
		}
	}()
	return appendOnce(ctx, storage, batch)
}

// last appends at most one batch before close's time is up, and gives up what
// is left.
func (r *auditRefusals) last() {
	if limit := time.Until(r.closeBy); limit > 0 {
		if batch, storage := r.take(); len(batch) > 0 {
			r.flush(storage, batch, limit)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if n := len(r.waiting); n > 0 {
		r.counters.count(AuditDropShutdown, n)
		slog.Error("refused and failed requests were not recorded", "reason", AuditDropShutdown, "events", n)
	}
	r.waiting = nil
}

// close ends the flusher within auditAppendLimit, before the store closes its
// pools.
func (r *auditRefusals) close() {
	r.mu.Lock()
	done := r.done
	if !r.closed {
		r.closed, r.closeBy = true, elapsedClock().Add(auditAppendLimit)
		close(r.stop)
	}
	r.mu.Unlock()
	if done != nil {
		<-done
	}
}

// AppendUnknownOutcome records that a's write of obj may have taken effect:
// failed with CLUSTER_WRITE_OUTCOME_UNKNOWN, when err says that its commit may
// have happened. For any other err it does nothing. With a storage apart from
// the main database this is the only trace such a write leaves, so it takes
// AppendAudit's one attempt and neither the buffer nor the limits of the
// refusals. The caller drops its caches first.
func (s *Store) AppendUnknownOutcome(ctx context.Context, a Audit, obj AuditObject, err error) {
	var product *messages.ProductError
	if errors.Is(err, ErrStopWriteOutcomeUnknown) ||
		(errors.As(err, &product) && product.Code() == messages.ErrorClusterWriteOutcomeUnknown) {
		_ = s.AppendAudit(ctx, a, obj, AuditResultFailed, messages.ErrorClusterWriteOutcomeUnknown) // logged and counted there
	}
}
