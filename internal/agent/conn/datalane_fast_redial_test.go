package conn

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

func TestDropFastRetryableClassification(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"bare 502", &connectionFailure{cause: &dataLaneDialError{status: http.StatusBadGateway, err: errors.New("502")}}, true},
		{"bare 503", &connectionFailure{cause: &dataLaneDialError{status: http.StatusServiceUnavailable, err: errors.New("503")}}, true},
		{"bare 504", &connectionFailure{cause: &dataLaneDialError{status: http.StatusGatewayTimeout, err: errors.New("504")}}, true},
		{"retry later 503", &connectionFailure{cause: &dataLaneDialError{status: http.StatusServiceUnavailable, err: &RetryLaterError{Status: 503, After: 2 * time.Second, err: errors.New("503")}}}, true},
		{"retry later 429", &connectionFailure{cause: &dataLaneDialError{status: http.StatusTooManyRequests, err: &RetryLaterError{Status: 429, After: 3 * time.Second, err: errors.New("429")}}}, false},
		{"transport error", &connectionFailure{reason: "transport", cause: errors.New("connection refused")}, true},
		{"bare 500", &connectionFailure{cause: &dataLaneDialError{status: http.StatusInternalServerError, err: errors.New("500")}}, false},
		{"answered 401", &connectionFailure{cause: &dataLaneDialError{status: http.StatusUnauthorized, err: &AnsweredRefusalError{Status: 401, err: errors.New("401")}}}, false},
		{"persistent refusal", &connectionFailure{cause: &dataLaneDialError{status: http.StatusServiceUnavailable, err: &AnsweredRefusalError{Status: 503, Refusal: proto.RefusalMemberRevoked, err: errors.New("revoked")}}}, false},
		{"reject bad_token", &connectionFailure{cause: &RejectError{Reason: proto.RejectBadToken}}, false},
		{"reject stale_session", &connectionFailure{cause: &RejectError{Reason: proto.RejectStaleSession}}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := dropFastRetryable(tc.err); got != tc.want {
				t.Fatalf("dropFastRetryable(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
	// A 429 with Retry-After must honor Retry-After even inside the drop fast
	// window rather than retrying every [500ms, 1000ms).
	rateLimited := &connectionFailure{cause: &dataLaneDialError{status: http.StatusTooManyRequests, err: &RetryLaterError{Status: 429, After: 3 * time.Second, err: errors.New("429")}}}
	if d, attempt := dataLaneRedialDelayWithDrop(rateLimited, 2, false, true); d < 3*time.Second || d > 4500*time.Millisecond || attempt != 0 {
		t.Fatalf("429 in drop window = (%v, attempt %d), want Retry-After in [3s, 4.5s] and attempt 0", d, attempt)
	}
}

// When a previously-serving data lane drops without a retire notice (e.g. a
// killed leader during election), the first redial is immediate and transient
// election failures (502, transport cut, bare 503, Retry-After 503) retry at
// the bounded fast cadence ([500ms, 1000ms)) for dropFastRetryWindow without
// escalating backoff, then fall back to normal exponential backoff past the
// window (GWKS-937).
func TestDataLane_FastRedialAfterUnretiredDropThenBackoff(t *testing.T) {
	s := &laneTestServer{sessionID: "sess-1"}
	var mu sync.Mutex
	var answers []func(http.ResponseWriter)
	next := 0
	s.refuseData = func(w http.ResponseWriter) bool {
		mu.Lock()
		defer mu.Unlock()
		if next >= len(answers) {
			return false
		}
		fn := answers[next]
		next++
		fn(w)
		return true
	}

	var clockMu sync.Mutex
	now := time.Now()
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	rec := &redialRecorder{}
	c, stop := runAgainstWith(t, s, true, func(c *Conn) {
		c.redialNow = nowFn
		c.redialWait = func(ctx context.Context, d time.Duration) bool {
			ok := rec.wait(ctx, d)
			advance(d)
			return ok
		}
	})
	defer func() { _ = stop() }()

	// Wait for the initial serving data lane to attach.
	waitDataLane(t, c, true)
	first := waitServerLane(t, s, nil)

	// Queue failures simulating election: 502, transport cut, bare 503,
	// Retry-After 503 (inside dropFastRetryWindow), then advance past the
	// window and queue two more bare 502s to verify exponential backoff resumes
	// cleanly from attempt 1 and 2 before the new leader accepts.
	badGateway := func(w http.ResponseWriter) { http.Error(w, "bad gateway", http.StatusBadGateway) }
	bare503 := func(w http.ResponseWriter) { http.Error(w, "unavailable", http.StatusServiceUnavailable) }
	retryAfter503 := func(w http.ResponseWriter) { closedMemberAnswer(w, "no_known_leader", "2") }
	pastWindow502 := func(w http.ResponseWriter) {
		advance(dropFastRetryWindow + time.Second)
		http.Error(w, "still down", http.StatusBadGateway)
	}
	mu.Lock()
	answers = []func(http.ResponseWriter){
		badGateway,
		cutConnection,
		bare503,
		retryAfter503,
		pastWindow502,
		badGateway,
	}
	mu.Unlock()

	// Kill the serving data lane without sending lane.retire.
	_ = first.Close()

	// Wait for the replacement data lane to attach after all 6 queued failures.
	second := waitServerLane(t, s, first)
	if second.IsClosed() {
		t.Fatal("replacement data lane closed")
	}

	waits := rec.recorded()
	// Expected waits:
	//   [0]: 0 (immediate first redial after unretired drop)
	//   [1..4]: 4 fast retries in [dropFastRetryBase, dropFastRetryBase+dropFastRetryJitter)
	//   [5]: backoff attempt 1 in [0.5s, 1s] (past dropFastRetryWindow)
	//   [6]: backoff attempt 2 in [1s, 2s]
	if len(waits) < 7 {
		t.Fatalf("recorded %d waits (%v), want at least 7", len(waits), waits)
	}
	if waits[0] != 0 {
		t.Fatalf("wait[0] after unretired drop = %v, want 0 (immediate)", waits[0])
	}
	for i := 1; i <= 4; i++ {
		if waits[i] < dropFastRetryBase || waits[i] >= dropFastRetryBase+dropFastRetryJitter {
			t.Fatalf("fast-window wait[%d] = %v, want in [%v, %v); all: %v",
				i, waits[i], dropFastRetryBase, dropFastRetryBase+dropFastRetryJitter, waits)
		}
	}
	if waits[5] < 500*time.Millisecond || waits[5] > time.Second {
		t.Fatalf("post-window backoff attempt 1 wait[5] = %v, want in [500ms, 1s]; all: %v", waits[5], waits)
	}
	if waits[6] < time.Second || waits[6] > 2*time.Second {
		t.Fatalf("post-window backoff attempt 2 wait[6] = %v, want in [1s, 2s]; all: %v", waits[6], waits)
	}
}

// Dropping a serving data lane without a retire notice must NOT suppress
// ADR 0110 decision 10.9: if the redial receives stale_session, the agent
// still ends its ctrl connection immediately so it re-registers on the new
// leader.
func TestDataLane_UnretiredDropStillEndsCtrlOnStaleSession(t *testing.T) {
	s := &laneTestServer{sessionID: "sess-1"}
	srv := httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(srv.Close)

	c := New(Credentials{ServerURL: srv.URL, NodeUUID: "node-1", NodeToken: "secret", DataLane: true}, nil, nil, capabilityProber{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()

	waitDataLane(t, c, true)
	first := waitServerLane(t, s, nil)

	s.mu.Lock()
	s.dataReject = proto.RejectStaleSession
	s.mu.Unlock()
	_ = first.Close()

	select {
	case err := <-done:
		if !errors.Is(err, errServerEndedSession) {
			t.Fatalf("Run ended with %v, want errServerEndedSession", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ctrl connection did not end promptly on stale_session after unretired drop")
	}
}

// While a connection's data lane is sleeping in backoff, ending that ctrl
// connection cancels the backoff wait immediately and a new connection
// registered with a new session_id dials and attaches its data lane at once.
func TestDataLane_NewCtrlSessionCancelsBackoffAndAttachesImmediately(t *testing.T) {
	s1 := &laneTestServer{sessionID: "sess-old", dataStatus: http.StatusInternalServerError}
	waiting := make(chan struct{}, 1)
	cancelled := make(chan struct{}, 1)
	_, stop1 := runAgainstWith(t, s1, true, func(c *Conn) {
		c.redialWait = func(ctx context.Context, d time.Duration) bool {
			select {
			case waiting <- struct{}{}:
			default:
			}
			<-ctx.Done()
			select {
			case cancelled <- struct{}{}:
			default:
			}
			return false
		}
	})
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("old data lane never entered backoff wait")
	}
	if err := stop1(); err != nil {
		t.Fatalf("stop old conn: %v", err)
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("ending old ctrl session did not cancel data-lane backoff immediately")
	}

	s2 := &laneTestServer{sessionID: "sess-new"}
	started := time.Now()
	c2, stop2 := runAgainst(t, s2, true)
	defer func() { _ = stop2() }()
	waitDataLane(t, c2, true)
	if took := time.Since(started); took > 2*time.Second {
		t.Fatalf("new ctrl session took %v to attach data lane, want immediate", took)
	}
	hellos := waitHellos(s2, 1, 2*time.Second)
	if len(hellos) < 1 || hellos[0].SessionID != "sess-new" {
		t.Fatalf("new data lane hellos = %+v, want sess-new", hellos)
	}
}
