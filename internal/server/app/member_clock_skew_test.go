//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
)

// clockSkewedForward is a member that does not lead (leader 2) whose clock
// verdict is closed at 40 s.
func clockSkewedForward(t *testing.T) *memberForward {
	t.Helper()
	f := routedForward(t, 2, closedPort(t))
	f.clock.Store(feedMemberClock(t, nil, 2, repeatOffset(40*time.Second, 3)...))
	return f
}

// assertClockSkewRefusal checks the coded 503 a closed clock verdict answers
// with: refusal code, Retry-After, no-store and the product error body.
func assertClockSkewRefusal(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503 (body %q)", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get(proto.RefusalHeader); got != refusalClockSkew {
		t.Fatalf("refusal %q, want %q", got, refusalClockSkew)
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After %q, want 2", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control %q, want no-store", got)
	}
	var body struct {
		Code   string           `json:"code"`
		Error  string           `json:"error"`
		Params map[string]int64 `json:"params"`
		Retry  *bool            `json:"retry"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	// The refusal's one shape, retryable (ADR 0147 decision 3 A).
	if body.Code != "CLUSTER_CLOCK_SKEW" || body.Error == "" || body.Retry == nil || !*body.Retry {
		t.Fatalf("body %q, want code CLUSTER_CLOCK_SKEW with an error text and retry true", rec.Body.String())
	}
	if body.Params["offset_ms"] != 40000 || body.Params["limit_ms"] != 30000 || len(body.Params) != 2 {
		t.Fatalf("params %v, want offset_ms 40000 and limit_ms 30000", body.Params)
	}
}

// Decision 12: a member whose clock is judged beyond 30 s is not ready and
// refuses business and agent connects with 503 CLUSTER_CLOCK_SKEW; once the
// median is back within 5 s it is ready again.
func TestClockSkewClosesReadinessAndBusinessWithCode(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	f := clockSkewedForward(t)
	handler := f.wrap(ok)
	for _, path := range []string{"/api/v1/readyz", "/api/v1/nodes", agentConnectPath + "?lane=ctrl"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		assertClockSkewRefusal(t, rec)
	}
	// Liveness is not about the clock.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz while the clock is off = %d, want 200", rec.Code)
	}
	if answer := f.clockAnswer(); answer == nil || answer.State != memberClockClosed || answer.OffsetMS != 40000 || answer.Leader != 2 {
		t.Fatalf("clock answer %+v, want closed at 40000 ms against leader 2", answer)
	}

	// Corrected to 10 s: still closed. Within 5 s: ready.
	for range 5 {
		f.noteMemberClock(2, memberClockSample{offset: 10 * time.Second, measured: true})
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(proto.RefusalHeader) != refusalClockSkew {
		t.Fatalf("readyz at 10 s after closing = %d %q, want 503 clock_skew", rec.Code, rec.Header().Get(proto.RefusalHeader))
	}
	for range 3 {
		f.noteMemberClock(2, memberClockSample{offset: 4 * time.Second, measured: true})
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("readyz at 4 s = %d %q, want 200", rec.Code, rec.Header().Get(proto.RefusalHeader))
	}
}

// The leader is the reference: it never refuses for its own clock and
// reports no offset; a verdict left from before it led is dropped.
func TestClockSkewLeaderNeverRefuses(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	f := routedForward(t, 1, "")
	f.clock.Store(feedMemberClock(t, nil, 2, repeatOffset(40*time.Second, 3)...))
	rec := httptest.NewRecorder()
	f.wrap(ok).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("leader readyz = %d %q, want 200", rec.Code, rec.Header().Get(proto.RefusalHeader))
	}
	if answer := f.clockAnswer(); answer != nil {
		t.Fatalf("leader clock answer %+v, want none", answer)
	}
	f.forgetMemberClock()
	if f.clock.Load() != nil {
		t.Fatal("verdict kept after this member leads")
	}
}

// One probe without a sample keeps the verdict against the same leader; a
// probe of another leader drops it.
func TestClockSkewVerdictDroppedWithItsReference(t *testing.T) {
	f := clockSkewedForward(t)
	f.noteMemberClock(2, memberClockSample{})
	if !f.clock.Load().closed() {
		t.Fatal("one unsampled probe of the same leader dropped the verdict")
	}
	f.noteMemberClock(3, memberClockSample{})
	if clock := f.clock.Load(); clock.closed() || clock.level != "" || clock.leader != 3 {
		t.Fatalf("after leader 3 was probed: %+v, want no verdict against leader 3", clock)
	}
}

// The leader's reach answer carries its wall clock in the header and format
// a diagnostics part already uses (RFC 3339 with nanoseconds), on the 204
// and on the 503 not_the_leader alike.
func TestClockSkewReachAnswerCarriesTheClock(t *testing.T) {
	at := time.Unix(1_800_000_123, 456_789_000)
	want := at.UTC().Format(time.RFC3339Nano)
	for _, leader := range []uint64{1, 2} {
		f := routedForward(t, leader, "")
		f.now = func() time.Time { return at }
		r := httptest.NewRequest(http.MethodGet, memberReachPath, nil)
		r = r.WithContext(withMemberCall(r.Context(), memberCallOwn))
		w := httptest.NewRecorder()
		f.serveReach(w, r)
		got := w.Header().Get(enrollment.ClusterDiagnosticsClockHeader)
		if parsed, err := time.Parse(time.RFC3339Nano, got); got != want || err != nil || !parsed.Equal(at) {
			t.Fatalf("leader %d: answer %d with clock %q, want %q", leader, w.Code, got, want)
		}
	}
}

// reachAnswers is a member route on which every reach probe is answered by
// leader's own serveReach, after lag, and without the clock header while
// noClock is set (a leader whose executable predates the measurement). The
// answering member's leader observation is kept fresh, as its observation
// loop would, so slow probes do not turn its answer into not_the_leader.
type reachAnswers struct {
	leader  *memberForward
	lag     atomic.Int64
	noClock atomic.Bool
}

func (a *reachAnswers) RoundTrip(r *http.Request) (*http.Response, error) {
	if lag := time.Duration(a.lag.Load()); lag > 0 {
		select {
		case <-time.After(lag):
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	if observed := a.leader.observed.Load(); observed != nil {
		a.leader.observed.Store(&memberLeaderObservation{leader: observed.leader, at: time.Now()})
	}
	rec := httptest.NewRecorder()
	a.leader.serveReach(rec, r.WithContext(withMemberCall(r.Context(), memberCallOwn)))
	response := rec.Result()
	if a.noClock.Load() {
		response.Header.Del(enrollment.ClusterDiagnosticsClockHeader)
	}
	response.Request = r
	return response, nil
}

// Decision 12, staleness: a closed verdict whose leader stays the same but
// is no longer measured is forgotten on the third probe in a row without a
// sample, and the member serves again with a warning. Both ways the route
// still carries while no sample comes back: a round trip between the 1 s
// sample gate and the probe timeout (2 s × tier), and a leader that answers
// without its clock. The route verdict stays up throughout.
func TestClockSkewVerdictForgottenWhenNoLongerMeasured(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	for _, tc := range []struct {
		name string
		cut  func(*reachAnswers)
	}{
		{"round trip over the sample gate", func(a *reachAnswers) { a.lag.Store(int64(memberClockMaxRoundTrip + 100*time.Millisecond)) }},
		{"leader answers without its clock", func(a *reachAnswers) { a.noClock.Store(true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leader := routedForward(t, 2, "")
			leader.id = 2
			answers := &reachAnswers{leader: leader}
			var logs bytes.Buffer
			f := routedForward(t, 2, "leader.invalid:1")
			f.log = slog.New(slog.NewTextHandler(&logs, nil))
			f.proxies[2] = &httputil.ReverseProxy{Transport: answers}
			f.now = func() time.Time { return time.Now().Add(40 * time.Second) }
			handler := f.wrap(ok)
			readyz := func() (int, string) {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil))
				return rec.Code, rec.Header().Get(proto.RefusalHeader)
			}
			ctx := context.Background()
			for range 3 {
				f.probeLeaderOnce(ctx, 2)
			}
			if code, refusal := readyz(); code != http.StatusServiceUnavailable || refusal != refusalClockSkew {
				t.Fatalf("readyz after three samples 40 s fast = %d %q, want 503 clock_skew", code, refusal)
			}

			tc.cut(answers)
			for i := 1; i <= 2; i++ {
				f.probeLeaderOnce(ctx, 2)
				if code, refusal := readyz(); code != http.StatusServiceUnavailable || refusal != refusalClockSkew {
					t.Fatalf("readyz after %d probes without a sample = %d %q, want 503 clock_skew (fewer than 3 probes in a row without a sample)", i, code, refusal)
				}
			}
			f.probeLeaderOnce(ctx, 2)
			if code, refusal := readyz(); code != http.StatusOK {
				t.Fatalf("readyz after 3 probes without a sample = %d %q, want 200: a skew no longer measured does not refuse (verdict %+v)", code, refusal, f.clock.Load())
			}
			if answer := f.clockAnswer(); answer != nil {
				t.Fatalf("clock answer %+v after the verdict was forgotten, want none", answer)
			}
			if f.leaderUnreachable(2) {
				t.Fatal("the route was judged down; these probes reached the leader")
			}
			if got := strings.Count(logs.String(), "can no longer be measured"); got != 1 {
				t.Fatalf("%d warnings about the lost measurement, want 1:\n%s", got, logs.String())
			}
		})
	}
}

// Decision 12's forget threshold through the probe: a leader whose clock
// header comes and goes on every other answer, 111 s behind this member,
// closes readiness once and keeps it closed. Making a verdict takes 3
// samples of the last 5 probes, forgetting it 3 probes in a row without one,
// so the count moving between 2 and 3 does not flap readyz or the log.
func TestClockSkewVerdictHoldsWhileSamplesComeAndGo(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	leader := routedForward(t, 2, "")
	leader.id = 2
	answers := &reachAnswers{leader: leader}
	var logs bytes.Buffer
	f := routedForward(t, 2, "leader.invalid:1")
	f.log = slog.New(slog.NewTextHandler(&logs, nil))
	f.proxies[2] = &httputil.ReverseProxy{Transport: answers}
	f.now = func() time.Time { return time.Now().Add(111 * time.Second) }
	handler := f.wrap(ok)
	var codes []int
	for i := range 12 {
		answers.noClock.Store(i%2 == 1)
		f.probeLeaderOnce(context.Background(), 2)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil))
		codes = append(codes, rec.Code)
	}
	for i, code := range codes[4:] {
		if code != http.StatusServiceUnavailable {
			t.Fatalf("readyz after probe %d = %d, want 503 clock_skew from the 5th probe on (codes %v)", i+5, code, codes)
		}
	}
	if got := strings.Count(logs.String(), "beyond the limit"); got != 1 {
		t.Fatalf("%d lines closing for the clock, want 1:\n%s", got, logs.String())
	}
	if strings.Contains(logs.String(), "can no longer be measured") {
		t.Fatalf("the verdict was forgotten while every other probe measured it:\n%s", logs.String())
	}
}

// A probe answered 503 not_the_leader came from a member that does not
// lead: its clock is no reference. It neither makes a verdict against the
// leader this member observes nor ages one: the window is left as it was.
func TestClockSkewIgnoresAnAnswerFromAMemberThatDoesNotLead(t *testing.T) {
	answering := routedForward(t, 3, "")
	answering.id = 2 // member 2 answers, but it observes member 3 leading
	answers := &reachAnswers{leader: answering}
	f := routedForward(t, 2, "leader.invalid:1")
	f.proxies[2] = &httputil.ReverseProxy{Transport: answers}
	f.now = func() time.Time { return time.Now().Add(40 * time.Second) }
	ctx := context.Background()
	for range 4 {
		f.probeLeaderOnce(ctx, 2)
	}
	if got := f.clock.Load(); got != nil {
		t.Fatalf("answers that member 2 does not lead made a verdict against it: %+v", got)
	}

	before := feedMemberClock(t, nil, 2, repeatOffset(40*time.Second, 3)...)
	f.clock.Store(before)
	for range 4 {
		f.probeLeaderOnce(ctx, 2)
	}
	if got := f.clock.Load(); got != before {
		t.Fatalf("answers that member 2 does not lead changed the verdict from %+v to %+v", before, got)
	}
}

// Through the real member route: a follower whose verdict is closed forgets
// it when it becomes the leader (it is the reference then), and when the
// first leader leads again the verdict starts from nothing: open until three
// new samples close it again.
func TestClockSkewVerdictStartsAgainAfterTheMemberLed(t *testing.T) {
	c := newForwardClusterWith(t, func(m *forwardMember) {
		if m.id == 2 {
			m.forward.now = func() time.Time { return time.Now().Add(40 * time.Second) }
		}
	}, 1, 2)
	c.lead(1)
	follower := c.members[2]
	waitReadyz(t, follower, http.StatusServiceUnavailable, refusalClockSkew, 20*time.Second)

	c.lead(2)
	deadline := time.Now().Add(5 * time.Second)
	for follower.forward.clock.Load() != nil {
		if time.Now().After(deadline) {
			t.Fatalf("member 2 leads but kept its verdict %+v", follower.forward.clock.Load())
		}
		time.Sleep(20 * time.Millisecond)
	}
	waitReadyz(t, follower, http.StatusOK, "", 5*time.Second)

	c.lead(1)
	if status, refusal := readyz(t, follower); status != http.StatusOK {
		t.Fatalf("readyz right after leader 1 leads again = %d %q, want 200 until three new samples", status, refusal)
	}
	waitReadyz(t, follower, http.StatusServiceUnavailable, refusalClockSkew, 20*time.Second)
}

// Through the real member route: a follower whose clock runs 40 s ahead of
// the leader's closes readiness with clock_skew after three probes and is
// ready again once its clock is corrected.
func TestClockSkewFollowerReadinessFollowsItsClock(t *testing.T) {
	var ahead atomic.Int64 // milliseconds member 2's clock is ahead
	ahead.Store(40_000)
	c := newForwardClusterWith(t, func(m *forwardMember) {
		if m.id == 2 {
			m.forward.now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load()) * time.Millisecond) }
		}
	}, 1, 2)
	c.lead(1)
	follower := c.members[2]
	waitReadyz(t, follower, http.StatusServiceUnavailable, refusalClockSkew, 20*time.Second)
	if answer := follower.forward.clockAnswer(); answer == nil || answer.State != memberClockClosed ||
		answer.OffsetMS < 39_000 || answer.OffsetMS > 41_000 || answer.Leader != 1 {
		t.Fatalf("follower clock answer %+v, want closed near 40000 ms against leader 1", answer)
	}
	if got := c.members[1].forward.clockAnswer(); got != nil {
		t.Fatalf("leader clock answer %+v, want none", got)
	}
	waitReadyz(t, c.members[1], http.StatusOK, "", 5*time.Second)
	ahead.Store(0)
	waitReadyz(t, follower, http.StatusOK, "", 30*time.Second)
	if answer := follower.forward.clockAnswer(); answer == nil || answer.State != memberClockOK {
		t.Fatalf("follower clock answer after correction %+v, want ok", answer)
	}
}
