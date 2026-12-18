// Package lifecycle holds what a server's sleep, wake and replica orders
// share: the lock that serializes them, and the nodes an operator named for a
// deployment's next replicas. One Orders serves one server; the controller
// builds it and the app hands it to the API and the automation.
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// ErrTermNotReady is returned by Orders.LockForTerm when the wait context
// expires before the current leadership term has started and reset wake
// sightings.
var ErrTermNotReady = errors.New("lifecycle: controller leadership term has not begun")

// Orders is a server's order lock and placement hints. Its zero value is
// ready to use.
type Orders struct {
	// mu serializes sleep and wake orders, whoever gives them. Admission
	// reads the ledger and then writes an intent the ledger reads next, so
	// two wakes checked at once could both fit a card only one of them gets.
	// Replica orders do not take it.
	mu sync.Mutex

	hintMu sync.Mutex
	// hints are the node UUIDs queued for each deployment's next replica
	// starts, by deployment.
	hints map[uint][]string

	// sightings is where a sleep's guard counts each wake in flight from
	// (Sightings).
	sightings WakeSightings

	// termMu guards the leadership-term readiness gate used on control-plane
	// cluster members (RequireTerm). Between EndTerm and the next BeginTerm,
	// LockForTerm waits so API sleep and yielding-wake paths never read or
	// populate sightings from before the new term cleared them (GWKS-1097).
	// Lock order: mu -> termMu (and mu -> sightings.mu).
	termMu      sync.Mutex
	requireTerm bool
	termActive  bool
	termReadyCh chan struct{}
}

// Sightings is the server's WakeSightings, shared by every sleep order.
func (o *Orders) Sightings() *WakeSightings { return &o.sightings }

// ForgetWakeSightings drops what the server holds about the deployment's
// wakes in flight: it stopped or is gone.
func (o *Orders) ForgetWakeSightings(deploymentID uint) { o.sightings.Forget(deploymentID) }

// Lock takes the order lock and returns its release.
func (o *Orders) Lock() (unlock func()) {
	o.mu.Lock()
	return o.mu.Unlock
}

// RequireTerm marks this Orders as belonging to a control-plane cluster
// member: LockForTerm waits until BeginTerm has reset wake sightings for the
// current leadership term, and waits again once EndTerm marks the term over.
// A single-node server never calls RequireTerm, so LockForTerm acquires the
// lock immediately.
func (o *Orders) RequireTerm() {
	o.termMu.Lock()
	defer o.termMu.Unlock()
	o.requireTerm = true
	if !o.termActive && o.termReadyCh == nil {
		o.termReadyCh = make(chan struct{})
	}
}

// BeginTerm clears wake sightings for the new leadership term and opens the
// term gate for callers waiting in LockForTerm.
func (o *Orders) BeginTerm() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sightings.Reset()
	o.termMu.Lock()
	if !o.termActive {
		o.termActive = true
		if o.termReadyCh != nil {
			close(o.termReadyCh)
		} else {
			ch := make(chan struct{})
			close(ch)
			o.termReadyCh = ch
		}
	}
	o.termMu.Unlock()
}

// EndTerm closes the term gate and clears wake sightings when a leadership
// term ends, ensuring no API sleep call between terms reads or populates
// sightings.
func (o *Orders) EndTerm() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.termMu.Lock()
	if o.termActive || o.termReadyCh == nil {
		o.termActive = false
		o.termReadyCh = make(chan struct{})
	}
	o.termMu.Unlock()
	o.sightings.Reset()
}

// LockForTerm waits until a leadership term is active (when RequireTerm was
// set) and acquires the order lock atomically inside that term. When
// RequireTerm was not set (single-node server), it acquires the lock at once.
// If ctx ends before a term is active, it returns ErrTermNotReady.
func (o *Orders) LockForTerm(ctx context.Context) (func(), error) {
	for {
		o.termMu.Lock()
		required := o.requireTerm
		active := o.termActive
		ch := o.termReadyCh
		o.termMu.Unlock()
		if !required {
			o.mu.Lock()
			return o.mu.Unlock, nil
		}
		if !active {
			select {
			case <-ch:
			case <-ctx.Done():
				return nil, fmt.Errorf("%w: %w", ErrTermNotReady, ctx.Err())
			}
		}
		o.mu.Lock()
		o.termMu.Lock()
		stillActive := !o.requireTerm || o.termActive
		o.termMu.Unlock()
		if stillActive {
			return o.mu.Unlock, nil
		}
		o.mu.Unlock()
	}
}

// HintPlacement queues node UUIDs for the deployment's next replica starts,
// replacing what was queued before; no nodes drops the queue. An operator
// scaling a single-node deployment up may name the nodes its new replicas
// start on. The hint covers only their first placement: the controller tries
// the named node first when it next starts a replica, and afterwards the
// replica is an ordinary one, rebuilt and moved like any other. Hints live in
// memory; a server restart before the replicas start leaves them to the
// candidate pool.
func (o *Orders) HintPlacement(deploymentID uint, nodes []string) {
	o.hintMu.Lock()
	defer o.hintMu.Unlock()
	if len(nodes) == 0 {
		delete(o.hints, deploymentID)
		return
	}
	if o.hints == nil {
		o.hints = map[uint][]string{}
	}
	o.hints[deploymentID] = append([]string(nil), nodes...)
}

// NextPlacementHint is the node the deployment's next replica should try
// first, if one is queued.
func (o *Orders) NextPlacementHint(deploymentID uint) (string, bool) {
	o.hintMu.Lock()
	defer o.hintMu.Unlock()
	queued := o.hints[deploymentID]
	if len(queued) == 0 {
		return "", false
	}
	return queued[0], true
}

// ConsumePlacementHint drops the first queued node once a replica start has
// tried it, whether it took the replica or not.
func (o *Orders) ConsumePlacementHint(deploymentID uint, node string) {
	o.hintMu.Lock()
	defer o.hintMu.Unlock()
	queued := o.hints[deploymentID]
	if len(queued) == 0 || queued[0] != node {
		return
	}
	if len(queued) == 1 {
		delete(o.hints, deploymentID)
		return
	}
	o.hints[deploymentID] = queued[1:]
}

// ForgetPlacementHints drops every deployment's queued placement hints. The
// order lock is not touched.
func (o *Orders) ForgetPlacementHints() {
	o.hintMu.Lock()
	defer o.hintMu.Unlock()
	o.hints = nil
}

// ForgetPlacementHint drops the deployment's queued nodes.
func (o *Orders) ForgetPlacementHint(deploymentID uint) {
	o.HintPlacement(deploymentID, nil)
}
