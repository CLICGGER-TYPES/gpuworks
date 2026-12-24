package rpccontext

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAMarkOnAContextWithoutALedgerDoesNothing(t *testing.T) {
	Mark(context.Background(), CommitSend)
	if LedgerFrom(context.Background()) != nil {
		t.Fatal("a context without a ledger reports one")
	}
	var none *Ledger
	if !none.Empty() || none.Marks(RPCSend) != 0 {
		t.Fatal("a nil ledger is not empty")
	}
}

// derivedKey is a context key of the test's own, for a derived context.
type derivedKey struct{}

func TestMarksAreCountedByKindOnTheRequestsLedger(t *testing.T) {
	ctx, l, end := OpenLedger(context.Background())
	defer end()
	if !l.Empty() {
		t.Fatal("a new ledger is not empty")
	}
	Mark(ctx, CommitSend)
	Mark(context.WithValue(ctx, derivedKey{}, 1), RPCSend) // a derived context carries it
	Mark(ctx, RPCSend)
	if l.Empty() || l.Marks(CommitSend) != 1 || l.Marks(RPCSend) != 2 || l.Marks(CallSend) != 0 {
		t.Fatalf("marks = %d %d %d", l.Marks(CommitSend), l.Marks(RPCSend), l.Marks(CallSend))
	}
	// The ledger and the RPC wait budget travel on the same context.
	budgeted, cancel := WithTimeout(ctx, 0)
	defer cancel()
	if LedgerFrom(budgeted) != l {
		t.Fatal("a call's RPC budget hid the request's ledger")
	}
}

func TestAnInnerRequestKeepsTheOuterLedger(t *testing.T) {
	outer, l, end := OpenLedger(context.Background())
	defer end()
	inner, same, innerEnd := OpenLedger(outer)
	defer innerEnd()
	if same != l {
		t.Fatal("an inner request opened a ledger of its own: what it sends would not count for the outer one")
	}
	Mark(inner, CallSend)
	if l.Marks(CallSend) != 1 {
		t.Fatal("the inner request's send is missing from the outer ledger")
	}
}

func TestTheObserverSeesHandlersAndEverySend(t *testing.T) {
	var opened, closed int
	var sent []Send
	var withLedger int
	stop := ObserveLedgers(LedgerObserver{
		Opened: func(*Ledger) { opened++ },
		Closed: func(*Ledger) { closed++ },
		Sent: func(ctx context.Context, s Send) {
			sent = append(sent, s)
			if LedgerFrom(ctx) != nil {
				withLedger++
			}
		},
	})
	ctx, l, end := OpenLedger(context.Background())
	Sending(ctx, RPCSend)
	Sent(context.Background(), CommitSend)
	end()
	stop()
	Sending(ctx, CallSend) // after stop: not observed
	if opened != 1 || closed != 1 || len(sent) != 2 || sent[0] != RPCSend || sent[1] != CommitSend || withLedger != 1 {
		t.Fatalf("opened=%d closed=%d sent=%v withLedger=%d", opened, closed, sent, withLedger)
	}
	if l.Marks(RPCSend) != 1 || l.Marks(CommitSend) != 0 || l.Marks(CallSend) != 1 {
		t.Fatal("Sent marked, or Sending did not")
	}
}

func TestAnOutboundRequestIsMarkedBeforeItIsSentUnlessItIsARead(t *testing.T) {
	var marksAtSend []int64
	var ledger *Ledger
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer server.Close()
	// A client that marks as the outbound clients do: MarkRequest, then send.
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		MarkRequest(req)
		marksAtSend = append(marksAtSend, ledger.Marks(CallSend))
		return http.DefaultTransport.RoundTrip(req)
	})}
	ctx, l, end := OpenLedger(context.Background())
	defer end()
	ledger = l
	for _, method := range []string{"", http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		req, _ := http.NewRequestWithContext(ctx, method, server.URL, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	want := []int64{0, 0, 0, 0, 1, 2, 3, 4}
	if len(marksAtSend) != len(want) {
		t.Fatalf("marks at each send = %v, want %v", marksAtSend, want)
	}
	for i := range want {
		if marksAtSend[i] != want[i] {
			t.Fatalf("marks at each send = %v, want %v", marksAtSend, want)
		}
	}
	MarkRequest(nil) // no request, no mark
	if l.Marks(CallSend) != 4 {
		t.Fatal("a nil request was marked")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestOutcomeTracksMarksWithoutOpeningALedger(t *testing.T) {
	var nilOutcome *Outcome
	if nilOutcome.Unknown() || OutcomeFrom(context.Background()) != nil {
		t.Fatal("nil or unattached outcome reported unknown")
	}
	MarkOutcomeUnknown(context.Background())

	ctx, outcome := WithOutcome(context.Background())
	if LedgerFrom(ctx) != nil {
		t.Fatal("WithOutcome opened a Ledger before the route handler began")
	}
	if outcome.Unknown() {
		t.Fatal("fresh outcome reported unknown")
	}
	innerCtx, same := WithOutcome(ctx)
	if same != outcome {
		t.Fatal("nested WithOutcome replaced the outer outcome")
	}
	// Read requests leave Outcome clean; non-read requests mark it.
	for _, method := range []string{"", http.MethodGet, http.MethodHead, http.MethodOptions} {
		req, _ := http.NewRequestWithContext(innerCtx, method, "http://example.invalid", nil)
		MarkRequest(req)
	}
	if outcome.Unknown() {
		t.Fatal("read HTTP methods marked the outcome unknown")
	}

	for _, kind := range []Send{CommitSend, RPCSend, CallSend} {
		c, o := WithOutcome(context.Background())
		Mark(c, kind)
		if !o.Unknown() {
			t.Fatalf("Mark(%s) did not mark Outcome unknown", kind)
		}
	}

	req, _ := http.NewRequestWithContext(innerCtx, http.MethodPost, "http://example.invalid", nil)
	MarkRequest(req)
	if !outcome.Unknown() {
		t.Fatal("POST MarkRequest did not mark Outcome unknown")
	}

	c2, o2 := WithOutcome(context.Background())
	MarkOutcomeUnknown(c2)
	if !o2.Unknown() {
		t.Fatal("MarkOutcomeUnknown did not mark Outcome unknown")
	}
}

func TestWithoutWriteLedgerDetachesLedgerAndOutcomeWhileKeepingCancellation(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx, outcome := WithOutcome(parent)
	ctx, ledger, end := OpenLedger(ctx)
	defer end()

	detached := WithoutWriteLedger(ctx)
	if LedgerFrom(detached) != nil || OutcomeFrom(detached) != nil {
		t.Fatal("WithoutWriteLedger still exposes ledger or outcome")
	}
	Mark(detached, CommitSend)
	if !ledger.Empty() || outcome.Unknown() {
		t.Fatal("Mark on detached context tainted parent ledger or outcome")
	}
	cancel()
	if detached.Err() == nil {
		t.Fatal("WithoutWriteLedger did not inherit parent cancellation")
	}
}

// The observer hears of every request an outbound client sends, a read
// included, for the routes that may send none.
func TestTheObserverHearsOfReadsToo(t *testing.T) {
	var asked []string
	var sent int
	stop := ObserveLedgers(LedgerObserver{
		Requested: func(req *http.Request) { asked = append(asked, req.Method) },
		Sent:      func(context.Context, Send) { sent++ },
	})
	defer stop()
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
		MarkRequest(httptest.NewRequest(method, "/", nil))
	}
	MarkRequest(nil)
	if strings.Join(asked, " ") != "GET HEAD POST" || sent != 1 {
		t.Fatalf("asked = %v, sent = %d; want all three, and one send", asked, sent)
	}
}
