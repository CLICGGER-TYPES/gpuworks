//go:build linux && dqlite

package app

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A member's readyz answers from memory (ADR 0109 decision 14): with its
// business read hung and its node's state whatever the last record left, it
// answers at once, in the order the decision gives, and never reaches the
// handler that would read for itself.
func TestMemberReadyzAnswersFromMemory(t *testing.T) {
	const bound = 50 * time.Millisecond
	base := time.Now()
	var at atomic.Int64
	now := func() time.Time { return base.Add(time.Duration(at.Load())) }
	var node atomic.Pointer[cluster.NodeLeader]
	node.Store(&cluster.NodeLeader{Known: true})
	var fail, hang atomic.Bool
	release := make(chan struct{})
	var calls atomic.Int32
	reads := newBusinessReadsProbe(func(ctx context.Context) error {
		calls.Add(1)
		if hang.Load() {
			// A read that waits on a majority, and does not return with
			// its context.
			<-release
		}
		if fail.Load() {
			return context.Canceled
		}
		return nil
	}, bound)
	reads.now = now
	f := &memberForward{refusals: newBusinessRefusals(), readiness: &memberReadiness{
		node:  func() cluster.NodeLeader { return *node.Load() },
		hold:  2 * time.Second,
		reads: reads,
		now:   now,
	}}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("readyz of a member whose reads run reached the handler that reads for itself")
	})
	readyz := func() (int, string, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		started := time.Now()
		f.serveReadiness(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil), next)
		if took := time.Since(started); took > 100*time.Millisecond {
			t.Errorf("readyz took %s", took)
		}
		return rec.Code, rec.Header().Get(businessRefusalHeader), rec.Header().Get("Retry-After")
	}
	if !f.readiness.begin() {
		t.Fatal("no business reads")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); f.readiness.run(ctx) }()
	t.Cleanup(func() { cancel(); close(release); <-done })

	waitReadsVerdict(t, reads, businessReadsReady)
	if code, refusal, _ := readyz(); code != http.StatusOK || refusal != "" {
		t.Fatalf("ready member: %d %q", code, refusal)
	}

	// The node lost the majority: no_known_leader first, whatever the read.
	node.Store(&cluster.NodeLeader{Since: now(), NoMajority: true})
	if code, refusal, _ := readyz(); code != http.StatusServiceUnavailable || refusal != refusalNoKnownLeader {
		t.Fatalf("node that lost the majority: %d %q", code, refusal)
	}
	// Without a leader within the hold it is not lost; past it, it is.
	node.Store(&cluster.NodeLeader{Since: now()})
	if code, _, _ := readyz(); code != http.StatusOK {
		t.Fatalf("node within the hold: %d", code)
	}
	at.Add(int64(2*time.Second + time.Millisecond))
	if code, refusal, _ := readyz(); code != http.StatusServiceUnavailable || refusal != refusalNoKnownLeader {
		t.Fatalf("node past the hold: %d %q", code, refusal)
	}
	// A node that is no voter never decides: the read does.
	node.Store(&cluster.NodeLeader{Since: base, NonVoter: true})
	if code, refusal, _ := readyz(); code != http.StatusOK || refusal != "" {
		t.Fatalf("non-voter: %d %q", code, refusal)
	}

	// A read hung on a majority: readyz answers at once, request_deadline
	// once the read in progress is past its bound on readyz's clock.
	node.Store(&cluster.NodeLeader{Known: true})
	hang.Store(true)
	for start := calls.Load(); calls.Load() == start; time.Sleep(time.Millisecond) {
	}
	at.Add(int64(bound + time.Millisecond))
	if code, refusal, _ := readyz(); code != http.StatusServiceUnavailable || refusal != refusalRequestDeadline {
		t.Fatalf("hung read past its bound: %d %q", code, refusal)
	}
	// The lost node still comes first.
	node.Store(&cluster.NodeLeader{Since: now(), NoMajority: true})
	if code, refusal, _ := readyz(); code != http.StatusServiceUnavailable || refusal != refusalNoKnownLeader {
		t.Fatalf("lost node with a hung read: %d %q", code, refusal)
	}
	node.Store(&cluster.NodeLeader{Known: true})

	// A failed read answers 503 with business_reads_unavailable and Retry-After (ADR 0153 decision 6).
	fail.Store(true)
	hang.Store(false)
	release <- struct{}{}
	// Past the release, the next read that ends has failed.
	for reads.state() != businessReadsFailed || !reads.finishedOnce() {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(businessReadsGap + 100*time.Millisecond)
	if code, refusal, retryAfter := readyz(); code != http.StatusServiceUnavailable || refusal != refusalBusinessReadsUnavailable || retryAfter != "2" {
		t.Fatalf("failed read: %d %q Retry-After=%q", code, refusal, retryAfter)
	}
}

// A member whose reader has not started, has not finished its first read, or
// has stopped answers 503 with business_reads_unavailable and Retry-After, and
// never reads for itself: the handler behind is not reached.
func TestMemberReadyzBeforeItsReadsRunIsNotReady(t *testing.T) {
	f := &memberForward{refusals: newBusinessRefusals(), readiness: &memberReadiness{
		node:  func() cluster.NodeLeader { return cluster.NodeLeader{Known: true} },
		hold:  2 * time.Second,
		reads: newBusinessReadsProbe(func(context.Context) error { return nil }, time.Second),
		now:   time.Now,
	}}
	var reached atomic.Bool
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Store(true)
		w.WriteHeader(http.StatusTeapot)
	})
	rec := httptest.NewRecorder()
	f.serveReadiness(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil), next)
	if reached.Load() || rec.Code != http.StatusServiceUnavailable || rec.Header().Get(businessRefusalHeader) != refusalBusinessReadsUnavailable || rec.Header().Get("Retry-After") != "2" {
		t.Fatalf("readyz before the reads run: %d %q Retry-After=%q, reached %t", rec.Code, rec.Header().Get(businessRefusalHeader), rec.Header().Get("Retry-After"), reached.Load())
	}
	if f.readsReady() {
		t.Fatal("healthz says the reads are ready before they run")
	}
	// Running, but the generation's first read has not finished yet.
	f.readiness.begin()
	rec = httptest.NewRecorder()
	f.serveReadiness(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil), next)
	if reached.Load() || rec.Code != http.StatusServiceUnavailable || rec.Header().Get(businessRefusalHeader) != refusalBusinessReadsUnavailable || rec.Header().Get("Retry-After") != "2" {
		t.Fatalf("readyz before first read finishes: %d %q Retry-After=%q, reached %t", rec.Code, rec.Header().Get(businessRefusalHeader), rec.Header().Get("Retry-After"), reached.Load())
	}
	f.readiness.running.Store(false)
	// A reader that has stopped keeps its last verdict, which is not ready
	// now: the stopped member answers as one whose reads have not run.
	f.readiness.reads.mu.Lock()
	f.readiness.reads.finished, f.readiness.reads.verdict = true, businessReadsReady
	f.readiness.reads.mu.Unlock()
	rec = httptest.NewRecorder()
	f.serveReadiness(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil), next)
	if reached.Load() || rec.Code != http.StatusServiceUnavailable || rec.Header().Get(businessRefusalHeader) != refusalBusinessReadsUnavailable || rec.Header().Get("Retry-After") != "2" {
		t.Fatalf("readyz of a stopped reader: %d %q Retry-After=%q, reached %t", rec.Code, rec.Header().Get(businessRefusalHeader), rec.Header().Get("Retry-After"), reached.Load())
	}
}

// A server with no noted route identity, or no enrollment bundle, never starts
// the member route, so it has no background reader: its readyz goes to the
// handler behind, as a server that is no member does, and never answers 503
// with no code. A member with its bundle and a noted route has the reader.
//
// The same holds for the reconnect grace, which reads the leader observation
// the route's server runs: an unrouted server writes an ended session's node
// offline at the end. Before GWKS-981 every member's hub had the grace, and on
// an unrouted one no observation ever answered, so every due offline write
// was dropped and an agent gone for good stayed online until the stale sweep.
//
//	GPUWORKS_DQLITE_BIN=/path/to/gpuworks-dqlite go test -tags dqlite,nosqlite3 -count=1 -run '^TestUnroutedServerReadyzAnswersAsAServerDoes$' ./internal/server/app/
func TestUnroutedServerReadyzAnswersAsAServerDoes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		bundled bool
		noted   bool
		reader  bool
	}{
		{"never enrolled: no bundle, no noted route", false, false, false},
		{"no bundle, a noted route", false, true, false},
		{"bundle, no noted route", true, false, false},
		{"enrolled and routed", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.Open(filepath.Join(t.TempDir(), "routed.db"), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			if tc.noted {
				st.NoteClusterSessionRoute(store.ClusterSessionRoute{ID: 1, Secure: true, Listen: "127.0.0.1:0"})
			}
			runtime := &memberRuntime{refusals: newBusinessRefusals(), route: &memberRoute{}}
			if tc.bundled {
				runtime.bundle = &enrollmentBundle{}
			}
			a := &App{ha: runtime, store: st, hub: hub.New(st, slog.Default()), log: slog.Default()}
			runtime.business = a
			_ = a.memberHandler(http.NotFoundHandler())
			if runtime.forward == nil {
				t.Fatal("no member forward")
			}
			if got := runtime.forward.readiness != nil; got != tc.reader {
				t.Fatalf("reader present %t, want %t", got, tc.reader)
			}
			if got := a.hub.DefersOfflineWrites(); got != tc.reader {
				t.Fatalf("reconnect grace on %t, want %t: the grace waits for the observation only the route runs", got, tc.reader)
			}
			var reached atomic.Bool
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached.Store(true)
				w.WriteHeader(http.StatusTeapot)
			})
			rec := httptest.NewRecorder()
			runtime.forward.serveReadiness(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil), next)
			if !tc.reader && (!reached.Load() || rec.Code != http.StatusTeapot) {
				t.Fatalf("unrouted readyz: %d, reached %t; want the handler behind", rec.Code, reached.Load())
			}
		})
	}
}

// TestMemberReadinessVerdictMatchesServeReadiness verifies that readinessVerdict
// (used by /api/v1/entry-proof) evaluates routeDown and standing clock_skew
// identically to serveReadiness (/api/v1/readyz), including when the leader
// observation has aged out while a clock_skew verdict stands.
func TestMemberReadinessVerdictMatchesServeReadiness(t *testing.T) {
	reads := newBusinessReadsProbe(func(context.Context) error { return nil }, time.Second)
	reads.mu.Lock()
	reads.finished, reads.verdict = true, businessReadsReady
	reads.mu.Unlock()
	mr := &memberReadiness{
		node:  func() cluster.NodeLeader { return cluster.NodeLeader{Known: true} },
		hold:  2 * time.Second,
		reads: reads,
		now:   time.Now,
	}
	mr.running.Store(true)

	f := newMemberForward(nil, newBusinessRefusals(), nil, nil, nil)
	f.readiness = mr
	f.id = 2
	f.server = &http.Server{}
	f.peerTLS = func(context.Context, uint64, string) (*tls.Config, error) { return &tls.Config{}, nil }
	f.observed.Store(&memberLeaderObservation{leader: 1, at: time.Now()})

	checkMatch := func(label string, wantReady bool, wantCode string) {
		t.Helper()
		gotReady, gotCode := f.readinessVerdict()
		rec := httptest.NewRecorder()
		f.serveReadiness(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil), http.NotFoundHandler())
		serveReady := rec.Code == http.StatusOK
		serveCode := rec.Header().Get(businessRefusalHeader)
		if gotReady != wantReady || gotCode != wantCode {
			t.Fatalf("%s: readinessVerdict = (%t, %q), want (%t, %q)", label, gotReady, gotCode, wantReady, wantCode)
		}
		if serveReady != wantReady || serveCode != wantCode {
			t.Fatalf("%s: serveReadiness = (%d, %q), want ready=%t code=%q", label, rec.Code, serveCode, wantReady, wantCode)
		}
	}

	checkMatch("healthy follower", true, "")

	// Down route to observed leader.
	f.reach.Store(&memberReach{leader: 1, failures: memberReachFailuresDown, down: true})
	checkMatch("unreachable leader", false, refusalLeaderUnreachable)

	// Unrouted forwarder does not refuse on reach verdict.
	f.server = nil
	checkMatch("unrouted ignores reach", true, "")
	f.server = &http.Server{}
	f.reach.Store(nil)

	// Standing closed clock verdict still refuses even after leader observation ages out.
	f.clock.Store(&memberClock{leader: 1, level: memberClockClosed, offset: time.Minute})
	f.observed.Store(&memberLeaderObservation{leader: 1, at: time.Now().Add(-time.Hour)})
	checkMatch("standing clock_skew with stale observation", false, refusalClockSkew)
}

// GWKS-951 regression: exercises the full cluster member readyz handler chain
// (businessHandlerGate -> requestdrain -> memberServiceHandler -> memberForward
// -> memberReadiness) at slow-storage@160ms timing while material proof renewal,
// background business reads, and leader observation are all simultaneously
// stalled in-flight. Verifies readyz answers strictly from memory (< 100 ms,
// well below the 2 s entry check bound): 200 while a storage stall is inside
// readBound (5 s), and 503 request_deadline immediately once past readBound.
func TestFullMemberReadyzChainNeverBlocksOnSlowStorageOrNetwork(t *testing.T) {
	tier, err := storagetier.Parse("slow-storage@160ms")
	if err != nil {
		t.Fatal(err)
	}
	timing := materialProofTimingFor(tier)
	base := time.Now()
	var offset atomic.Int64
	clock := func() time.Time { return base.Add(time.Duration(offset.Load())) }

	// Block the second material proof renewal in-flight (simulating slow storage).
	var proofCalls atomic.Int32
	proofBlocked := make(chan struct{})
	releaseProof := make(chan struct{})
	e := newMaterialEligibility(clock, func(ctx context.Context) (bool, error) {
		if proofCalls.Add(1) == 2 {
			close(proofBlocked)
			select {
			case <-releaseProof:
			case <-ctx.Done():
				return false, ctx.Err()
			}
		}
		return true, nil
	}, materialReproofInterval)
	e.setProofTiming(timing)
	if ready, err := e.Reprove(t.Context()); !ready || err != nil {
		t.Fatalf("initial proof: ready=%t err=%v", ready, err)
	}
	reproveDone := make(chan struct{})
	go func() {
		defer close(reproveDone)
		_, _ = e.Reprove(t.Context())
	}()
	<-proofBlocked

	// Block the background business read in-flight after the first success.
	var readCalls atomic.Int32
	readBlocked := make(chan struct{})
	releaseRead := make(chan struct{})
	reads := newBusinessReadsProbe(func(ctx context.Context) error {
		if readCalls.Add(1) == 2 {
			close(readBlocked)
			<-releaseRead
		}
		return nil
	}, timing.readBound())
	reads.now = clock

	// Block observeLeader in-flight on a slow leader query.
	leaderBlocked := make(chan struct{})
	releaseLeader := make(chan struct{})
	var leaderOnce sync.Once
	refusals := newBusinessRefusals()
	f := newMemberForward(nil, refusals, func(ctx context.Context) (uint64, error) {
		leaderOnce.Do(func() { close(leaderBlocked) })
		select {
		case <-releaseLeader:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
		return 1, nil
	}, nil, nil)
	f.id = 2
	f.server = &http.Server{}
	f.peerTLS = func(context.Context, uint64, string) (*tls.Config, error) { return &tls.Config{}, nil }
	f.observed.Store(&memberLeaderObservation{leader: 1, at: time.Now()})
	f.readiness = &memberReadiness{
		node:  func() cluster.NodeLeader { return cluster.NodeLeader{Known: true} },
		hold:  cluster.NodeLeaderHold(tier),
		reads: reads,
		now:   clock,
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "readyz-chain.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	st.NoteClusterSessionRoute(store.ClusterSessionRoute{ID: 2, Secure: true, Listen: "127.0.0.1:9102"})

	ctx, cancel := context.WithCancel(t.Context())
	if !f.readiness.begin() {
		t.Fatal("readiness.begin returned false")
	}
	var loops sync.WaitGroup
	loops.Go(func() { f.readiness.run(ctx) })
	loops.Go(func() { f.observeLeader(ctx) })
	t.Cleanup(func() {
		cancel()
		close(releaseProof)
		close(releaseRead)
		close(releaseLeader)
		<-reproveDone
		loops.Wait()
	})

	// Wait until the first background read succeeds and the second blocks, and
	// observeLeader is also blocked in-flight.
	waitReadsVerdict(t, reads, businessReadsReady)
	<-readBlocked
	<-leaderBlocked

	var fallbackReached atomic.Bool
	fallback := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fallbackReached.Store(true)
		w.WriteHeader(http.StatusInternalServerError)
	})
	member := &App{store: st, memberState: memberState{materialEligibility: e}}
	requests := newGenerationRequests(refusals)
	gate := newBusinessHandlerGate()
	gate.refusals = refusals
	gate.requireMaterialEligibility()
	gate.setMaterialEligibility(e)
	gate.setBusinessHandler(requests.Handler(memberServiceHandler(f.wrap(fallback), member, refusals)))

	// Simulate a 1.9 s storage stall (within slow-storage@160ms tolerance and
	// well under readBound = 5 s): concurrent readyz probes must all answer
	// 200 immediately from memory without waiting on the blocked proof, read,
	// or leader observation.
	offset.Store(int64(1900 * time.Millisecond))
	var burst sync.WaitGroup
	for range 16 {
		burst.Go(func() {
			rec := httptest.NewRecorder()
			started := time.Now()
			gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil))
			took := time.Since(started)
			if rec.Code != http.StatusOK {
				t.Errorf("readyz during 1.9s stall = %d %q, want 200", rec.Code, rec.Header().Get(businessRefusalHeader))
			}
			if took >= 100*time.Millisecond {
				t.Errorf("readyz during 1.9s stall took %s, want < 100ms", took)
			}
		})
	}
	burst.Wait()

	// Advance past readBound (5 s) while the background read is still hung:
	// readyz must immediately answer 503 request_deadline from memory.
	offset.Store(int64(timing.readBound() + 100*time.Millisecond))
	rec := httptest.NewRecorder()
	started := time.Now()
	gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil))
	took := time.Since(started)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(businessRefusalHeader) != refusalRequestDeadline || rec.Header().Get("Retry-After") != "2" {
		t.Fatalf("readyz past readBound = %d refusal=%q Retry-After=%q, want 503 %q Retry-After=2",
			rec.Code, rec.Header().Get(businessRefusalHeader), rec.Header().Get("Retry-After"), refusalRequestDeadline)
	}
	if took >= 100*time.Millisecond {
		t.Fatalf("readyz past readBound took %s, want < 100ms", took)
	}
	if fallbackReached.Load() {
		t.Fatal("readyz reached the synchronous fallback handler on a routed member")
	}
}
