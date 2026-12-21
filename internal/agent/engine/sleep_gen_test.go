package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

func sleepGenFakeEngine(t *testing.T, sleeping *bool, failSleep *bool) (int, *[]string) {
	t.Helper()
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.RequestURI())
		switch r.URL.Path {
		case "/sleep":
			if *failSleep {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			*sleeping = true
			w.WriteHeader(http.StatusOK)
		case "/wake_up":
			*sleeping = false
			w.WriteHeader(http.StatusOK)
		case "/is_sleeping":
			w.Header().Set("Content-Type", "application/json")
			if *sleeping {
				_, _ = w.Write([]byte(`{"is_sleeping":true}`))
			} else {
				_, _ = w.Write([]byte(`{"is_sleeping":false}`))
			}
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	return port, &calls
}

// reconcileSleep echoes spec.SleepGen on sleep, wake, failure, and when the
// engine is already at spec.DesiredSleep under a newer SleepGen (e.g. an
// intervening wake never reached the agent before a new sleep was ordered).
func TestReconcileSleepEchoesSleepGenAcrossTransitionsAndSameLevelAck(t *testing.T) {
	sleeping, failSleep := false, false
	port, calls := sleepGenFakeEngine(t, &sleeping, &failSleep)
	reported := make(chan proto.InstanceStatus, 8)
	e := New(nil, func(st proto.InstanceStatus) { reported <- st }, nil, "")
	spec := proto.InstanceDesiredState{UUID: "gen-inst", Sleepable: true, APIPort: port}

	// Gen 1: sleep L1.
	spec.DesiredSleep, spec.SleepGen = 1, 1
	e.reconcileSleep(context.Background(), spec)
	if st := <-reported; st.SleepLevel != 1 || st.SleepGen != 1 || st.Phase != "" {
		t.Fatalf("gen 1 sleep report = %+v, want level=1 gen=1", st)
	}

	// Gen 3: engine is still at level 1 (gen 2 wake never reached this agent);
	// agent must still emit a report acknowledging gen 3 without calling /sleep.
	callsBefore := len(*calls)
	spec.DesiredSleep, spec.SleepGen = 1, 3
	e.reconcileSleep(context.Background(), spec)
	if st := <-reported; st.SleepLevel != 1 || st.SleepGen != 3 || st.Phase != "" {
		t.Fatalf("gen 3 same-level ack report = %+v, want level=1 gen=3", st)
	}
	if len(*calls) != callsBefore {
		t.Fatalf("same-level ack issued unexpected engine calls: %v", (*calls)[callsBefore:])
	}

	// Re-running with the same gen 3 is a no-op (no duplicate report).
	e.reconcileSleep(context.Background(), spec)
	select {
	case st := <-reported:
		t.Fatalf("unexpected duplicate report for already-acknowledged gen 3: %+v", st)
	default:
	}

	// Gen 4: wake.
	spec.DesiredSleep, spec.SleepGen = 0, 4
	e.reconcileSleep(context.Background(), spec)
	if st := <-reported; st.SleepLevel != 0 || st.SleepGen != 4 || st.Phase != "" {
		t.Fatalf("gen 4 wake report = %+v, want level=0 gen=4", st)
	}

	// Gen 5: failed sleep still echoes gen 5 so server rollback matches it.
	failSleep = true
	spec.DesiredSleep, spec.SleepGen = 1, 5
	e.reconcileSleep(context.Background(), spec)
	if st := <-reported; st.SleepLevel != 0 || st.SleepGen != 5 || st.Phase != proto.PhaseSleep || st.SleepTarget == nil || *st.SleepTarget != 1 {
		t.Fatalf("gen 5 failed sleep report = %+v, want level=0 gen=5 phase=sleep target=1", st)
	}
}

// adoptSleepLevel records spec.SleepGen only when the adopted engine's probed
// state already matches spec.DesiredSleep, never claiming a pending order has
// landed before reconcileSleep applies it.
func TestAdoptSleepLevelRecordsSleepGenOnlyWhenStateMatches(t *testing.T) {
	sleeping, failSleep := true, false
	port, _ := sleepGenFakeEngine(t, &sleeping, &failSleep)

	// Adopted sleeping engine matching DesiredSleep=2 records SleepGen=7.
	e := New(nil, nil, nil, "")
	spec := proto.InstanceDesiredState{UUID: "adopt-match", Sleepable: true, DesiredSleep: 2, SleepGen: 7, APIPort: port}
	if err := e.adoptSleepLevel(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if proc := e.processOfLocked(spec.UUID); proc.sleepLevel != 2 || proc.sleepGen != 7 {
		t.Fatalf("adopted matching sleeper = level %d gen %d, want 2/7", proc.sleepLevel, proc.sleepGen)
	}

	// Adopted sleeping engine with pending wake (DesiredSleep=0, SleepGen=8)
	// must NOT claim gen 8 landed before reconcileSleep wakes it.
	e2 := New(nil, nil, nil, "")
	spec2 := proto.InstanceDesiredState{UUID: "adopt-waking", Sleepable: true, DesiredSleep: 0, SleepGen: 8, APIPort: port}
	if err := e2.adoptSleepLevel(context.Background(), spec2); err != nil {
		t.Fatal(err)
	}
	if proc := e2.processOfLocked(spec2.UUID); proc.sleepLevel != 2 || proc.sleepGen != 0 {
		t.Fatalf("adopted pending-wake sleeper = level %d gen %d, want 2/0", proc.sleepLevel, proc.sleepGen)
	}
}

// A same-level ack in reconcileSleep must never emit InstRunning for an unknown
// process (!sleepKnown), a cancelled context, an older SleepGen, or an attempt
// whose startOrAdoptEpoch failed to reach serving (runEnsure guard).
func TestReconcileSleepDoesNotAckWhenUnknownOrCanceledOrNotServing(t *testing.T) {
	reported := make(chan proto.InstanceStatus, 8)
	e := New(&headlessTestDriver{}, func(st proto.InstanceStatus) { reported <- st }, nil, "")

	// 1. Unknown process (!sleepKnown) with DesiredSleep=0, SleepGen=2 must not ack.
	spec := proto.InstanceDesiredState{UUID: "unknown-proc", Sleepable: true, DesiredSleep: 0, SleepGen: 2, APIPort: 18080}
	e.reconcileSleep(context.Background(), spec)
	select {
	case st := <-reported:
		t.Fatalf("unknown process emitted InstRunning ack: %+v", st)
	default:
	}

	// 2. Known awake process at gen 3: cancelled context and older gen 2 must not ack or regress sleepGen.
	e.mu.Lock()
	e.setSleepLevelLocked("known-proc", 0)
	e.processLocked("known-proc").sleepGen = 3
	e.mu.Unlock()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	e.reconcileSleep(canceledCtx, proto.InstanceDesiredState{UUID: "known-proc", Sleepable: true, DesiredSleep: 0, SleepGen: 4, APIPort: 18080})
	e.reconcileSleep(context.Background(), proto.InstanceDesiredState{UUID: "known-proc", Sleepable: true, DesiredSleep: 0, SleepGen: 2, APIPort: 18080})
	select {
	case st := <-reported:
		t.Fatalf("canceled ctx or older SleepGen emitted ack: %+v", st)
	default:
	}
	e.mu.Lock()
	gotGen := e.processOfLocked("known-proc").sleepGen
	e.mu.Unlock()
	if gotGen != 3 {
		t.Fatalf("sleepGen regressed or advanced unexpectedly: got %d, want 3", gotGen)
	}

	// 3. Full runEnsure where startOrAdoptEpoch fails (missing model path) with
	// DesiredSleep=0, SleepGen=2 must report InstFailed and never InstRunning.
	failSpec := proto.InstanceDesiredState{
		UUID: "failed-start-gen", DesiredState: "running", Sleepable: true,
		DesiredSleep: 0, SleepGen: 2, APIPort: 18081,
		ModelPath: "/nonexistent/gwks-999-model-path",
	}
	e.mu.Lock()
	e.setDesiredLocked(failSpec)
	e.instanceLocked(failSpec.UUID).inFlight = true
	e.nextRuntimeEpoch++
	epoch := e.nextRuntimeEpoch
	e.runtimeEpoch[failSpec.UUID] = epoch
	e.mu.Unlock()
	e.runEnsure(context.Background(), failSpec, epoch)

	deadline := time.After(3 * time.Second)
	sawFailed := false
	for !sawFailed {
		select {
		case st := <-reported:
			if st.State == proto.InstRunning {
				t.Fatalf("failed start was promoted to InstRunning by reconcileSleep: %+v", st)
			}
			if st.State == proto.InstFailed {
				sawFailed = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for failed start report")
		}
	}
	// Drain any trailing reports once finishEnsure clears inFlight.
	waitDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitDeadline) {
		e.mu.Lock()
		busy := e.inFlightLocked(failSpec.UUID)
		e.mu.Unlock()
		if !busy {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for {
		select {
		case st := <-reported:
			if st.State == proto.InstRunning {
				t.Fatalf("failed start emitted trailing InstRunning: %+v", st)
			}
		default:
			return
		}
	}
}
