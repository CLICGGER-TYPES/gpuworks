//go:build linux && dqlite

package materials

import (
	"context"
	"time"
)

// Asking the peers while a renewal is in flight (ADR 0109 decision 11). A
// renewal that hangs on a stalled storage past the last result's deadline
// keeps admission through the in-flight bridge only while the peers answered
// within one proof window. Without asking during the renewal, the last answer
// would be the last success's start, one window before that deadline, and a
// stall the peers answer through would close admission at the deadline. The
// cap stays where the peers last answered plus one window.

// startPeerRecheck asks the peers in the background while the renewal that
// called it is in flight, and returns the function that ends the asking and
// waits for it. Without a contact check it does nothing.
func (e *Eligibility) startPeerRecheck(proofCtx context.Context) (stop func()) {
	e.mu.Lock()
	if e.contact == nil {
		e.mu.Unlock()
		return func() {}
	}
	wake := make(chan struct{}, 1)
	e.peerRecheck = wake
	e.mu.Unlock()
	ctx, cancel := context.WithCancel(proofCtx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.recheckPeers(ctx, wake)
	}()
	return func() {
		cancel()
		<-done
		e.mu.Lock()
		if e.peerRecheck == wake {
			e.peerRecheck = nil
		}
		e.mu.Unlock()
	}
}

// wakePeerRecheck lets the background check look at the clock again: the
// clock that sets deadlines may not be the timers'. It never blocks. Called
// with e.mu held.
func (e *Eligibility) wakePeerRecheck() {
	select {
	case e.peerRecheck <- struct{}{}:
	default:
	}
}

// recheckPeers asks the peers from the last result's deadline minus the
// margin on, at most once per retry interval, each check bounded by that
// interval and run without e.mu. When a majority answers, contactAt moves to
// the check's start. It asks nothing while admission is closed or latched,
// and returns when ctx ends.
func (e *Eligibility) recheckPeers(ctx context.Context, wake <-chan struct{}) {
	var asked time.Time
	for {
		e.mu.Lock()
		contact, interval, now := e.contact, e.interval, e.now()
		var due time.Time
		if !e.deadline.IsZero() && !e.answered {
			due = e.deadline.Add(-e.timing.margin())
			if next := asked.Add(interval); !asked.IsZero() && next.After(due) {
				due = next
			}
		}
		e.mu.Unlock()
		if !due.IsZero() && !now.Before(due) {
			check, cancel := context.WithTimeout(ctx, interval)
			answered := contact(check)
			cancel()
			asked = now
			if answered {
				e.mu.Lock()
				if now.After(e.contactAt) {
					e.contactAt = now
				}
				e.mu.Unlock()
			}
			if ctx.Err() != nil {
				return
			}
			continue
		}
		var timer *time.Timer
		var fire <-chan time.Time
		if !due.IsZero() {
			timer = time.NewTimer(due.Sub(now))
			fire = timer.C
		}
		select {
		case <-ctx.Done():
		case <-wake:
		case <-fire:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}
