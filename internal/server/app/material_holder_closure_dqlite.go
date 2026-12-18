//go:build linux && dqlite

package app

import (
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func (e *materialEligibility) noteCloseCauseLocked(cause admissionCloseCause) {
	switch cause {
	case closeWriterRefused, closeTransportRefused, closeMemberAbsent:
		e.membershipClose = cause
		e.managementClose = cause
	case closeMaterialCheck, closeMaterialStartup, closeMaterialProbe, closeMaterialPass, closeOwnOriginChanged:
		e.managementClose = cause
	}
}

// membershipCloseReason reports why this member is closed for membership
// reasons (not admitted or admission revoked), or "" otherwise.
func (e *materialEligibility) membershipCloseReason() string {
	if e == nil {
		return ""
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	switch e.refusal {
	case refusalMemberRevoked, refusalIdentityConflict:
		return e.refusal
	}
	return string(e.membershipClose)
}

// managementCloseReason reports why this member's management plane is closed
// for membership or own-trust-root reasons (ADR 0109 decision 19), or "" when
// the management plane stays open.
func (e *materialEligibility) managementCloseReason() string {
	if e == nil {
		return ""
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	switch e.refusal {
	case refusalMemberRevoked, refusalIdentityConflict:
		return e.refusal
	}
	return string(e.managementClose)
}

// closedClock returns the member's closed clock verdict when this member is
// not currently the observed leader, even when business is closed and no
// forwarder is active.
func (r *memberRuntime) closedClock() *memberClock {
	if r == nil {
		return nil
	}
	if r.forward != nil {
		return r.forward.closedClock()
	}
	if r.route != nil {
		if f := r.route.current.Load(); f != nil {
			return f.closedClock()
		}
	}
	if clock := r.clock.current(); clock.closed() {
		return clock
	}
	return nil
}

// managementClosure returns the coded 503 refusal that closes the management
// plane and local admin-session socket (ADR 0109 decision 19), or nil when
// management requests should be served.
func (r *memberRuntime) managementClosure() *messages.Refusal {
	if r == nil {
		return nil
	}
	if r.clusterGeneration != nil {
		if err := r.clusterGeneration.Err(); err != nil {
			var product *messages.ProductError
			if errorsAsProduct(err, &product) {
				return messages.Persistent(product.Code(), product.Params(), product.Error())
			}
			return messages.Persistent(messages.ErrorClusterDataSuperseded, nil, err.Error())
		}
	}
	var eligibility *materialEligibility
	if r.eligibility != nil {
		eligibility = r.eligibility()
	}
	if superseded := eligibility.supersededBy(); superseded != nil {
		product := superseded.ProductError()
		return messages.Persistent(product.Code(), product.Params(), product.Error())
	}
	if clock := r.closedClock(); clock != nil {
		return messages.Retryable(api.ErrorClusterClockSkew, proto.ConnectRetryAfterSeconds*time.Second,
			map[string]any{"offset_ms": clock.offset.Milliseconds(), "limit_ms": memberClockCloseAfter.Milliseconds()},
			"this member's clock differs from the cluster leader's beyond the limit; the request was not processed")
	}
	if reason := eligibility.managementCloseReason(); reason != "" {
		return messages.Retryable(api.ErrorClusterUnavailable, proto.ConnectRetryAfterSeconds*time.Second,
			map[string]any{"reason": reason},
			"this member's cluster management plane is unavailable")
	}
	return nil
}

func errorsAsProduct(err error, target **messages.ProductError) bool {
	if err == nil {
		return false
	}
	if p, ok := err.(interface{ ProductError() *messages.ProductError }); ok {
		*target = p.ProductError()
		return *target != nil
	}
	return false
}

// materialHolderClosure answers the closing reason the holder routes refuse
// under (ADR 0148 decision 1, ADR 0109 decision 19): data superseded by a
// restore refuses every caller, because the old data still admits keys the
// restore revoked; a member not admitted or whose admission is revoked refuses
// every caller; a clock off beyond the limit refuses only callers that are not
// database members, because their read window is judged by this member's clock.
// A negative trust-root verdict is no such reason: a reader checks the bytes
// by digest.
func (r *memberRuntime) materialHolderClosure() materialHolderClosure {
	if r == nil {
		return materialHolderClosure{}
	}
	if r.clusterGeneration != nil && r.clusterGeneration.Err() != nil {
		return materialHolderClosure{code: messages.ErrorClusterDataSuperseded}
	}
	if r.eligibility != nil {
		if e := r.eligibility(); e != nil {
			if e.supersededBy() != nil {
				return materialHolderClosure{code: messages.ErrorClusterDataSuperseded}
			}
			if e.membershipCloseReason() != "" {
				return materialHolderClosure{code: api.ErrorClusterUnavailable}
			}
		}
	}
	if r.closedClock() != nil {
		return materialHolderClosure{code: api.ErrorClusterClockSkew, nonMembersOnly: true}
	}
	return materialHolderClosure{}
}

// newMaterialHolderStatus is a holder route's refusal (ADR 0148 decision
// 1): a 503 carries only the code the answer gave, a closing code of the
// holder (closingMaterialRefusal) or none, never one read into it.
func newMaterialHolderStatus(response *http.Response, text string) *materialReceiverStatus {
	status := newMaterialReceiverStatus(response, text)
	if response.StatusCode == http.StatusServiceUnavailable {
		status.code, status.text = "", text
		if code := response.Header.Get(materialManifestRefusalHeader); closingMaterialRefusal(code) {
			status.code = code
			status.text += " " + code
		}
	}
	return status
}

// closingMaterialRefusal reports a code a closed holder refuses with: its
// data superseded, its clock off beyond the limit, or the cluster
// unavailable to it (ADR 0109 decision 19).
func closingMaterialRefusal(code string) bool {
	switch code {
	case messages.ErrorClusterDataSuperseded, api.ErrorClusterClockSkew, api.ErrorClusterUnavailable:
		return true
	}
	return false
}
