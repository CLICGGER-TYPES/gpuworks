// Package requestdrain bounds how long the requests one serving period
// admitted may still run once it is withdrawn: it stops admitting, lets the
// admitted requests finish within a bound, then cuts what is left and
// answers a request cut before its response began with the owner's refusal.
// It knows nothing of what a request is for; the owner says which requests
// are sessions and how a refused one is answered (ADR 0109 decision 9).
package requestdrain

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// Set is the set of requests one serving period admitted. A withdraw
// stops admitting first; then Drain lets the admitted requests run for a
// bounded time and cuts what is left. A request cut before it wrote its
// response header is answered with the owner's refusal, not with whatever
// its handler makes of the cancellation (a proxy's bare 502).
type Set struct {
	cut        context.Context
	cutNow     context.CancelFunc
	session    func(*http.Request) bool
	refuse     func(http.ResponseWriter, *http.Request)
	prepareCut func(*http.Request) (*http.Request, func(http.ResponseWriter, *http.Request))

	mu       sync.Mutex
	busy     int
	draining bool
	idleDone bool
	idle     chan struct{}
}

// New is an empty set that admits requests until it drains. session names
// the requests that hold a connection for a session rather than finish on
// their own: they neither hold the drain open nor get an answer once cut.
// refuse answers a request the set does not take, or cuts before its
// response began; it writes a complete response. Either may be nil: then
// no request is a session, and a refusal is a bare 503.
func New(session func(*http.Request) bool, refuse func(http.ResponseWriter, *http.Request)) *Set {
	if refuse == nil {
		refuse = func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		}
	}
	cut, cutNow := context.WithCancel(context.Background())
	return &Set{cut: cut, cutNow: cutNow, session: session, refuse: refuse, idle: make(chan struct{})}
}

// OnCut installs a per-request hook for admitted requests that the drain later
// cuts before their response begins. prepare runs once an admitted request
// enters the set (never for a request refused at admission) and returns the
// request passed to next together with the answer function to call if the
// drain cuts it; a nil answer function falls back to refuse. Call before
// serving requests. Returns q.
func (q *Set) OnCut(prepare func(*http.Request) (*http.Request, func(http.ResponseWriter, *http.Request))) *Set {
	q.prepareCut = prepare
	return q
}

// Drain stops admitting and waits until every admitted request has ended
// or bound has passed, whichever is first, then cuts the requests that are
// left, sessions included. A bound of zero or less cuts at once. It
// returns at once; Done reports the cut. Only the first call counts.
func (q *Set) Drain(bound time.Duration) {
	q.mu.Lock()
	if q.draining {
		q.mu.Unlock()
		return
	}
	q.draining = true
	if q.busy == 0 {
		q.closeIdleLocked()
	}
	q.mu.Unlock()
	if bound <= 0 {
		q.cutNow()
		return
	}
	go func() {
		timer := time.NewTimer(bound)
		defer timer.Stop()
		select {
		case <-q.idle:
		case <-timer.C:
		case <-q.cut.Done():
		}
		q.cutNow()
	}()
}

// closeIdleLocked announces that no admitted request is left. Caller holds mu.
func (q *Set) closeIdleLocked() {
	if !q.idleDone {
		q.idleDone = true
		close(q.idle)
	}
}

// Done is closed once the remaining requests were cut.
func (q *Set) Done() <-chan struct{} { return q.cut.Done() }

// Idle is closed once the set drains and no admitted request is left.
func (q *Set) Idle() <-chan struct{} { return q.idle }

// Cut ends every request now, as a drain whose bound ran out does.
func (q *Set) Cut() { q.cutNow() }

// enter admits one request. It reports false once the set
// drains: nothing new joins what the drain waits for.
func (q *Set) enter() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.draining {
		return false
	}
	q.busy++
	return true
}

func (q *Set) leave() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.busy--
	if q.busy == 0 && q.draining {
		q.closeIdleLocked()
	}
}

// Handler binds each request to the set: it ends when the set cuts it.
// Listeners that outlive the serving period need this, or a long-lived
// response would keep a withdrawn period from ever draining.
func (q *Set) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q.Serve(w, r, next)
	})
}

// Serve runs one request through the set as Handler does, for a caller
// that dispatches to the set itself.
func (q *Set) Serve(w http.ResponseWriter, r *http.Request, next http.Handler) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if q.session != nil && q.session(r) {
		// A session holds its connection until the set ends it;
		// it neither holds the drain open nor gets an answer once cut
		// (its connection may have been taken over).
		stop := context.AfterFunc(q.cut, cancel)
		defer stop()
		next.ServeHTTP(w, r.WithContext(ctx))
		return
	}
	if !q.enter() {
		q.refuse(w, r)
		return
	}
	defer q.leave()
	served := r.WithContext(ctx)
	answerCut := q.refuse
	if q.prepareCut != nil {
		var cutFn func(http.ResponseWriter, *http.Request)
		served, cutFn = q.prepareCut(served)
		if cutFn != nil {
			answerCut = cutFn
		}
	}
	out := &response{inner: w, before: w.Header().Clone()}
	stop := context.AfterFunc(q.cut, func() {
		out.markCut()
		cancel()
	})
	defer stop()
	next.ServeHTTP(out, served)
	// The handler has returned: a cut from now on leaves its answer alone.
	out.passes()
	out.finish(func(w http.ResponseWriter) { answerCut(w, served) })
}

// response passes a request's response through until the
// set cuts it. Once cut, a response whose header was not written yet
// is replaced by the refusal: what the handler writes after the cut (its
// reading of the cancellation) is dropped, and the refusal is written when
// the handler returns. A response already started can only end.
type response struct {
	inner http.ResponseWriter
	// before is the inner writer's headers when the request came in: a
	// refusal drops what the handler set and keeps what came before it.
	before http.Header

	mu      sync.Mutex
	started bool
	cut     bool
}

func (o *response) markCut() {
	o.mu.Lock()
	if !o.started {
		o.cut = true
	}
	o.mu.Unlock()
}

// passes reports whether the handler's output still reaches the client,
// and marks the response started when it does.
func (o *response) passes() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.cut {
		return false
	}
	o.started = true
	return true
}

func (o *response) Header() http.Header {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.cut {
		// Headers set after the cut belong to the dropped answer.
		return http.Header{}
	}
	return o.inner.Header()
}

func (o *response) WriteHeader(status int) {
	if o.passes() {
		o.inner.WriteHeader(status)
	}
}

func (o *response) Write(p []byte) (int, error) {
	if o.passes() {
		return o.inner.Write(p)
	}
	return len(p), nil
}

func (o *response) Flush() {
	if o.passes() {
		if flusher, ok := o.inner.(http.Flusher); ok {
			flusher.Flush()
		}
	}
}

// Unwrap lets http.ResponseController reach the connection, for the
// session upgrade and deadlines.
func (o *response) Unwrap() http.ResponseWriter { return o.inner }

// finish writes the refusal if the request was cut before its response
// began.
func (o *response) finish(refuse func(http.ResponseWriter)) {
	o.mu.Lock()
	cut := o.cut
	o.mu.Unlock()
	if !cut {
		return
	}
	header := o.inner.Header()
	for key := range header {
		if _, ok := o.before[key]; !ok {
			delete(header, key)
		}
	}
	for key, values := range o.before {
		header[key] = values
	}
	refuse(o.inner)
}

// ServeIn serves a request within the set admitted returns, so it counts
// toward that set's drain and is refused once the drain starts. admitted is
// nil, or returns nil, when no set is open; next then serves it as it is.
func ServeIn(admitted func() *Set, w http.ResponseWriter, r *http.Request, next http.Handler) {
	if admitted != nil {
		if q := admitted(); q != nil {
			q.Serve(w, r, next)
			return
		}
	}
	next.ServeHTTP(w, r)
}
