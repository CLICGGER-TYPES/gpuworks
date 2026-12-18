//go:build linux && dqlite

package app

import (
	"net/http"
	"net/http/httptrace"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/requestdrain"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// generationRequestDrain bounds how long requests a business generation
// admitted may still run once it is withdrawn: the same as the process
// stop's request drain (ADR 0112), whatever the storage tier (ADR 0109
// decision 9, GWKS-801).
const generationRequestDrain = 5 * time.Second

// newGenerationRequests is the request set of one business generation. Its
// sessions are the agent's session and any upgraded connection (a
// terminal); the generation ends them after the drain. A request refused at
// admission, or cut before anything of it may have changed state, is answered
// as a closed member answers: 503 CLUSTER_MEMBER_NOT_READY with refusal code
// generation_changed and Retry-After. A request cut after a write, mutating
// node RPC, mutating outbound call, unclassified write handler or leader
// forward may already have taken effect is answered with non-retryable 500
// CLUSTER_WRITE_OUTCOME_UNKNOWN and no Retry-After or refusal header
// (ADR 0147 decision 2, GWKS-1153).
func newGenerationRequests(refusals *businessRefusals) *requestdrain.Set {
	refuse := func(w http.ResponseWriter, r *http.Request) {
		if refusals != nil {
			refusals.refuse(w, r, refusalGenerationChanged)
			return
		}
		w.Header().Set("Connection", "close")
		messages.WriteRefusal(w, messages.Retryable(messages.ErrorClusterMemberNotReady, proto.ConnectRetryAfterSeconds*time.Second, nil, memberNotReadyText).Because(refusalGenerationChanged))
	}
	return requestdrain.New(sessionRequest, refuse).OnCut(func(r *http.Request) (*http.Request, func(http.ResponseWriter, *http.Request)) {
		ctx, outcome := rpccontext.WithOutcome(r.Context())
		return r.WithContext(ctx), func(w http.ResponseWriter, r *http.Request) {
			if outcome.Unknown() {
				messages.WriteOutcomeUnknown(w, messages.ErrorClusterMemberNotReady)
				return
			}
			refuse(w, r)
		}
	})
}

// traceForwardedOutcome marks the forwarding member's drain outcome as
// unknown once the member-route transport obtains a connection to the leader:
// cutting the request on the forwarding member after that point cannot prove
// the leader did not run it.
func traceForwardedOutcome(req *http.Request) *http.Request {
	parent := req.Context()
	if rpccontext.OutcomeFrom(parent) == nil {
		return req
	}
	ctx := httptrace.WithClientTrace(parent, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) {
			rpccontext.MarkOutcomeUnknown(parent)
		},
	})
	return req.WithContext(ctx)
}

// sessionRequest is a request that holds a connection for a session rather
// than one that finishes on its own.
func sessionRequest(r *http.Request) bool {
	return r.URL.Path == agentConnectPath || r.Header.Get("Upgrade") != ""
}
