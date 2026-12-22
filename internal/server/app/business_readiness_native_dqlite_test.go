//go:build linux && dqlite

package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

// Three members with real database helpers, the member's real proof and the
// real readyz read, at slow-storage's timing. The proof's clock carries the
// storage latency: every renewal is charged a whole slow renewal. While a
// real renewal is held in flight, readyz answers at once with one business
// read; inside the margin it answers 503 before reading.
func TestNativeReadyzAnswersWhileRealRenewalRuns(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	for i, bundle := range f.bundles {
		if err := replicateRequiredMaterials(ctx, bundle.dataDir, f.stores[i], bundle, "", true, enrollmentNativeLog()); err != nil {
			t.Fatal(err)
		}
	}
	bundle, st := f.bundles[0], f.stores[0]
	candidate := &App{cfg: Config{DataDir: bundle.dataDir}, store: st, memberState: memberState{joinedClosed: true}, log: enrollmentNativeLog()}
	timing := materialProofTimingFor(storagetier.SlowStorage)
	base := time.Now()
	var age atomic.Int64
	clock := func() time.Time { return base.Add(time.Duration(age.Load())) }
	var proofs atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	e := newMaterialEligibility(clock, func(work context.Context) (bool, error) {
		n := proofs.Add(1)
		if n == 2 {
			close(entered)
			select {
			case <-release:
			case <-work.Done():
				return false, work.Err()
			}
		}
		if n > 2 {
			<-work.Done()
			return false, work.Err()
		}
		ready, err := candidate.CandidateMemberReady(work)
		// The storage latency: a renewal as slow as the tier allows.
		age.Add(int64(timing.SlowRenewal()))
		return ready, err
	}, materialReproofInterval)
	e.SetProofTiming(timing)
	outcomes := make(chan bool, 4)
	e.SetOnOutcome(func(proved bool) { outcomes <- proved })
	if ready, err := e.Reprove(ctx); !ready || err != nil {
		t.Fatalf("initial real candidate proof: %v %v", ready, err)
	}
	<-outcomes

	signer, err := auth.NewTokenSigner("native-readiness-private", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// readyz's business read runs on the readiness pool, not the business
	// pool (ADR 0109 decision 14), so its reads are counted there.
	var reads atomic.Int32
	const hook = "test:private-native-readiness-SQL"
	if err := st.ReadinessDB().Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "settings" {
			reads.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	gate := newBusinessHandlerGate()
	gate.requireMaterialEligibility()
	gate.setMaterialEligibility(e)
	gate.setBusinessHandler(memberServiceHandler(api.Router(api.Deps{Store: st, AuthSigner: signer}), &App{store: st, memberState: memberState{materialEligibility: e}}, nil))
	readyz := func() (int, string, time.Duration) {
		rec := httptest.NewRecorder()
		started := time.Now()
		gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil).WithContext(ctx))
		return rec.Code, rec.Header().Get(businessRefusalHeader), time.Since(started)
	}
	if code, refusal, _ := readyz(); code != http.StatusOK {
		t.Fatalf("readyz on a fresh real proof: %d %q", code, refusal)
	}

	// The renewal is due one cadence after the proof started.
	age.Store(int64(timing.Cadence()))
	work, stopWork := context.WithCancel(ctx)
	runDone := make(chan struct{})
	go func() { defer close(runDone); e.Run(work) }()
	var releaseOnce sync.Once
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		stopWork()
		<-runDone
		_ = st.ReadinessDB().Callback().Query().Remove(hook)
	})
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Held in flight for as long as a slow renewal, a failure and a retry
	// may take: ready, at once, with one real read.
	age.Add(int64(2*timing.SlowRenewal() + timing.Interval()))
	before := reads.Load()
	code, refusal, took := readyz()
	if code != http.StatusOK || reads.Load() != before+1 || took > 2*time.Second {
		t.Fatalf("readyz while the renewal runs: %d %q after %s, %d reads", code, refusal, took, reads.Load()-before)
	}
	// Inside the margin: 503 proof_headroom at once, without the read.
	age.Add(int64(time.Millisecond))
	before = reads.Load()
	code, refusal, took = readyz()
	if code != http.StatusServiceUnavailable || refusal != refusalProofHeadroom || reads.Load() != before || took > 2*time.Second {
		t.Fatalf("readyz inside the margin: %d %q after %s, %d reads", code, refusal, took, reads.Load()-before)
	}
	if proofs.Load() != 2 {
		t.Fatalf("%d proofs ran; readyz must not start one", proofs.Load())
	}

	// The real renewal completes inside its own window and readiness returns.
	releaseOnce.Do(func() { close(release) })
	select {
	case proved := <-outcomes:
		if !proved {
			t.Fatal("the real renewal did not prove")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if code, refusal, _ := readyz(); code != http.StatusOK {
		t.Fatalf("readyz after the renewal: %d %q", code, refusal)
	}
}
