//go:build linux && dqlite

package app

import (
	"context"
	"log/slog"
	"sync"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// singleMemberTrustClosure enforces ADR 0148 decision 3 in the single-member
// runtime (including a seed freshly restored from backup): a negative verdict
// about trust-root materials closes business (readyz and business routes
// refuse with proof_not_eligible and the store write barrier refuses business
// writes) until a subsequent clean verification pass succeeds, which
// automatically reopens business without requiring a process restart
// (GWKS-1160).
type singleMemberTrustClosure struct {
	mu         sync.Mutex
	closed     bool
	reopening  bool
	stopping   bool
	cause      admissionCloseCause
	closeEpoch uint64
	suspension store.BusinessWriteSuspension
}

// open reports whether business admission is currently open.
func (c *singleMemberTrustClosure) open() bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed && !c.stopping
}

// eligible reports whether the store write barrier may admit or reopen
// business writes. During reopen, eligible becomes true while open remains
// false until ReopenBusinessWrites succeeds, preventing HTTP admission from
// racing ahead of the store barrier.
func (c *singleMemberTrustClosure) eligible() bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.stopping && (!c.closed || c.reopening)
}

// isClosed reports whether business is currently closed due to a recoverable
// verdict (not process stop).
func (c *singleMemberTrustClosure) isClosed() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed && !c.stopping
}

// epoch returns the current closure epoch.
func (c *singleMemberTrustClosure) epoch() uint64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closeEpoch
}

// close closes business admission and suspends business writes on st.
// SuspendBusinessWritesForReopen only acquires the barrier mutex and never
// invokes callbacks, so holding c.mu preserves strict (closeEpoch, suspension)
// ordering against concurrent reopens.
func (c *singleMemberTrustClosure) close(cause admissionCloseCause, st *store.Store) {
	if c == nil {
		if st != nil {
			st.SuspendBusinessWrites()
		}
		return
	}
	c.mu.Lock()
	c.reopening = false
	c.closeEpoch++
	c.closed = true
	c.cause = cause
	if cause == closeMemberStopping {
		c.stopping = true
		c.suspension = store.BusinessWriteSuspension{}
		c.mu.Unlock()
		if st != nil {
			st.SuspendBusinessWrites()
		}
		return
	}
	if st != nil {
		c.suspension = st.SuspendBusinessWritesForReopen()
	}
	c.mu.Unlock()
}

// reopen automatically reopens business admission and store business writes
// after a clean verification pass that observed no new verdict since
// expectedEpoch.
func (c *singleMemberTrustClosure) reopen(expectedEpoch uint64, st *store.Store, log *slog.Logger) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	if !c.closed || c.stopping || c.closeEpoch != expectedEpoch {
		c.mu.Unlock()
		return false
	}
	susp := c.suspension
	prevCause := c.cause
	c.reopening = true
	c.mu.Unlock()

	var reopenErr error
	if st != nil {
		reopenErr = st.ReopenBusinessWrites(susp)
	}

	c.mu.Lock()
	c.reopening = false
	if reopenErr != nil || c.stopping || c.closeEpoch != expectedEpoch {
		c.mu.Unlock()
		return false
	}
	c.closed = false
	c.cause = ""
	c.suspension = store.BusinessWriteSuspension{}
	c.mu.Unlock()

	if log != nil {
		log.Info("single-member business admission reopened after clean trust-root verification", "previous_cause", string(prevCause))
	}
	return true
}

// installSingleMemberTrustClosure installs the single-member trust-root
// closure state and opens the store's business write barrier in its initial
// open state (GWKS-1160).
func (a *App) installSingleMemberTrustClosure() error {
	c := &singleMemberTrustClosure{}
	a.singleMemberTrust = c
	a.store.OnWriterRefused(func() { a.invalidateCandidateMaterialEligibility(closeWriterRefused) })
	if err := a.store.InstallBusinessWriteBarrier(func(context.Context) error {
		if !c.eligible() {
			return store.ErrBusinessWritesClosed
		}
		return nil
	}); err != nil {
		return err
	}
	return a.store.OpenBusinessWrites()
}

// singleMemberTrustClosesOn reports whether cause closes business in the
// single-member runtime: process stop, negative trust-root verdicts, and
// admission or membership refusals (GWKS-1160). Routine enrollment-origin
// registration (such as a freshly-activated seed recording its own origin on
// first boot) only invalidates multi-member proofs and does not close a single
// member.
func singleMemberTrustClosesOn(cause admissionCloseCause) bool {
	switch cause {
	case closeOwnOriginChanged, closeOriginRegistered:
		return false
	default:
		return true
	}
}

func (a *App) singleMemberTrustClosed() bool {
	return a != nil && a.singleMemberTrust.isClosed()
}

func (a *App) singleMemberTrustEpoch() uint64 {
	if a == nil {
		return 0
	}
	return a.singleMemberTrust.epoch()
}

func (a *App) reopenSingleMemberTrust(expectedEpoch uint64) bool {
	if a == nil || a.singleMemberTrust == nil {
		return false
	}
	return a.singleMemberTrust.reopen(expectedEpoch, a.store, a.log)
}
