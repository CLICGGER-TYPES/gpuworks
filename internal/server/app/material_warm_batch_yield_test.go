//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// The controlled prover tests scheduling only. The batches still use the
// production authenticated TLS handler; native cases verify grant authority.
func warmYieldActiveProof(t *testing.T) (*materialEligibility, chan struct{}, <-chan error) {
	return warmYieldProofResult(t, true, nil)
}

func warmYieldProofResult(t *testing.T, result bool, failure error) (*materialEligibility, chan struct{}, <-chan error) {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	e := newMaterialEligibility(time.Now, func(ctx context.Context) (bool, error) {
		if calls.Add(1) == 1 {
			return true, nil
		}
		close(entered)
		select {
		case <-release:
			return result, failure
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}, materialReproofInterval)
	if ready, err := e.Reprove(t.Context()); !ready || err != nil {
		t.Fatalf("initial scheduling result ready=%v err=%v", ready, err)
	}
	done := make(chan error, 1)
	go func() { _, err := e.Reprove(t.Context()); done <- err }()
	<-entered
	t.Cleanup(e.Stop)
	return e, release, done
}

func warmYieldLaterProof(t *testing.T, ctx context.Context) (*materialEligibility, chan context.Context, chan struct{}) {
	t.Helper()
	entered, release := make(chan context.Context, 1), make(chan struct{})
	var calls atomic.Int32
	e := newMaterialEligibility(time.Now, func(ctx context.Context) (bool, error) {
		if calls.Add(1) == 1 {
			return true, nil
		}
		entered <- ctx
		select {
		case <-release:
			return true, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}, materialReproofInterval)
	if ready, err := e.Reprove(ctx); !ready || err != nil {
		t.Fatalf("initial scheduling result ready=%v err=%v", ready, err)
	}
	t.Cleanup(e.Stop)
	return e, entered, release
}

// A renewal that begins while a group's batch read is in flight, after the
// group's first yield, still precedes the group's grant: the group yields once
// more before it (ADR 0115).
func TestMaterialWarmBatchYieldRenewalStartingDuringBatchRead(t *testing.T) {
	f := newCandidateRemoteSetFixture(t, 7)
	items := negotiatedMaterialItems(t, f, 33)
	// Published, so the holder routes serve them (ADR 0148 decision 1).
	f.publish(items)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e, proofEntered, release := warmYieldLaterProof(t, ctx)
	proofDone := make(chan error, 1)
	proofDrained := make(chan struct{})
	var renewalStarted atomic.Bool
	f.mu.Lock()
	f.beforeServe = func(http.ResponseWriter, *http.Request) bool {
		if renewalStarted.CompareAndSwap(false, true) {
			go func() { defer close(proofDrained); _, err := e.Reprove(ctx); proofDone <- err }()
			select {
			case <-proofEntered:
			case <-ctx.Done():
			}
		}
		return false
	}
	f.mu.Unlock()
	grantYield, firstCheck, drained := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var capture atomic.Bool
	e.SetNow(func() time.Time {
		if capture.CompareAndSwap(true, false) {
			close(grantYield)
		}
		return time.Now()
	})
	done := make(chan error, 1)
	var yields, checks atomic.Int32
	t.Cleanup(func() {
		cancel()
		e.Stop()
		<-drained
		if renewalStarted.Load() {
			<-proofDrained
		}
	})
	go func() {
		defer close(drained)
		for _, batch := range [][]materialBatchItem{items[:32], items[32:]} {
			err := flushMaterialReceiptHintsWithYield(ctx, f.client, f.server.URL, f.memberID, batch, func(materialBatchItem) error {
				if checks.Add(1) == 1 {
					close(firstCheck)
				}
				return nil
			}, func(materialBatchItem) error {
				return errors.New("verified warm batch entered repair")
			}, func(ctx context.Context) error {
				// The pre-read yield, then the pre-grant yield.
				if yields.Add(1) == 2 {
					capture.Store(true)
				}
				return e.WaitForActiveProof(ctx, 5*time.Second)
			})
			if err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case <-firstCheck:
		t.Fatal("the group accepted its files past the renewal that began during its batch read")
	case <-grantYield:
	case err := <-done:
		t.Fatalf("warm sender finished before the pre-grant scheduling boundary: %v", err)
	case <-time.After(time.Second):
		t.Fatal("the pre-grant scheduling boundary was not reached")
	}
	select {
	case <-firstCheck:
		t.Fatal("the group grant did not wait for the captured renewal")
	case <-time.After(25 * time.Millisecond):
	}
	close(release)
	if err := <-proofDone; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || checks.Load() != 33 || yields.Load() != 4 {
		t.Fatalf("warm checks=%d yields=%d err=%v", checks.Load(), yields.Load(), err)
	}
	expected := map[string]int{}
	for _, item := range items {
		expected[item.Digest] = 1
	}
	requests := f.takeRequests()
	if len(requests) != 2 || len(requests[0]) != 32 || len(requests[1]) != 1 {
		t.Fatalf("warm batch grouping changed: %v", requests)
	}
	assertCandidateRemoteSetReads(t, requests, expected)
}

func TestMaterialWarmBatchYieldChecksBeforeEveryFreshGrant(t *testing.T) {
	f := newCandidateRemoteSetFixture(t, 7)
	items := negotiatedMaterialItems(t, f, 33)
	// Published, so the holder routes serve them (ADR 0148 decision 1).
	f.publish(items)
	e, release, proofDone := warmYieldActiveProof(t)
	var yields, checks atomic.Int32
	entered := make(chan struct{}, 1)
	firstCheck := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		for _, batch := range [][]materialBatchItem{items[:32], items[32:]} {
			err := flushMaterialReceiptHintsWithYield(t.Context(), f.client, f.server.URL, f.memberID, batch, func(materialBatchItem) error {
				checks.Add(1)
				select {
				case firstCheck <- struct{}{}:
				default:
				}
				return nil
			}, func(materialBatchItem) error {
				t.Error("complete warm bytes entered repair")
				return nil
			}, func(ctx context.Context) error {
				yields.Add(1)
				select {
				case entered <- struct{}{}:
				default:
				}
				return e.WaitForActiveProof(ctx, 5*time.Second)
			})
			if err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case <-firstCheck:
		t.Fatal("sender file check preceded the active valid proof")
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("verified batch did not reach the scheduling boundary")
	}
	select {
	case <-firstCheck:
		t.Fatal("sender file check bypassed the active proof")
	case <-time.After(25 * time.Millisecond):
	}
	close(release)
	if err := <-proofDone; err != nil {
		t.Fatal(err)
	}
	// Two yields per group: before its batch read and before its grant.
	if err := <-done; err != nil || checks.Load() != 33 || yields.Load() != 4 {
		t.Fatalf("warm checks=%d yields=%d err=%v", checks.Load(), yields.Load(), err)
	}
	requests := f.takeRequests()
	if len(requests) != 2 || len(requests[0]) != 32 || len(requests[1]) != 1 {
		t.Fatalf("warm batch grouping changed: %v", requests)
	}
	expected := map[string]int{}
	for _, item := range items {
		expected[item.Digest] = 1
	}
	assertCandidateRemoteSetReads(t, requests, expected)
}

func TestMaterialWarmBatchYieldFailedHintsYieldBeforeEachFallback(t *testing.T) {
	for _, mode := range []string{"missing", "corrupt", "wrong-member", "wrong-meta", "partial", "grant-503"} {
		t.Run(mode, func(t *testing.T) {
			f := newCandidateRemoteSetFixture(t, 7)
			items := negotiatedMaterialItems(t, f, 2)
			// Published, so only the fault below fails the batch (ADR 0148
			// decision 1).
			f.publish(items)
			member := f.memberID
			name := filepath.Join(f.root, items[0].Digest[:2], items[0].Digest)
			switch mode {
			case "missing":
				if err := os.Remove(name); err != nil {
					t.Fatal(err)
				}
			case "corrupt":
				if err := os.WriteFile(name, []byte("wrong"), 0600); err != nil {
					t.Fatal(err)
				}
			case "wrong-member":
				member++
			case "wrong-meta", "partial", "grant-503":
				f.mu.Lock()
				f.beforeServe = func(w http.ResponseWriter, r *http.Request) bool {
					if mode == "grant-503" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return true
					}
					// Generate the complete authenticated production response first, then
					// change only this network response. Partial bodies have valid metadata
					// and full Content-Length, so body verification itself must reject them.
					recorded := httptest.NewRecorder()
					f.handler.ServeHTTP(recorded, r)
					if recorded.Code != http.StatusOK {
						t.Errorf("real batch response=%d", recorded.Code)
					}
					for key, values := range recorded.Header() {
						for _, value := range values {
							w.Header().Add(key, value)
						}
					}
					if mode == "wrong-meta" {
						w.Header().Set("X-Gpuworks-Material-Member", "999")
					}
					w.WriteHeader(recorded.Code)
					body := recorded.Body.Bytes()
					if mode == "partial" {
						body = body[:len(body)-1]
					}
					_, _ = w.Write(body)
					return true
				}
				f.mu.Unlock()
			}
			var checks, repairs, yields int
			err := flushMaterialReceiptHintsWithYield(t.Context(), f.client, f.server.URL, member, items, func(materialBatchItem) error { checks++; return nil }, func(materialBatchItem) error { repairs++; return nil }, func(context.Context) error { yields++; return nil })
			if err != nil || checks != 0 || repairs != 2 || yields != 3 {
				t.Fatalf("failed full batch err=%v checks=%d repairs=%d yields=%d", err, checks, repairs, yields)
			}
		})
	}
}

func TestMaterialWarmBatchYieldCallerErrorPreventsFreshChecks(t *testing.T) {
	for _, callbackReturnsError := range []bool{false, true} {
		t.Run(map[bool]string{false: "canceled-nil-result", true: "canceled-error-result"}[callbackReturnsError], func(t *testing.T) {
			f := newCandidateRemoteSetFixture(t, 7)
			items := negotiatedMaterialItems(t, f, 2)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var checks, repairs, yields int
			err := flushMaterialReceiptHintsWithYield(ctx, f.client, f.server.URL, f.memberID, items,
				func(materialBatchItem) error { checks++; return nil },
				func(materialBatchItem) error { repairs++; return nil }, func(ctx context.Context) error {
					yields++
					cancel()
					if callbackReturnsError {
						return ctx.Err()
					}
					return nil
				})
			if !errors.Is(err, context.Canceled) || checks != 0 || repairs != 0 || yields != 1 {
				t.Fatalf("cancellation err=%v checks=%d repairs=%d yields=%d", err, checks, repairs, yields)
			}
		})
	}
}

func TestMaterialWarmBatchYieldAtFullByteLimit(t *testing.T) {
	f := newCandidateRemoteSetFixture(t, 7)
	items := []materialBatchItem{f.put(bytes.Repeat([]byte("a"), 4<<20)), f.put(bytes.Repeat([]byte("b"), 4<<20))}
	// Published, so the holder routes serve them (ADR 0148 decision 1).
	f.publish(items)
	var checks, repairs, yields int
	check := func(materialBatchItem) error { checks++; return nil }
	repair := func(materialBatchItem) error { repairs++; return nil }
	yield := func(context.Context) error { yields++; return nil }
	if err := flushMaterialReceiptHintsWithYield(t.Context(), f.client, f.server.URL, f.memberID, items, check, repair, yield); err != nil {
		t.Fatal(err)
	}
	if checks != 2 || repairs != 0 || yields != 2 {
		t.Fatalf("full byte-limit batch checks=%d repairs=%d yields=%d", checks, repairs, yields)
	}
	requests := f.takeRequests()
	if len(requests) != 1 {
		t.Fatalf("byte-limit full body requests=%d", len(requests))
	}
	assertCandidateRemoteSetReads(t, requests, map[string]int{items[0].Digest: 1, items[1].Digest: 1})
	checks, repairs, yields = 0, 0, 0
	items = append(items, f.put([]byte("x")))
	if err := flushMaterialReceiptHintsWithYield(t.Context(), f.client, f.server.URL, f.memberID, items, check, repair, yield); err != nil {
		t.Fatal(err)
	}
	if checks != 0 || repairs != 3 || yields != 4 {
		t.Fatalf("oversized whole hint batch skipped fallback or scheduling: checks=%d repairs=%d yields=%d", checks, repairs, yields)
	}
	if len(f.takeRequests()) != 0 {
		t.Fatal("oversized batch reached remote")
	}
}
