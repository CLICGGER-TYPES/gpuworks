//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"

	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// errForwardLeaderChanged is returned from ModifyResponse when the member
// observed a new database leader just as a refusal or side-effect-free
// response arrived, so ErrorHandler answers a retryable 503 instead of
// forwarding a response whose context was already canceled.
var errForwardLeaderChanged = errors.New("database leader changed while forwarding request")

// errForwardOutcomeUnknown is returned from ModifyResponse when a non-refusal
// response for a potentially mutating request arrived after its context was
// already canceled by a leader change (ADR 0147 decision 2).
var errForwardOutcomeUnknown = errors.New("database leader changed after forwarded mutation may have run")

type pendingForwardSlotKey struct{}
type pendingForwardKey struct{}

// pendingForwardSlot is installed on a forwarded request's context by
// memberForward.wrap so that Rewrite can attach a cancellable child context
// whose cleanup always runs when ReverseProxy.ServeHTTP returns.
type pendingForwardSlot struct {
	mu sync.Mutex
	pf *pendingForward
}

// pendingForward tracks one forwarded request that is still awaiting response
// headers from member. Once response headers arrive (ModifyResponse), it is
// removed from pendingForwards so already-streaming responses and upgraded
// connections (such as retiring agent data lanes, ADR 0096) are never
// interrupted by a later leader change.
type pendingForward struct {
	member     uint64
	parentCtx  context.Context
	cancel     context.CancelFunc
	gotConn    atomic.Bool
	superseded atomic.Bool
}

// pendingForwards holds forwarded requests currently awaiting response headers,
// grouped by the target member they were sent to.
type pendingForwards struct {
	mu       sync.Mutex
	byMember map[uint64]map[*pendingForward]struct{}
}

func (p *pendingForwards) add(pf *pendingForward) {
	p.mu.Lock()
	if p.byMember == nil {
		p.byMember = map[uint64]map[*pendingForward]struct{}{}
	}
	set := p.byMember[pf.member]
	if set == nil {
		set = map[*pendingForward]struct{}{}
		p.byMember[pf.member] = set
	}
	set[pf] = struct{}{}
	p.mu.Unlock()
}

// remove deletes pf from the pending set and reports whether it was still
// present (i.e. not already superseded by a leader change).
func (p *pendingForwards) remove(pf *pendingForward) bool {
	p.mu.Lock()
	set := p.byMember[pf.member]
	_, ok := set[pf]
	if ok {
		delete(set, pf)
		if len(set) == 0 {
			delete(p.byMember, pf.member)
		}
	}
	p.mu.Unlock()
	return ok
}

// cancelOne removes and cancels a single pending forward that raced with a
// leader change right as it was registered.
func (p *pendingForwards) cancelOne(pf *pendingForward) {
	p.mu.Lock()
	set := p.byMember[pf.member]
	_, ok := set[pf]
	if ok {
		delete(set, pf)
		if len(set) == 0 {
			delete(p.byMember, pf.member)
		}
		pf.superseded.Store(true)
	}
	p.mu.Unlock()
	if ok {
		pf.cancel()
	}
}

// cancelExcept removes and cancels every pending pre-header forward aimed at a
// member other than leader. Called when observeLeaderOnce observes a new
// database leader so requests stuck awaiting headers from a paused or former
// leader fail fast instead of hanging until the client or ingress timeout
// (GWKS-880).
func (p *pendingForwards) cancelExcept(leader uint64) int {
	p.mu.Lock()
	var toCancel []*pendingForward
	for member, set := range p.byMember {
		if member == leader {
			continue
		}
		for pf := range set {
			pf.superseded.Store(true)
			toCancel = append(toCancel, pf)
		}
		delete(p.byMember, member)
	}
	p.mu.Unlock()
	for _, pf := range toCancel {
		pf.cancel()
	}
	return len(toCancel)
}

func (f *memberForward) beginForward(r *http.Request) (*http.Request, func()) {
	r = withAdmittedRefusalEpoch(r, f.refusals)
	slot := &pendingForwardSlot{}
	ctx := context.WithValue(r.Context(), pendingForwardSlotKey{}, slot)
	return r.WithContext(ctx), func() {
		slot.mu.Lock()
		pf := slot.pf
		slot.pf = nil
		slot.mu.Unlock()
		if pf != nil {
			f.pending.remove(pf)
			pf.cancel()
		}
	}
}

func (f *memberForward) trackPendingForward(out *http.Request, member uint64) *http.Request {
	slot, _ := out.Context().Value(pendingForwardSlotKey{}).(*pendingForwardSlot)
	if slot == nil {
		return out
	}
	parentCtx := out.Context()
	rtCtx, cancel := context.WithCancel(parentCtx)
	pf := &pendingForward{member: member, parentCtx: parentCtx, cancel: cancel}
	slot.mu.Lock()
	slot.pf = pf
	slot.mu.Unlock()
	f.pending.add(pf)
	// Close the race window with observeLeaderOnce: because observeLeaderOnce
	// swaps f.observed before calling f.pending.cancelExcept, checking
	// observedLeader after f.pending.add guarantees that any leader change
	// already swapped in is observed here if cancelExcept ran before add.
	if current, known := f.observedLeader(); known && current != member {
		f.pending.cancelOne(pf)
	}
	tracedCtx := httptrace.WithClientTrace(rtCtx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) {
			pf.gotConn.Store(true)
		},
	})
	return out.WithContext(context.WithValue(tracedCtx, pendingForwardKey{}, pf))
}

func pendingForwardOf(ctx context.Context) *pendingForward {
	if ctx == nil {
		return nil
	}
	pf, _ := ctx.Value(pendingForwardKey{}).(*pendingForward)
	return pf
}

// forwardCancelRetryable reports whether a forwarded request canceled after
// obtaining a connection to the former leader (GotConn) is provably free of
// control-plane state mutations and may safely answer a retryable 503 instead
// of 500 CLUSTER_WRITE_OUTCOME_UNKNOWN (ADR 0147 decision 2, GWKS-880):
//   - HTTP read methods (GET, HEAD, OPTIONS), except GET paths that write or
//     do not declare effect (terminal audit, storage settings get-or-create,
//     sign-in ticket/state endpoints, and /api/v1/x/* plugin routes);
//   - stateless POST inference requests on the OpenAI-compatible gateway
//     (/v1/..., /serve/<name>/...) and playground (/api/v1/playground/v1/...),
//     excluding stateful /v1/files, /v1/batches, and /v1/videos routes.
func forwardCancelRetryable(r *http.Request) bool {
	if r == nil {
		return false
	}
	p := r.URL.Path
	if rpccontext.ReadMethod(r.Method) {
		if p == "/api/v1/storages/settings" ||
			p == "/api/v1/auth/complete" ||
			p == "/api/v1/auth/sign-in/start" ||
			strings.HasPrefix(p, "/api/v1/x/") ||
			(strings.HasPrefix(p, "/api/v1/nodes/") && strings.HasSuffix(p, "/terminal")) {
			return false
		}
		return true
	}
	if r.Method != http.MethodPost || !isInferenceRequest(r) {
		return false
	}
	rest := p
	if _, stripped, _, ok := inferenceapi.SplitServePath(r.URL.EscapedPath()); ok {
		rest = stripped
	} else if trimmed, ok := strings.CutPrefix(p, "/api/v1/playground"); ok {
		rest = trimmed
	}
	if strings.HasPrefix(rest, "/v1/files") ||
		strings.HasPrefix(rest, "/v1/batches") ||
		strings.HasPrefix(rest, "/v1/videos") {
		return false
	}
	return true
}

func (f *memberForward) modifyForwardResponse(resp *http.Response) error {
	if pf := pendingForwardOf(resp.Request.Context()); pf != nil {
		if !f.pending.remove(pf) && pf.superseded.Load() && pf.parentCtx.Err() == nil {
			if resp.Header.Get(businessRefusalHeader) != "" || forwardCancelRetryable(resp.Request) {
				return errForwardLeaderChanged
			}
			return errForwardOutcomeUnknown
		}
	}
	return f.relayedAnswer(resp)
}

func (f *memberForward) handleForwardError(member uint64, w http.ResponseWriter, r *http.Request, err error) {
	pf := pendingForwardOf(r.Context())
	if pf != nil {
		f.pending.remove(pf)
	}
	if f.answerRelayedReopening(w, r, err) {
		return
	}
	clientGone := r.Context().Err() != nil
	if pf != nil {
		clientGone = pf.parentCtx.Err() != nil
	}
	if !clientGone && pf != nil && pf.superseded.Load() {
		outcomeUnknown := errors.Is(err, errForwardOutcomeUnknown) ||
			(!errors.Is(err, errForwardLeaderChanged) && pf.gotConn.Load() && !forwardCancelRetryable(r))
		if outcomeUnknown {
			if f.log != nil {
				f.log.InfoContext(pf.parentCtx, "request forward canceled after database leader changed; outcome unknown",
					"member", member, "method", r.Method, "path", r.URL.Path)
			}
			messages.WriteOutcomeUnknown(w, messages.ErrorClusterMemberNotReady)
			return
		}
		if f.log != nil {
			f.log.InfoContext(pf.parentCtx, "request forward canceled after database leader changed",
				"member", member, "method", r.Method, "path", r.URL.Path)
		}
		if f.hold.reopening() {
			answerClusterUpgrade(w, r, f.refusals)
			return
		}
		f.refusePublic(w, r, refusalNotTheLeader)
		return
	}
	if f.log != nil {
		// A client that gave up says nothing about the route.
		level := slog.LevelWarn
		if clientGone && errors.Is(err, context.Canceled) {
			level = slog.LevelInfo
		}
		f.log.Log(r.Context(), level, "request not forwarded to the leader", "member", member, "method", r.Method,
			"path", r.URL.Path, "client_gone", clientGone, "err", err)
	}
	if clientGone {
		// The client went away; that says nothing about the leader.
		answerNotReady(w)
		return
	}
	f.refusePublic(w, r, refusalLeaderUnreachable)
}
