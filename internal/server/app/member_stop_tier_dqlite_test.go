//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The member stop steps that wait for storage take memberStopStep of the
// process's tier (ADR 0112, decision 10): 20 s on slow-storage@200ms where
// the standard tier has 5 s. Each test below holds one such step with work
// that ignores cancellation and measures when the step gives up. The
// process's tier is global, so none of them runs in parallel.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 go test -tags dqlite,nosqlite3 -run 'TestStoppingMemberOnASlowTier' ./internal/server/app/

const slowStopTier = storagetier.Tier("slow-storage@200ms")

// useSlowStopTier runs the process on slowStopTier for the test and returns
// that tier's step bound.
func useSlowStopTier(t *testing.T) time.Duration {
	t.Helper()
	previous := cluster.ProcessStorageTier()
	t.Cleanup(func() { cluster.UseStorageTier(previous) })
	cluster.UseStorageTier(slowStopTier)
	step := memberStopStep(slowStopTier)
	if step != 20*time.Second {
		t.Fatalf("step bound on %s = %s, want 20s", slowStopTier, step)
	}
	return step
}

// gaveUpAt fails the test unless a step that gave up waited its whole bound
// and not much longer.
func gaveUpAt(t *testing.T, what string, waited, bound time.Duration) {
	t.Helper()
	if waited < bound-100*time.Millisecond || waited > bound+5*time.Second {
		t.Fatalf("%s gave up %s after the stop, want the %s step bound of %s", what, waited, bound, slowStopTier)
	}
}

// An access listener's close waits for the material request it admitted:
// on a slow tier the request is still waited for after the standard 5 s,
// the close gives up at the tier's bound, and the member's material
// lifecycle (whose result Run joins into its own) reports which listener.
func TestStoppingMemberOnASlowTierWaitsItsAccessListenersAdmittedRequest(t *testing.T) {
	step := useSlowStopTier(t)
	st, err := store.Open(filepath.Join(t.TempDir(), "member.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	server, _ := enrollmentListener(t, "127.0.0.1:0", http.NotFoundHandler())
	requests := newMaterialRequestTracker()
	server.materialRequests = requests
	a := &App{store: st, memberState: memberState{legacyClosed: true, enrollment: server}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.runJoinedMaterialLifecycle(ctx, time.Minute) }()
	deadline := time.Now().Add(5 * time.Second)
	for strings.HasSuffix(server.Addr(), ":0") {
		if time.Now().After(deadline) {
			t.Fatal("the access listener did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// A peer's material request that the listener admitted and that does
	// not return on cancellation (a file read or a commit under way).
	if _, ok := requests.Begin(); !ok {
		t.Fatal("the listener refused the material request")
	}
	var endOnce sync.Once
	end := func() { endOnce.Do(requests.End) }
	t.Cleanup(end)
	cancelled := time.Now()
	cancel()
	select {
	case err = <-done:
	case <-time.After(step + 15*time.Second):
		t.Fatal("the material lifecycle did not return")
	}
	gaveUpAt(t, "the access listener's close", time.Since(cancelled), step)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "close initial joined enrollment") {
		t.Fatalf("lifecycle = %v, want the initial listener's close timeout", err)
	}
	end()
}

// The material confirmation's stop waits for the renewal under way: on a
// slow tier it gives up at the tier's bound, not after the standard 5 s.
func TestStoppingMemberOnASlowTierWaitsItsConfirmation(t *testing.T) {
	step := useSlowStopTier(t)
	db, err := store.OpenRuntime(t.Context(), filepath.Join(t.TempDir(), "gpuworks.db"), bus.New(), store.ReplicatedBackend())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	// A renewal whose hashes and grant commit do not return on cancellation.
	eligibility := newMaterialEligibility(time.Now, func(context.Context) (bool, error) {
		close(started)
		<-release
		return true, nil
	}, time.Hour)
	a := &App{store: db, ha: &memberRuntime{}, memberState: memberState{joinedClosed: true, materialEligibility: eligibility, businessHTTP: newBusinessHandlerGate(), joinedRaft: &materialEligibilityTestLease{}}}
	if err := a.startClosedMaterialEligibility(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the renewal did not start")
	}
	stopped := time.Now()
	err = a.stopJoinedMaterialEligibility()
	gaveUpAt(t, "the confirmation's stop", time.Since(stopped), step)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "stop joined material eligibility") {
		t.Fatalf("stop = %v, want the confirmation's stop timeout", err)
	}
	unblock()
	if err := a.Close(); err != nil {
		t.Fatalf("Close after the renewal returned: %v", err)
	}
}

// When the member stops, its access listener's own shutdown keeps an open
// request's connection for the tier's step bound before it closes it: on a
// slow tier the request is not cut after the standard 5 s.
func TestStoppingMemberOnASlowTierKeepsAListenersOpenRequest(t *testing.T) {
	step := useSlowStopTier(t)
	entered, cut := make(chan struct{}), make(chan time.Time, 1)
	server, client := enrollmentListener(t, "127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
		cut <- time.Now()
	}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := server.Start(ctx); err != nil {
		t.Fatal(err)
	}
	patient := &http.Client{Transport: client.Transport}
	go func() {
		if response, err := patient.Get("https://" + server.Addr() + "/api/v1/cluster/material"); err == nil {
			response.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the request did not reach the listener")
	}
	stopped := time.Now()
	cancel()
	select {
	case at := <-cut:
		gaveUpAt(t, "the listener's shutdown", at.Sub(stopped), step)
	case <-time.After(step + 15*time.Second):
		t.Fatal("the listener's shutdown never closed the request")
	}
	if err := server.Wait(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait = %v", err)
	}
}
