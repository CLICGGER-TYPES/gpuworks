//go:build linux && dqlite

package app

import (
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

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
	var eligibility *materials.Eligibility
	if r.eligibility != nil {
		eligibility = r.eligibility()
	}
	if superseded := eligibility.SupersededBy(); superseded != nil {
		product := superseded.ProductError()
		return messages.Persistent(product.Code(), product.Params(), product.Error())
	}
	if clock := r.closedClock(); clock != nil {
		return messages.Retryable(api.ErrorClusterClockSkew, proto.ConnectRetryAfterSeconds*time.Second,
			map[string]any{"offset_ms": clock.offset.Milliseconds(), "limit_ms": memberClockCloseAfter.Milliseconds()},
			"this member's clock differs from the cluster leader's beyond the limit; the request was not processed")
	}
	if reason := eligibility.ManagementCloseReason(); reason != "" {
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
func (r *memberRuntime) materialHolderClosure() materials.HolderClosure {
	if r == nil {
		return materials.HolderClosure{}
	}
	if r.clusterGeneration != nil && r.clusterGeneration.Err() != nil {
		return materials.HolderClosure{Code: messages.ErrorClusterDataSuperseded}
	}
	if r.eligibility != nil {
		if e := r.eligibility(); e != nil {
			if e.SupersededBy() != nil {
				return materials.HolderClosure{Code: messages.ErrorClusterDataSuperseded}
			}
			if e.MembershipCloseReason() != "" {
				return materials.HolderClosure{Code: api.ErrorClusterUnavailable}
			}
		}
	}
	if r.closedClock() != nil {
		return materials.HolderClosure{Code: api.ErrorClusterClockSkew, NonMembersOnly: true}
	}
	return materials.HolderClosure{}
}
