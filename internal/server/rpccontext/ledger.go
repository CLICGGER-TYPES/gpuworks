package rpccontext

import (
	"context"
	"net/http"
	"sync/atomic"
)

// The write ledger is a request's record of what it has sent that may
// change something: a COMMIT to the database, a node RPC that is not
// read-only, an outbound call that is not a read (ADR 0147 decision 3 B).
//
// It is opened where a route's handler begins and travels on the request's
// context, beside the call's RPC wait budget. The places that send mark it
// first and send after, so a send that raced a refusal is never taken for
// one that was not made. A mark on a context without a ledger does nothing:
// a background worker has no client to answer.
//
// The ledger answers one question when a refusal reaches the API's error
// writer: may the answer still say that nothing ran? It knows nothing of
// routes, codes or how a refusal is written.

// Send is a kind of send that may change something.
type Send uint8

const (
	// CommitSend is a COMMIT sent to the database, or a write that commits
	// on its own.
	CommitSend Send = iota
	// RPCSend is a node RPC that is not registered read-only.
	RPCSend
	// CallSend is an outbound call that is not a read: a cloud provider's
	// API, other HTTP sent for the request, a plugin route whose effect is
	// not read.
	CallSend

	sendKinds
)

func (s Send) String() string {
	switch s {
	case CommitSend:
		return "commit"
	case RPCSend:
		return "rpc"
	case CallSend:
		return "call"
	}
	return "unknown"
}

// Ledger is one request's marks.
type Ledger struct {
	marks [sendKinds]atomic.Int64
}

type ledgerKey struct{}

// Outcome tracks, for a request that a drain may cut before its response
// begins, whether the request may already have changed something: a marked
// send (COMMIT, mutating node RPC or mutating outbound call), entry into a
// route whose writes are not proven to reach the ledger, or a forwarded
// request already handed to the leader (ADR 0147 decision 2).
//
// Unlike Ledger — which opens only where a route's handler begins, after
// authentication and session checks — an Outcome is attached at the drain
// boundary before any handler runs, and never makes LedgerFrom non-nil.
type Outcome struct {
	unknown atomic.Bool
}

type outcomeKey struct{}

// WithOutcome attaches a fresh Outcome to ctx and returns both. A context
// that already carries one keeps it, so an inner call shares the outer
// request's outcome.
func WithOutcome(ctx context.Context) (context.Context, *Outcome) {
	if o := OutcomeFrom(ctx); o != nil {
		return ctx, o
	}
	o := &Outcome{}
	return context.WithValue(ctx, outcomeKey{}, o), o
}

// OutcomeFrom is the Outcome ctx carries, or nil.
func OutcomeFrom(ctx context.Context) *Outcome {
	if ctx == nil {
		return nil
	}
	o, _ := ctx.Value(outcomeKey{}).(*Outcome)
	return o
}

// MarkOutcomeUnknown records on ctx's Outcome that the request may already
// have changed something, so cutting it must answer CLUSTER_WRITE_OUTCOME_UNKNOWN
// rather than a retryable refusal. Without an Outcome it does nothing.
func MarkOutcomeUnknown(ctx context.Context) {
	if o := OutcomeFrom(ctx); o != nil {
		o.unknown.Store(true)
	}
}

// Unknown reports whether the request may already have changed something.
func (o *Outcome) Unknown() bool {
	return o != nil && o.unknown.Load()
}

// OpenLedger puts a ledger on ctx for the handler that begins now and
// returns the function that ends it. A context that already carries one (a
// request the server makes to itself while serving another) keeps it: what
// the inner request sends was sent for the outer one too.
func OpenLedger(ctx context.Context) (context.Context, *Ledger, func()) {
	if l := LedgerFrom(ctx); l != nil {
		return ctx, l, func() {}
	}
	l := &Ledger{}
	if o := ledgerObserver.Load(); o != nil && o.Opened != nil {
		o.Opened(l)
	}
	return context.WithValue(ctx, ledgerKey{}, l), l, func() {
		if o := ledgerObserver.Load(); o != nil && o.Closed != nil {
			o.Closed(l)
		}
	}
}

// LedgerFrom is the ledger ctx carries, or nil.
func LedgerFrom(ctx context.Context) *Ledger {
	if ctx == nil {
		return nil
	}
	l, _ := ctx.Value(ledgerKey{}).(*Ledger)
	return l
}

// WithoutWriteLedger returns ctx without any inherited Ledger or Outcome so
// best-effort housekeeping writes (such as platform token last_used_at or
// management session renewal) do not taint a read request's write ledger or
// outcome while still inheriting ctx's cancellation and deadline.
func WithoutWriteLedger(ctx context.Context) context.Context {
	if ctx == nil {
		return nil
	}
	return context.WithValue(context.WithValue(ctx, ledgerKey{}, (*Ledger)(nil)), outcomeKey{}, (*Outcome)(nil))
}

// Mark records on ctx's ledger that s is about to be sent, and marks any
// request Outcome on ctx as unknown. It is called before the send, never
// after: a mark without its send is a conservative answer, a send without
// its mark is a wrong one. Without a ledger or outcome it does nothing.
func Mark(ctx context.Context, s Send) {
	if s >= sendKinds {
		return
	}
	if l := LedgerFrom(ctx); l != nil {
		l.marks[s].Add(1)
	}
	MarkOutcomeUnknown(ctx)
}

// Empty reports whether nothing that may change something was marked.
func (l *Ledger) Empty() bool {
	if l == nil {
		return true
	}
	for i := range l.marks {
		if l.marks[i].Load() != 0 {
			return false
		}
	}
	return true
}

// Marks is how many sends of kind s were marked.
func (l *Ledger) Marks(s Send) int64 {
	if l == nil || s >= sendKinds {
		return 0
	}
	return l.marks[s].Load()
}

// Sending is what a sender that both marks and is counted calls before it
// sends: Mark, then Sent.
func Sending(ctx context.Context, s Send) {
	Mark(ctx, s)
	Sent(ctx, s)
}

// Sent tells the ledger observer that s is being sent on ctx, whether or
// not ctx carries a ledger. It marks nothing.
func Sent(ctx context.Context, s Send) {
	if o := ledgerObserver.Load(); o != nil && o.Sent != nil {
		o.Sent(ctx, s)
	}
}

// MarkRequest is what an outbound client calls right before it sends req: a
// request that is not a read is marked and counted (Sending). The ledger
// observer is told of every request (Requested). A read is GET,
// HEAD or OPTIONS: HTTP says they change nothing, and any other method is
// taken to change something, whatever the remote API calls it.
func MarkRequest(req *http.Request) {
	if req == nil {
		return
	}
	if o := ledgerObserver.Load(); o != nil && o.Requested != nil {
		o.Requested(req)
	}
	if ReadMethod(req.Method) {
		return
	}
	Sending(req.Context(), CallSend)
}

// MarkingTransport is Next with MarkRequest called on every request before
// it is sent: for an outbound client whose transport is not the outbound
// policy's (which marks on its own).
type MarkingTransport struct{ Next http.RoundTripper }

func (t MarkingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	MarkRequest(req)
	return t.Next.RoundTrip(req)
}

// ReadMethod reports a method HTTP defines to change nothing. An empty
// method is GET, as net/http sends it.
func ReadMethod(method string) bool {
	switch method {
	case "", http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}

// LedgerObserver is what a route's counting test (ADR 0147 decision 3 B)
// sees: each handler's ledger as it opens and closes, and every send as it
// is made, the context it was made on included, so a send whose context
// does not carry the handler's ledger is caught.
type LedgerObserver struct {
	Opened func(*Ledger)
	Closed func(*Ledger)
	Sent   func(context.Context, Send)
	// Requested sees every outbound request, reads included, for a route that
	// may send none at all.
	Requested func(*http.Request)
}

var ledgerObserver atomic.Pointer[LedgerObserver]

// ObserveLedgers installs o until the returned function is called. One
// observer at a time: a test that observes does not run in parallel with
// another.
func ObserveLedgers(o LedgerObserver) (stop func()) {
	ledgerObserver.Store(&o)
	return func() { ledgerObserver.CompareAndSwap(&o, nil) }
}
