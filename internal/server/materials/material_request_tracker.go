//go:build linux && dqlite

package materials

import (
	"context"
	"errors"
	"net/http"
	"sync"
)

// RequestTracker accounts for admitted HTTP work until its handler
// returns. A future freeze coordinator can withdraw and wait for these local
// requests; an idle tracker alone says nothing about other members or workers.
type RequestTracker struct {
	mu     sync.Mutex
	active int
	closed bool
	idle   chan struct{}
	stop   context.Context
	cancel context.CancelFunc
}

func NewRequestTracker() *RequestTracker {
	idle := make(chan struct{})
	close(idle)
	ctx, cancel := context.WithCancel(context.Background())
	return &RequestTracker{idle: idle, stop: ctx, cancel: cancel}
}

func (t *RequestTracker) wrap(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// A request this member does not run is answered as reaching no
		// verdict, never with an empty 200 (ADR 0148 decision 9).
		if r.Context().Err() != nil {
			refuseMaterialRequestWithdrawn(w)
			return
		}
		stop, ok := t.begin()
		if !ok {
			refuseMaterialRequestWithdrawn(w)
			return
		}
		defer t.end()
		ctx, cancel := context.WithCancel(r.Context())
		stopCancel := context.AfterFunc(stop, cancel)
		defer func() { stopCancel(); cancel() }()
		if ctx.Err() != nil {
			refuseMaterialRequestWithdrawn(w)
			return
		}
		next(w, r.WithContext(ctx))
	}
}

func (t *RequestTracker) begin() (context.Context, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, false
	}
	if t.active == 0 {
		t.idle = make(chan struct{})
	}
	t.active++
	return t.stop, true
}

func (t *RequestTracker) end() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.active--
	if t.active == 0 {
		close(t.idle)
	}
}

func (t *RequestTracker) run(ctx context.Context, work func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stop, ok := t.begin()
	if !ok {
		return errors.New("material work is closed")
	}
	defer t.end()
	workCtx, cancel := context.WithCancel(ctx)
	stopCancel := context.AfterFunc(stop, cancel)
	defer func() { stopCancel(); cancel() }()
	if err := workCtx.Err(); err != nil {
		return err
	}
	return work(workCtx)
}

func (t *RequestTracker) closeAdmissions() {
	t.mu.Lock()
	t.closed = true
	t.cancel()
	t.mu.Unlock()
}

func (t *RequestTracker) reopen() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active != 0 {
		return errors.New("material work is still active")
	}
	if t.closed {
		t.stop, t.cancel = context.WithCancel(context.Background())
		t.closed = false
	}
	return nil
}

func (t *RequestTracker) wait(ctx context.Context) error {
	t.mu.Lock()
	idle := t.idle
	t.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// withdraw waits for already admitted handlers. A timed-out wait stays closed
// to new requests; the caller must not mistake that timeout for a drain.
func (t *RequestTracker) withdraw(ctx context.Context) error {
	t.closeAdmissions()
	return t.wait(ctx)
}
