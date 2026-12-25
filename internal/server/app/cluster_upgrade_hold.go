//go:build linux && dqlite

package app

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// clusterUpgradeHold is what a member knows, beyond its own maintenance
// phase, about a cluster upgrade it is part of (ADR 0109 decision 13). It
// belongs to the member process, not to a business generation: the closed
// gate, the member's forwarder and its proof worker share one. It is memory
// only and decides which code a refusal carries; it never refuses anything
// itself.
//
//   - awaiting: this executable waits for the upgrade to migrate the schema
//     (rule 1), so its material refusals say so to the other members.
//   - blocked: the proof worker's last renewal was held up only by peers
//     that await the upgrade (rule 2).
//   - reopening: this process closed its business for the upgrade and the
//     phase is back to serving, but business has not opened yet (rule 3).
type clusterUpgradeHold struct {
	log *slog.Logger
	now func() time.Time

	mu sync.Mutex
	// awaiting is rule 1's state; closed records that this process closed
	// its business for the upgrade, so that serving starts reopening.
	awaiting, closed bool
	blocked          bool
	// reopenUntil is the end of the reopening; zero when not reopening.
	reopenUntil time.Time
	// businessOpen and routeReady are the two halves of "business really
	// opens" (rule 3): the gate's, set once (nil: business never opens), and
	// the forwarder's of the generation serving now (nil: no forwarder, the
	// member serves locally).
	businessOpen, routeReady func() bool
}

func newClusterUpgradeHold(log *slog.Logger) *clusterUpgradeHold {
	if log == nil {
		log = slog.Default()
	}
	return &clusterUpgradeHold{log: log, now: time.Now}
}

// materialAwaitingHeader rides on a material refusal of a member that
// awaits a cluster upgrade. The refusal's label stays receiver-not-started:
// an older sender reads only the label, and a new label would be a verdict
// to it.
const (
	materialAwaitingHeader         = materials.MaterialAwaitingHeader
	materialAwaitingClusterUpgrade = materials.MaterialAwaitingClusterUpgrade
)

// proofRefusalsOfAnUpgrade are the refusals a stalled proof gives: rule 2
// answers them with the upgrade's code while the proof is blocked by the
// upgrade, and rule 3 while the member reopens.
var proofRefusalsOfAnUpgrade = []string{
	refusalProofHeadroom, refusalProofExpired, refusalProofMissing, refusalProofStopped, refusalNoGeneration,
}

// refusalsOfAReopening are the refusals rule 3 answers with the upgrade's
// code besides proofRefusalsOfAnUpgrade: a leader replaced last, or being
// elected, is the expected passage of a reopening.
var refusalsOfAReopening = []string{refusalNoKnownLeader, refusalLeaderUnreachable}

// refusalsThatEndAReopening are the states an operator has to act on: rule 3
// stops answering as an upgrade at once when one appears.
var refusalsThatEndAReopening = []string{
	refusalMemberRevoked, refusalIdentityConflict, refusalDataSuperseded, refusalProofNotEligible, refusalClockSkew,
	refusalTargetNotCurrent, refusalPeerNotAdmitted,
}

// answersAsUpgrade reports whether a refusal for reason is answered with the
// cluster upgrade's code. Every reason not named above keeps its own code:
// a verdict, an operator's state, a stopping member, a full disk.
func (h *clusterUpgradeHold) answersAsUpgrade(reason string) bool {
	if h == nil {
		return false
	}
	if slices.Contains(refusalsThatEndAReopening, reason) {
		h.endReopening("operator_state", reason)
		return false
	}
	proof := slices.Contains(proofRefusalsOfAnUpgrade, reason)
	if !proof && !slices.Contains(refusalsOfAReopening, reason) {
		return false
	}
	h.mu.Lock()
	blocked := h.blocked
	h.mu.Unlock()
	return (proof && blocked) || h.reopening()
}

// awaitSchema is rule 1 for an executable ahead of the schema or missing an
// extension's migrations.
func (h *clusterUpgradeHold) awaitSchema() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.awaiting, h.closed = true, true
	h.mu.Unlock()
}

// observePhase follows the maintenance phase the member reads at startup.
// upgrading awaits the upgrade (rule 1); serving after this process closed
// for the upgrade reopens for at most window (rule 3); any other phase is
// not an upgrade this member waits for, and its refusals say nothing.
func (h *clusterUpgradeHold) observePhase(phase string, window time.Duration) {
	if h == nil {
		return
	}
	h.mu.Lock()
	switch phase {
	case store.MaintenanceUpgrading:
		h.awaiting, h.closed = true, true
	case store.MaintenanceServing:
		reopen := h.closed
		h.awaiting, h.closed = false, false
		if reopen {
			h.reopenUntil = h.now().Add(window)
		}
		h.mu.Unlock()
		if reopen {
			h.log.Info("cluster upgrade finished; business answers as upgrading until it opens", "within_ms", window.Milliseconds())
		}
		return
	default:
		h.awaiting = false
	}
	h.mu.Unlock()
}

// awaitsUpgrade is rule 1's state.
func (h *clusterUpgradeHold) awaitsUpgrade() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.awaiting
}

func (h *clusterUpgradeHold) AwaitsUpgrade() bool { return h.awaitsUpgrade() }

// reopening reports rule 3's state; a reopening past its window ends here.
func (h *clusterUpgradeHold) reopening() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	until := h.reopenUntil
	h.mu.Unlock()
	if until.IsZero() {
		return false
	}
	if h.now().Before(until) {
		return true
	}
	h.endReopening("window_passed", "")
	return false
}

// setBusinessOpen is the gate's half of rule 3's clear.
func (h *clusterUpgradeHold) setBusinessOpen(open func() bool) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.businessOpen = open
	h.mu.Unlock()
}

// setRouteReady is the forwarder's half of rule 3's clear; each generation's
// forwarder replaces its predecessor's.
func (h *clusterUpgradeHold) setRouteReady(ready func() bool) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.routeReady = ready
	h.mu.Unlock()
}

// reconsider ends a reopening once business really opens (rule 3): the
// gate's businessOpen, and, for a member that forwards, its route to the
// leader it observes judged up on a counted answer. It is a state, not an
// event: whoever changes one of its inputs (the generation, the proof, a
// route verdict, the leader observation) calls it, whatever the order the
// inputs change in. Neither predicate runs under the hold's lock.
func (h *clusterUpgradeHold) reconsider(why string) {
	if !h.reopening() {
		return
	}
	h.mu.Lock()
	open, route := h.businessOpen, h.routeReady
	h.mu.Unlock()
	// Without the gate's half nothing says business opened: only the window
	// or a verdict ends the reopening then.
	if open == nil || !open() || (route != nil && !route()) {
		return
	}
	h.endReopening(why, "")
}

// endReopening ends rule 3's state: business opened, a verdict or an
// operator's state appeared, or the window passed.
func (h *clusterUpgradeHold) endReopening(why, reason string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	was := !h.reopenUntil.IsZero()
	h.reopenUntil = time.Time{}
	h.mu.Unlock()
	if was {
		h.log.Info("business no longer answers as upgrading after the cluster upgrade", "why", why, "reason", reason)
	}
}

// isBlocked is rule 2's state.
func (h *clusterUpgradeHold) isBlocked() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.blocked
}

// renewed records what the proof worker made of a renewal: blocked when only
// peers awaiting the upgrade held it up, and a verdict, which also ends a
// reopening. peers is each asked peer's outcome, for the log.
func (h *clusterUpgradeHold) renewed(blocked, verdict bool, peers []materials.RenewalPeerOutcome) {
	if h == nil {
		return
	}
	if verdict {
		h.endReopening("verdict", "")
	}
	h.mu.Lock()
	was := h.blocked
	h.blocked = blocked
	h.mu.Unlock()
	switch {
	case blocked && !was:
		h.log.Warn("material proof is blocked by a cluster upgrade: the peers that did not vote await it; business answers as upgrading", "peers", materials.RenewalPeersAttr(peers))
	case !blocked && was:
		h.log.Info("material proof is no longer blocked by a cluster upgrade", "verdict", verdict, "peers", materials.RenewalPeersAttr(peers))
	}
}

func (h *clusterUpgradeHold) Renewed(blocked, verdict bool, peers []materials.RenewalPeerOutcome) {
	h.renewed(blocked, verdict, peers)
}

func (h *clusterUpgradeHold) Verdict(cause admissionCloseCause) {
	h.verdict(cause)
}

// verdictCloseCauses are the closes that are verdicts on this member: a
// cluster upgrade does not explain them, so they end both rule 2's and rule
// 3's state. closeProofFailed is not one: the proof worker gives it to a
// renewal with no answer too (a member's first proof in this process, while
// its peers still refuse unstarted), and the worker tells the hold itself
// whether a renewal was a verdict (materialEligibility.noteRenewal).
var verdictCloseCauses = []admissionCloseCause{
	closeTransportRefused, closeOwnOriginChanged, closeMemberAbsent, closeMaterialProbe,
	closeMaterialStartup, closeMaterialCheck, closeMaterialPass, closeWriterRefused,
}

// verdict ends both states on a verdict that closed admission.
func (h *clusterUpgradeHold) verdict(cause admissionCloseCause) {
	if h == nil {
		return
	}
	h.endReopening("verdict", string(cause))
	h.mu.Lock()
	was := h.blocked
	h.blocked = false
	h.mu.Unlock()
	if was {
		h.log.Info("material proof is no longer blocked by a cluster upgrade", "verdict", string(cause))
	}
}

// clusterUpgradeRetryAfter is when a client refused for a cluster upgrade
// asks again.
const clusterUpgradeRetryAfter = 5 * time.Second

// answerClusterUpgrade is the answer of a member closed by a cluster
// upgrade: a browser gets the progress page, anything else 503 with the
// upgrade's code. The status is any closed member's, so an entry keeps
// treating it as not ready; the code tells a client why, and that the answer
// will change without its doing anything.
func answerClusterUpgrade(w http.ResponseWriter, r *http.Request, refusals *businessRefusals) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "close")
	// The page is a refusal like any other answer in the window: an entry
	// or a diagnosis counts it under its code.
	refusals.mark(w, r, refusalClusterUpgrade)
	if wantsUpgradePage(r) {
		serveClusterUpgradePage(w)
		return
	}
	// A refusal: code, header and Retry-After as before, in the refusal's
	// one shape (ADR 0147 decision 3 A).
	messages.WriteRefusal(w, messages.Retryable(api.ErrorClusterUpgradeInProgress, clusterUpgradeRetryAfter, nil,
		"the control-plane cluster is being upgraded; the request was not processed").Because(w.Header().Get(businessRefusalHeader)))
}

// refusePublic refuses a request on the public path: as the cluster upgrade
// while the hold says so, otherwise with reason. The member route's own
// answers to the other members keep their codes and do not come here.
func (f *memberForward) refusePublic(w http.ResponseWriter, r *http.Request, reason string) {
	if f.hold.answersAsUpgrade(reason) {
		answerClusterUpgrade(w, r, f.refusals)
		return
	}
	f.refusals.refuse(w, r, reason)
}

// routeReadyForReopening is the forwarder's half of rule 3's clear: true on
// a member that does not forward (no member route configured, or it leads by
// a fresh observation); otherwise its route must be serving and its verdict on
// the leader it observes must exist, count no failure, not be down, and have
// been last counted by this generation's own probe. A member configured for
// the member route whose ServeMemberSessions has not registered its server yet
// (or already stopped) is not ready, not "not forwarding" (GWKS-971). This is
// stricter than readiness, for which no verdict yet is reachable (ADR 0106
// decision 3), and a member with no fresh observation forwards nowhere and is
// not ready. A verdict a rebuilt generation carried over keeps a route that is
// down closed, but does not reopen it: the stack that reopens has not had an
// answer through the route yet (GWKS-969).
func (f *memberForward) routeReadyForReopening() bool {
	f.mu.Lock()
	configured := f.id != 0 && f.peerTLS != nil
	serving := f.server != nil
	f.mu.Unlock()
	if !configured {
		return true
	}
	if !serving {
		return false
	}
	leader, known := f.observedLeader()
	if !known {
		return false
	}
	if leader == f.memberID() {
		return true
	}
	reach := f.reach.current()
	return reach != nil && reach.leader == leader && reach.failures == 0 && !reach.down && f.counted.Load() == leader
}

// refusalsRelayedInAReopening are the leader's own refusals a forward
// carries back while the leader settles: its observation not yet fresh, a
// member that does not lead yet, or no word yet on this member's admission.
// While this member reopens they answer as the upgrade, as its own do.
var refusalsRelayedInAReopening = []string{refusalNoKnownLeader, refusalNotTheLeader, refusalPeerUndecided}

// errRelayedReopening turns a relayed refusal into the upgrade's answer, in
// the proxy's error handler.
var errRelayedReopening = errors.New("the leader's refusal is answered as the cluster upgrade while this member reopens")

// isClosedForRecovery reports whether this member is currently closed to new
// business requests (clock skew, unreachable leader, proof closure, upgrade).
// While closed, a pre-closure in-flight request finishing must not report that
// business is served again (GWKS-897).
func (f *memberForward) isClosedForRecovery() bool {
	if f == nil {
		return false
	}
	if f.businessClosed != nil && f.businessClosed() {
		return true
	}
	return f.businessRefusal() != ""
}

// relayedAnswer is the proxy's view of the leader's answer. Any answer but a
// refusal ends a run of refusals, and a reopening: business is served, unless
// this member is currently closed or the request was admitted before the latest
// refusal (GWKS-897). A refusal of the leader's settling, while this member
// reopens, is replaced by the upgrade's answer; every other refusal reaches the
// client as the leader gave it.
func (f *memberForward) relayedAnswer(resp *http.Response) error {
	reason := resp.Header.Get(businessRefusalHeader)
	if reason == "" {
		if !f.isClosedForRecovery() {
			var recovered bool
			if resp.Request != nil {
				if admitted, ok := admittedRefusalEpoch(resp.Request.Context()); ok {
					recovered = f.refusals.servedAt(admitted)
				} else {
					recovered = f.refusals.servedAt(f.refusals.currentEpoch())
				}
			} else {
				recovered = f.refusals.servedAt(f.refusals.currentEpoch())
			}
			if recovered && f.hold.reopening() {
				f.hold.endReopening("relayed_served", "")
			}
		}
		return nil
	}
	if reason == refusalPeerNotAdmitted {
		// The leader's only relayed refusal about this member: an
		// operator's state, which a reopening does not hide. Its other
		// codes describe the leader and keep the leader's code alone.
		f.hold.endReopening("operator_state", reason)
		return nil
	}
	if slices.Contains(refusalsRelayedInAReopening, reason) && f.hold.reopening() {
		// Drain the short refusal body cleanly before ReverseProxy closes the
		// response (answerNotReady sets Connection: close on the refusal, so
		// the transport will not reuse the socket; draining keeps EOF tidy
		// when talking to an older leader that omits Connection: close).
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, relayedRefusalDrain))
		return errRelayedReopening
	}
	return nil
}

// relayedRefusalDrain bounds what is read of a relayed refusal replaced by
// the upgrade's answer; a refusal is a short JSON error.
const relayedRefusalDrain = 16 << 10

// answerRelayedReopening answers a request whose relayed refusal
// relayedAnswer replaced.
func (f *memberForward) answerRelayedReopening(w http.ResponseWriter, r *http.Request, err error) bool {
	if !errors.Is(err, errRelayedReopening) {
		return false
	}
	answerClusterUpgrade(w, r, f.refusals)
	return true
}
