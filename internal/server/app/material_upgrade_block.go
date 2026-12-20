//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
)

// A renewal is blocked by a cluster upgrade (ADR 0109 decision 13 rule 2)
// when its peer step reached no majority and no verdict, and the peers that
// awaited the upgrade would have made the majority had they voted: every
// peer asked either voted or said it awaits the upgrade. A peer that refused
// the connection, timed out, was cut by the window or answered 503 without
// saying so is another cause, and the renewal is not blocked: a peer that
// cannot be reached may be restarting or may be broken, and the proof cannot
// tell which. A backup read that never started was not asked.

// renewalPeerOutcome is what one asked peer did in a renewal.
type renewalPeerOutcome struct {
	id      uint64
	outcome string
}

const (
	renewalPeerVoted    = "voted"
	renewalPeerAwaiting = "awaits_upgrade"
	renewalPeerOther    = "other"
)

// renewalPeers is one renewal's record of its peers, kept by the proof's
// peer step through its context.
type renewalPeers struct {
	mu       sync.Mutex
	peers    []renewalPeerOutcome
	required int
	// noMajority is set when the peer step ended on no majority and no
	// verdict.
	noMajority bool
}

type renewalPeersKey struct{}

func withRenewalPeers(ctx context.Context, record *renewalPeers) context.Context {
	return context.WithValue(ctx, renewalPeersKey{}, record)
}

// renewalPeerAnswered records one asked peer's outcome; a proof outside a
// renewal records nothing.
func renewalPeerAnswered(ctx context.Context, id uint64, err error) {
	record, ok := ctx.Value(renewalPeersKey{}).(*renewalPeers)
	if !ok {
		return
	}
	outcome := renewalPeerOther
	switch {
	case err == nil:
		outcome = renewalPeerVoted
	case peerAwaitsUpgrade(err):
		outcome = renewalPeerAwaiting
	}
	record.mu.Lock()
	record.peers = append(record.peers, renewalPeerOutcome{id: id, outcome: outcome})
	record.mu.Unlock()
}

// renewalPeerStepEnded records how the peer step ended.
func renewalPeerStepEnded(ctx context.Context, required int, err error) {
	record, ok := ctx.Value(renewalPeersKey{}).(*renewalPeers)
	if !ok {
		return
	}
	record.mu.Lock()
	record.required = required
	record.noMajority = errors.Is(err, errCandidateMaterialNoMajority)
	record.mu.Unlock()
}

// blockedByUpgrade is the rule's condition on this renewal.
func (r *renewalPeers) blockedByUpgrade() (bool, []renewalPeerOutcome) {
	r.mu.Lock()
	defer r.mu.Unlock()
	peers := append([]renewalPeerOutcome(nil), r.peers...)
	if !r.noMajority {
		return false, peers
	}
	voted, awaiting := 0, 0
	for _, peer := range r.peers {
		switch peer.outcome {
		case renewalPeerVoted:
			voted++
		case renewalPeerAwaiting:
			awaiting++
		default:
			return false, peers
		}
	}
	return awaiting > 0 && voted+awaiting >= r.required, peers
}

func renewalPeersAttr(peers []renewalPeerOutcome) string {
	parts := make([]string, 0, len(peers))
	for _, peer := range peers {
		parts = append(parts, fmt.Sprintf("%d=%s", peer.id, peer.outcome))
	}
	return strings.Join(parts, ",")
}

// setUpgradeHold has the worker tell hold what its renewals found. It is a
// no-op after Run starts.
func (e *materialEligibility) setUpgradeHold(hold *clusterUpgradeHold) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running || e.stopped {
		return
	}
	e.upgrade = hold
}

// noteRenewal tells the hold what one renewal found: blocked only when its
// peer step meets the rule's condition; a success, a verdict or any other
// renewal clears it.
func (e *materialEligibility) noteRenewal(hold *clusterUpgradeHold, record *renewalPeers, proved, verdict bool) {
	if hold == nil {
		return
	}
	blocked, peers := record.blockedByUpgrade()
	hold.renewed(blocked && !proved && !verdict, verdict, peers)
}

// materialPeerAwaitsUpgrade is a peer's 503 that said it awaits a cluster
// upgrade. It wraps the unavailability the read would give without the
// header, so that it is classified as before: no answer, never a verdict.
type materialPeerAwaitsUpgrade struct{ err error }

func (e *materialPeerAwaitsUpgrade) Error() string {
	return e.err.Error() + " (the member awaits a cluster upgrade)"
}

func (e *materialPeerAwaitsUpgrade) Unwrap() error { return e.err }

// remoteMaterialBatchUnavailable is the batch read's 503. It is always
// errRemoteMaterialBatchUnavailable, which the proof counts as no answer. A
// refusal the receiver labels as reaching no verdict also keeps the label, so
// a replication pass's read-back takes it as an unavailable peer and not as
// missing bytes (peerUnreachable), as it does for a single file.
func remoteMaterialBatchUnavailable(response *http.Response) error {
	if uninspectedMaterialRefusal(response.Header.Get(materialRefusalHeader)) {
		return &materialBatchRefusal{status: newMaterialHolderStatus(response, errRemoteMaterialBatchUnavailable.Error()+": HTTP 503")}
	}
	if response.Header.Get(materialAwaitingHeader) == materialAwaitingClusterUpgrade {
		return &materialPeerAwaitsUpgrade{err: errRemoteMaterialBatchUnavailable}
	}
	return errRemoteMaterialBatchUnavailable
}

// materialBatchRefusal is a batch read's 503 labelled as reaching no verdict:
// errRemoteMaterialBatchUnavailable that keeps the receiver's account. The
// account (and its awaiting-upgrade mark) is the leaf of its chain.
type materialBatchRefusal struct{ status *materialReceiverStatus }

func (e *materialBatchRefusal) Error() string { return e.status.Error() }

func (e *materialBatchRefusal) Unwrap() error { return e.status }

func (e *materialBatchRefusal) Is(target error) bool {
	return target == errRemoteMaterialBatchUnavailable
}

// peerAwaitsUpgrade reports a peer whose refusal said it awaits a cluster
// upgrade, on the batch read or on a probe's.
func peerAwaitsUpgrade(err error) bool {
	var awaits *materialPeerAwaitsUpgrade
	var refusal *materialReceiverStatus
	return errors.As(err, &awaits) || (errors.As(err, &refusal) && refusal.awaitingUpgrade)
}

// markAwaitingUpgrade adds rule 1's header to a material refusal of a member
// that awaits a cluster upgrade.
func markAwaitingUpgrade(w http.ResponseWriter, hold *clusterUpgradeHold) {
	if hold.awaitsUpgrade() {
		w.Header().Set(materialAwaitingHeader, materialAwaitingClusterUpgrade)
	}
}

// admitsUnrecorded reports whether the proof admits now, reading only: no
// expiry is recorded and no close runs (businessHandlerGate.openUnrecorded).
// A renewal bridging past the deadline reads as not admitting; the next
// proof that succeeds asks again.
func (e *materialEligibility) admitsUnrecorded() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped || e.deadline.IsZero() || (e.runCtx != nil && e.runCtx.Err() != nil) {
		return false
	}
	if e.proofCtx != nil && e.proofCtx.Err() != nil {
		return false
	}
	return e.now().Before(e.deadline)
}

func (e *materialEligibility) setOnInvalidatedVerdict(fn func(admissionCloseCause, bool)) {
	e.mu.Lock()
	e.onInvalidatedVerdict = fn
	if fn != nil {
		e.onInvalidated = func(cause admissionCloseCause) { fn(cause, true) }
	} else {
		e.onInvalidated = nil
	}
	e.mu.Unlock()
}

// invalidateWithVerdict closes eligibility immediately and cancels a proof in
// progress. verdict distinguishes a positive finding against this member from
// a safe-default unclassified close so post-upgrade reopening holds are not
// cleared prematurely (GWKS-763).
func (e *materialEligibility) invalidateWithVerdict(cause admissionCloseCause, verdict bool) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.epoch++
	e.noteCloseCauseLocked(cause)
	e.closeAdmission()
	cancel := e.cancel
	onInvalidated := e.onInvalidated
	onInvalidatedVerdict := e.onInvalidatedVerdict
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if onInvalidatedVerdict != nil {
		onInvalidatedVerdict(cause, verdict)
	} else if onInvalidated != nil {
		onInvalidated(cause)
	}
}
