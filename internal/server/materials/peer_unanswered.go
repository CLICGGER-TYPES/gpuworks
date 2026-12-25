//go:build linux && dqlite

package materials

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// The bodies the material receiver writes with its 404s when it holds no
// copy of a requested file (material_transport_http.go,
// material_transport_batch.go). They are the receiver's answer as every
// release so far writes it, which is why a peer's 404 is told apart by them.
const (
	ReplicaAbsentBody = "material unavailable"
	BatchAbsentBody   = "material batch source unavailable"
)

// ErrPeerUnanswered is what every PeerUnanswered is: a
// peer that gave no verdict on the bytes it was asked for.
var ErrPeerUnanswered = errors.New("material peer gave no verdict")

// PeerUnansweredReason says why an authenticated peer gave no verdict.
type PeerUnansweredReason string

const (
	// PeerHoldsNoCopy: the receiver answered that it holds no copy of a
	// requested file, as a member that has joined and not yet received
	// every file does.
	PeerHoldsNoCopy PeerUnansweredReason = "holds_no_copy"
	// PeerServesNoRoute: the peer does not serve the material route at all,
	// as a member of another release does while releases are mixed during
	// an upgrade.
	PeerServesNoRoute PeerUnansweredReason = "serves_no_route"
)

// PeerUnanswered is an authenticated peer's answer that is no
// verdict on material bytes: it counts as neither a copy nor a refusal
// (docs/adr/0137, decision 7). Callers ask errors.Is(err,
// ErrPeerUnanswered); reason is for the log.
type PeerUnanswered struct {
	reason PeerUnansweredReason
	status int
}

func (e *PeerUnanswered) Error() string {
	return fmt.Sprintf("remote material peer gave no verdict: HTTP %d, %s", e.status, e.reason)
}

func (e *PeerUnanswered) Is(target error) bool { return target == ErrPeerUnanswered }

// NotFound reads an authenticated peer's 404 for a material read:
// the receiver's own "holds no copy", or a route the peer does not serve.
// Both are no verdict. It reads at most a short body.
func NotFound(response *http.Response) *PeerUnanswered {
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 256))
	reason := PeerServesNoRoute
	switch strings.TrimSpace(string(raw)) {
	case ReplicaAbsentBody, BatchAbsentBody:
		reason = PeerHoldsNoCopy
	}
	return &PeerUnanswered{reason: reason, status: response.StatusCode}
}

// PeerUnansweredReasonOf is the reason in err, or "" when err is not a
// peer's no-verdict answer.
func PeerUnansweredReasonOf(err error) string {
	var unanswered *PeerUnanswered
	if errors.As(err, &unanswered) {
		return string(unanswered.reason)
	}
	return ""
}

// ProofUnansweredError ends a readiness proof whose remote step reached
// no majority because every peer that did not vote gave no verdict, such as
// a peer that holds no copy yet (decision 7 of docs/adr/0137); a step with
// an unreachable peer among them does not end as this. The proof compared
// nothing that speaks against this member. To the proof's callers it is an
// expired deadline, the innermost error materialmodel.ProofUnanswered reads, so
// readiness keeps its last state until the window ends as after any proof
// without an answer. errors.Is(err, ErrPeerUnanswered) holds, and
// PeerUnansweredReasonOf names the reason of the first such peer in the
// proof's peer order.
type ProofUnansweredError struct {
	peer *PeerUnanswered
}

func (e *ProofUnansweredError) Error() string {
	return "no majority of members gave a verdict on this member's material: " + e.peer.Error()
}

func (e *ProofUnansweredError) Unwrap() error { return context.DeadlineExceeded }

func (e *ProofUnansweredError) Is(target error) bool { return target == ErrPeerUnanswered }

func (e *ProofUnansweredError) As(target any) bool {
	peer, ok := target.(**PeerUnanswered)
	if ok {
		*peer = e.peer
	}
	return ok
}
