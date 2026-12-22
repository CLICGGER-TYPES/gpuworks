//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// requestGeneration is a business generation that has drained once its
// requests have returned, as a real one waits for its HTTP requests.
type requestGeneration struct {
	stopping atomic.Bool
	requests sync.WaitGroup
}

func (g *requestGeneration) BeginStop()     { g.stopping.Store(true) }
func (g *requestGeneration) Stopping() bool { return g.stopping.Load() }
func (g *requestGeneration) Wait(ctx context.Context) error {
	drained := make(chan struct{})
	go func() { g.requests.Wait(); close(drained) }()
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type memberStopRun struct {
	app        *App
	generation *requestGeneration
	// cancelled is when Run was cancelled; ended is when the request's
	// handler returned.
	cancelled, ended time.Time
	err              error
}

// stopMemberWithARequest runs a member whose business generation holds one
// streaming request, cancels Run while the request is open, and waits for
// Run. A request that ignores cancellation stays until release is closed.
func stopMemberWithARequest(t *testing.T, ignoresCancel bool, release <-chan struct{}) *memberStopRun {
	t.Helper()
	run := &memberStopRun{generation: &requestGeneration{}}
	entered := make(chan struct{})
	var ended atomic.Pointer[time.Time]
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer run.generation.requests.Done()
		defer func() { now := time.Now(); ended.Store(&now) }()
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(entered)
		if ignoresCancel {
			<-release
			return
		}
		<-r.Context().Done()
	})
	a := &App{cfg: Config{Addr: "127.0.0.1:0"}, http: &http.Server{Handler: handler}, ha: &memberRuntime{}, memberState: memberState{joinedClosed: true, legacyClosed: true}}
	run.app = a
	if err := a.retainClosedBusiness(run.generation); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for a.Addr() == "127.0.0.1:0" {
		if time.Now().After(deadline) {
			t.Fatal("the member's listener did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Counted before the request reaches the handler, so Wait cannot see a
	// generation without it.
	run.generation.requests.Add(1)
	go func() {
		response, err := http.Get("http://" + a.Addr() + "/v1/chat/completions")
		if err == nil {
			_, _ = io.Copy(io.Discard, response.Body)
			response.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the request did not reach the business generation")
	}
	run.cancelled = time.Now()
	cancel()
	select {
	case run.err = <-done:
	case <-time.After(memberBusinessStopTimeoutFor(cluster.ProcessStorageTier()) + 10*time.Second):
		t.Fatal("Run did not return")
	}
	if at := ended.Load(); at != nil {
		run.ended = *at
	}
	return run
}

// The business generation's stop bound covers the listener's shutdown and
// then the usual 5 s, 10 s in all on the standard tier (ADR 0112, decision
// 4). The member's other 5 s waits that decision 10 leaves fixed
// (withdrawMember's second waits, the join receiver's close) and the stop's
// deadline stay 5 s.
func TestMemberBusinessStopBoundCoversTheListenerShutdown(t *testing.T) {
	if bound := memberBusinessStopTimeoutFor(storagetier.Standard); memberHTTPShutdownTimeout != 5*time.Second || bound != 10*time.Second {
		t.Fatalf("listener shutdown %s, business stop %s", memberHTTPShutdownTimeout, bound)
	}
	if enrollmentShutdownTimeout != 5*time.Second || memberStopWriteBudget != 5*time.Second {
		t.Fatalf("fixed step bound %s, stop deadline %s; want 5s each", enrollmentShutdownTimeout, memberStopWriteBudget)
	}
}

// A request still open when the member stops ends when the listener closes
// its connection; the generation then drains within its bound and Run
// returns nil, so the service ends inactive rather than failed.
func TestStoppingMemberDrainsBusinessAfterTheListenerClosesARequest(t *testing.T) {
	t.Parallel()
	run := stopMemberWithARequest(t, false, nil)
	t.Cleanup(func() { _ = run.app.Close() })
	if run.err != nil {
		t.Fatalf("Run = %v, want nil once the generation drained", run.err)
	}
	if run.ended.IsZero() || run.ended.Sub(run.cancelled) < memberHTTPShutdownTimeout {
		t.Fatalf("the request ended %s after the stop, before the listener's shutdown closed it", run.ended.Sub(run.cancelled))
	}
	if !run.generation.Stopping() || run.app.currentClosedBusiness() != nil {
		t.Fatal("the drained generation was not stopped and released")
	}
}

// A request that ignores cancellation keeps the generation past its bound:
// Run returns the stage's timeout (path A), and the generation stays with
// the App for Close.
func TestStoppingMemberReportsARequestThatIgnoresCancellation(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	run := stopMemberWithARequest(t, true, release)
	if run.err == nil || !errors.Is(run.err, context.DeadlineExceeded) || !strings.Contains(run.err.Error(), "stop joined business generation") {
		t.Fatalf("Run = %v, want the business generation's stop timeout", run.err)
	}
	if bound := memberBusinessStopTimeoutFor(cluster.ProcessStorageTier()); time.Since(run.cancelled) < bound {
		t.Fatalf("Run gave up %s after the stop, before the %s bound", time.Since(run.cancelled), bound)
	}
	if run.app.currentClosedBusiness() != run.generation {
		t.Fatal("the undrained generation was not kept for Close")
	}
	releaseOnce.Do(func() { close(release) })
	if err := run.app.Close(); err != nil {
		t.Fatalf("Close after the request returned: %v", err)
	}
	if run.app.currentClosedBusiness() != nil {
		t.Fatal("Close did not release the drained generation")
	}
}

// A member's stop gives up, for good, every wait for a database leader on its
// store, so a stopped member is refused a second Run in the same process
// rather than serving with a store that sends nothing; a member that never
// stopped runs as before.
func TestAStoppedMemberIsRefusedASecondRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "member.db")
	open := func() *sql.DB {
		db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	st, err := store.OpenReplicated(t.Context(), open(), open(), bus.New(), store.RuntimeBackend{})
	if err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: Config{Addr: "127.0.0.1:0"}, store: st, ha: &memberRuntime{}, memberState: memberState{joinedClosed: true, legacyClosed: true}}
	st.BoundForStop(time.Now(), time.Now().Add(time.Hour))
	if err := a.runClosedJoinedWithMaterialInterval(t.Context(), time.Minute); !errors.Is(err, errStoppedMemberRun) {
		t.Fatalf("a second Run of a stopped member returned %v, want it refused", err)
	}
	if a.lns != nil {
		t.Fatal("the refused Run bound listeners")
	}
}

// A stop without a majority waits for a database leader until the stop's end
// and at most one probe past it, and the end leaves the generation's bound a
// reserve for that probe and the drain's steps after it: the bound is never
// what ends such a stop, on any tier. The end does not follow the tier, so a
// slower tier's longer bound goes to the reserve (ADR 0112, decision 10). The
// deadline comes before the end, so a stop with a majority keeps the
// deadline's leader search with its election window on the standard and the
// slow-storage tier as installed (ADR 0112, decision 9).
func TestMemberStopLeaderWaitsEndWithinTheGenerationsBound(t *testing.T) {
	if memberStopLeaderWaitEnd != 8*time.Second {
		t.Fatalf("leader waits end %s after the stop begins, want 8s", memberStopLeaderWaitEnd)
	}
	for tier, reserve := range map[storagetier.Tier]time.Duration{
		storagetier.Standard: 2 * time.Second, storagetier.SlowStorage: 2 * time.Second,
		"slow-storage@100ms": 7 * time.Second, "slow-storage@160ms": 13 * time.Second, "slow-storage@200ms": 17 * time.Second,
	} {
		if got := memberStopDrainReserve(tier); got != reserve || memberStopLeaderWaitEnd+got != memberBusinessStopTimeoutFor(tier) {
			t.Fatalf("on %s leader waits end at %s with a reserve of %s, want %s and the generation's bound %s", tier, memberStopLeaderWaitEnd, got, reserve, memberBusinessStopTimeoutFor(tier))
		}
		// Cluster-wide pools (SQL, Read, Readiness) share one StopDeadline and
		// Scheduling observes its leaderless mark one-way, so at most two
		// probes (local + cluster) can run after the end, leaving the drain's
		// other steps at least 900 ms.
		if worst := 2 * (cluster.StopEndProbe + cluster.StopCutLateness); memberStopDrainReserve(tier)-worst < 900*time.Millisecond {
			t.Fatalf("on %s a reserve of %s leaves %s after the waits after the end, %s; want at least 900ms", tier, memberStopDrainReserve(tier), memberStopDrainReserve(tier)-worst, worst)
		}
	}
	for _, tier := range []storagetier.Tier{storagetier.Standard, storagetier.SlowStorage} {
		if _, longest := tier.ElectionTimer(); memberStopWriteBudget+longest > memberStopLeaderWaitEnd {
			t.Fatalf("on %s the deadline %s and its search's election window %s end after the leader waits' end %s", tier, memberStopWriteBudget, longest, memberStopLeaderWaitEnd)
		}
	}
}

// On a tier slower than slow-storage the business generation gets the
// stretched bound: a request that ignores cancellation is still waited for
// past the standard tier's 10 s, and Run takes path A only once the 25 s of
// slow-storage@200ms have passed (ADR 0112, decision 10). The process's tier
// is global, so the test does not run in parallel.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 go test -tags dqlite,nosqlite3 -run TestStoppingMemberOnASlowTierWaitsItsStretchedBound ./internal/server/app/
func TestStoppingMemberOnASlowTierWaitsItsStretchedBound(t *testing.T) {
	previous := cluster.ProcessStorageTier()
	t.Cleanup(func() { cluster.UseStorageTier(previous) })
	tier := storagetier.Tier("slow-storage@200ms")
	cluster.UseStorageTier(tier)
	bound := memberBusinessStopTimeoutFor(tier)
	if bound != 25*time.Second {
		t.Fatalf("business stop bound on %s = %s, want 25s", tier, bound)
	}
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	run := stopMemberWithARequest(t, true, release)
	waited := time.Since(run.cancelled)
	if run.err == nil || !errors.Is(run.err, context.DeadlineExceeded) || !strings.Contains(run.err.Error(), "stop joined business generation") {
		t.Fatalf("Run = %v, want the business generation's stop timeout", run.err)
	}
	if waited < bound {
		t.Fatalf("Run gave up %s after the stop, before the %s bound of %s", waited, bound, tier)
	}
	if run.app.currentClosedBusiness() != run.generation {
		t.Fatal("the undrained generation was not kept for Close")
	}
	releaseOnce.Do(func() { close(release) })
	if err := run.app.Close(); err != nil {
		t.Fatalf("Close after the request returned: %v", err)
	}
}

// When stop begins while a goroutine tracked by control (runClosedBusiness
// resuming from proof grace) is still blocked and no proof worker invalidation
// fires on cancel, runJoinedMaterialLifecycle must still close business
// admission (caller=member_stopping) and start the generation's BeginStop
// immediately before control.Wait() (GWKS-776).
func TestStoppingMemberClosesBusinessAdmissionBeforeControlWait(t *testing.T) {
	t.Parallel()
	controlBlocked := make(chan struct{})
	controlRelease := make(chan struct{})
	var blockedOnce, releaseOnce sync.Once
	releaseControl := func() { releaseOnce.Do(func() { close(controlRelease) }) }
	t.Cleanup(releaseControl)

	dataDir := t.TempDir()
	path := filepath.Join(dataDir, "member.db")
	open := func() *sql.DB {
		db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	st, err := store.OpenReplicated(t.Context(), open(), open(), bus.New(), store.RuntimeBackend{})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InstallBusinessWriteBarrier(func(context.Context) error {
		blockedOnce.Do(func() { close(controlBlocked) })
		<-controlRelease
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	suspension := st.SuspendBusinessWritesForReopen()

	// Valid proof whose Run is already marked running so no proof worker
	// AfterFunc or Stop callback masks closeBusinessAdmission(closeMemberStopping).
	elig := newMaterialEligibility(time.Now, func(context.Context) (bool, error) { return true, nil }, time.Hour)
	if ready, err := elig.Reprove(t.Context()); !ready || err != nil {
		t.Fatalf("initial proof = %t, %v", ready, err)
	}
	elig.SetRunning(true)

	var logBuf syncLogBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	beganStop := make(chan struct{})
	var stopOnce sync.Once
	gen := &beginSignalGeneration{onBegin: func() { stopOnce.Do(func() { close(beganStop) }) }}
	enrollment, _ := enrollmentListener(t, "127.0.0.1:0", http.NotFoundHandler())
	enrollment.materialReceiver = materials.NewRawReceiver(dataDir, 9)
	a := &App{
		cfg:         Config{Addr: "127.0.0.1:0", DataDir: dataDir},
		log:         logger,
		store:       st,
		http:        &http.Server{Handler: http.NotFoundHandler()},
		ha:          &memberRuntime{},
		memberState: memberState{joinedClosed: true, enrollment: enrollment, materialEligibility: elig, proofGrace: proofGrace{active: true, seq: 1, suspension: suspension}},
	}
	if err := a.retainClosedBusiness(gen); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	// Wait until runClosedBusiness (tracked by control) is blocked inside ReopenBusinessWrites.
	select {
	case <-controlBlocked:
	case err := <-done:
		t.Fatalf("Run exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("control goroutine (runClosedBusiness) did not enter blocked ReopenBusinessWrites")
	}
	if gen.Stopping() {
		t.Fatal("business generation began stopping before Run was canceled")
	}

	cancel()
	select {
	case <-beganStop:
	case <-time.After(time.Second):
		t.Fatal("business generation BeginStop waited for blocked control goroutine")
	}
	// closeBusinessAdmission logs admissionJournal.closed right after BeginStop
	// returns, still strictly before control.Wait().
	deadline := time.Now().Add(time.Second)
	for {
		logged := logBuf.String()
		if strings.Contains(logged, `msg="closed business admission"`) && strings.Contains(logged, "caller=member_stopping") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected immediate closeBusinessAdmission(member_stopping) before control.Wait(), got log:\n%s", logged)
		}
		time.Sleep(5 * time.Millisecond)
	}

	releaseControl()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not exit after control goroutine released")
	}
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type beginSignalGeneration struct {
	stopping atomic.Bool
	onBegin  func()
}

func (g *beginSignalGeneration) BeginStop() {
	g.stopping.Store(true)
	if g.onBegin != nil {
		g.onBegin()
	}
}
func (g *beginSignalGeneration) Stopping() bool             { return g.stopping.Load() }
func (g *beginSignalGeneration) Wait(context.Context) error { return nil }
