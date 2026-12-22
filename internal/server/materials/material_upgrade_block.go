//go:build linux && dqlite

package materials

import (
	"context"
	"errors"
	"fmt"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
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

// RenewalPeerOutcome is what one asked peer did in a renewal.
type RenewalPeerOutcome struct {
	id      uint64
	outcome string
}

const (
	RenewalPeerVoted    = "voted"
	RenewalPeerAwaiting = "awaits_upgrade"
	RenewalPeerOther    = "other"
)

// RenewalPeers is one renewal's record of its peers, kept by the proof's
// peer step through its context.
type RenewalPeers struct {
	mu       sync.Mutex
	peers    []RenewalPeerOutcome
	required int
	// noMajority is set when the peer step ended on no majority and no
	// verdict.
	noMajority bool
}

type renewalPeersKey struct{}

func WithRenewalPeers(ctx context.Context, record *RenewalPeers) context.Context {
	return context.WithValue(ctx, renewalPeersKey{}, record)
}

// RenewalPeerAnswered records one asked peer's outcome; a proof outside a
// renewal records nothing.
func RenewalPeerAnswered(ctx context.Context, id uint64, err error) {
	record, ok := ctx.Value(renewalPeersKey{}).(*RenewalPeers)
	if !ok {
		return
	}
	outcome := RenewalPeerOther
	switch {
	case err == nil:
		outcome = RenewalPeerVoted
	case PeerAwaitsUpgrade(err):
		outcome = RenewalPeerAwaiting
	}
	record.mu.Lock()
	record.peers = append(record.peers, RenewalPeerOutcome{id: id, outcome: outcome})
	record.mu.Unlock()
}

// RenewalPeerStepEnded records how the peer step ended.
func RenewalPeerStepEnded(ctx context.Context, required int, err error) {
	record, ok := ctx.Value(renewalPeersKey{}).(*RenewalPeers)
	if !ok {
		return
	}
	record.mu.Lock()
	record.required = required
	record.noMajority = errors.Is(err, ErrCandidateMaterialNoMajority)
	record.mu.Unlock()
}

// blockedByUpgrade is the rule's condition on this renewal.
func (r *RenewalPeers) blockedByUpgrade() (bool, []RenewalPeerOutcome) {
	r.mu.Lock()
	defer r.mu.Unlock()
	peers := append([]RenewalPeerOutcome(nil), r.peers...)
	if !r.noMajority {
		return false, peers
	}
	voted, awaiting := 0, 0
	for _, peer := range r.peers {
		switch peer.outcome {
		case RenewalPeerVoted:
			voted++
		case RenewalPeerAwaiting:
			awaiting++
		default:
			return false, peers
		}
	}
	return awaiting > 0 && voted+awaiting >= r.required, peers
}

func RenewalPeersAttr(peers []RenewalPeerOutcome) string {
	parts := make([]string, 0, len(peers))
	for _, peer := range peers {
		parts = append(parts, fmt.Sprintf("%d=%s", peer.id, peer.outcome))
	}
	return strings.Join(parts, ",")
}

// setUpgradeHold has the worker tell hold what its renewals found. It is a
// no-op after Run starts.
func (e *Eligibility) setUpgradeHold(hold UpgradeHold) {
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
func (e *Eligibility) noteRenewal(hold UpgradeHold, record *RenewalPeers, proved, verdict bool) {
	if hold == nil {
		return
	}
	blocked, peers := record.blockedByUpgrade()
	hold.Renewed(blocked && !proved && !verdict, verdict, peers)
}

// MaterialPeerAwaitsUpgrade is a peer's 503 that said it awaits a cluster
// upgrade. It wraps the unavailability the read would give without the
// header, so that it is classified as before: no answer, never a verdict.
type MaterialPeerAwaitsUpgrade struct{ err error }

func (e *MaterialPeerAwaitsUpgrade) Error() string {
	return e.err.Error() + " (the member awaits a cluster upgrade)"
}

func (e *MaterialPeerAwaitsUpgrade) Unwrap() error { return e.err }

// RemoteMaterialBatchUnavailable is the batch read's 503. It is always
// ErrRemoteBatchUnavailable, which the proof counts as no answer. A
// refusal the receiver labels as reaching no verdict also keeps the label, so
// a replication pass's read-back takes it as an unavailable peer and not as
// missing bytes (PeerUnreachable), as it does for a single file.
func RemoteMaterialBatchUnavailable(response *http.Response) error {
	if uninspectedMaterialRefusal(response.Header.Get(MaterialRefusalHeader)) {
		return &materialBatchRefusal{status: NewMaterialHolderStatus(response, ErrRemoteBatchUnavailable.Error()+": HTTP 503")}
	}
	if response.Header.Get(MaterialAwaitingHeader) == MaterialAwaitingClusterUpgrade {
		return &MaterialPeerAwaitsUpgrade{err: ErrRemoteBatchUnavailable}
	}
	return ErrRemoteBatchUnavailable
}

// materialBatchRefusal is a batch read's 503 labelled as reaching no verdict:
// ErrRemoteBatchUnavailable that keeps the receiver's account. The
// account (and its awaiting-upgrade mark) is the leaf of its chain.
type materialBatchRefusal struct{ status *ReceiverStatus }

func (e *materialBatchRefusal) Error() string { return e.status.Error() }

func (e *materialBatchRefusal) Unwrap() error { return e.status }

func (e *materialBatchRefusal) Is(target error) bool {
	return target == ErrRemoteBatchUnavailable
}

// PeerAwaitsUpgrade reports a peer whose refusal said it awaits a cluster
// upgrade, on the batch read or on a probe's.
func PeerAwaitsUpgrade(err error) bool {
	var awaits *MaterialPeerAwaitsUpgrade
	var refusal *ReceiverStatus
	return errors.As(err, &awaits) || (errors.As(err, &refusal) && refusal.awaitingUpgrade)
}

// MarkAwaitingUpgrade adds rule 1's header to a material refusal of a member
// that awaits a cluster upgrade.
func MarkAwaitingUpgrade(w http.ResponseWriter, hold UpgradeHold) {
	if hold.AwaitsUpgrade() {
		w.Header().Set(MaterialAwaitingHeader, MaterialAwaitingClusterUpgrade)
	}
}

// admitsUnrecorded reports whether the proof admits now, reading only: no
// expiry is recorded and no close runs (businessHandlerGate.openUnrecorded).
// A renewal bridging past the deadline reads as not admitting; the next
// proof that succeeds asks again.
func (e *Eligibility) admitsUnrecorded() bool {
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

func (e *Eligibility) setOnInvalidatedVerdict(fn func(materialmodel.AdmissionCloseCause, bool)) {
	e.mu.Lock()
	e.onInvalidatedVerdict = fn
	if fn != nil {
		e.onInvalidated = func(cause materialmodel.AdmissionCloseCause) { fn(cause, true) }
	} else {
		e.onInvalidated = nil
	}
	e.mu.Unlock()
}

// invalidateWithVerdict closes eligibility immediately and cancels a proof in
// progress. verdict distinguishes a positive finding against this member from
// a safe-default unclassified close so post-upgrade reopening holds are not
// cleared prematurely (GWKS-763).
func (e *Eligibility) invalidateWithVerdict(cause materialmodel.AdmissionCloseCause, verdict bool) {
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
