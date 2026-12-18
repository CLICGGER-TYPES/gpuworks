package store

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/pkg/bench/metrics"
)

func TestFailInterruptedLeavesAdmittedPendingAndThisTermsRuns(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	left := createRun(t, s, BenchmarkRun{Name: "left running", LoadOrigin: "server", State: "running"}, BenchmarkConflictStart)
	executing := createRun(t, s, BenchmarkRun{Name: "this term's", LoadOrigin: "server", State: "running"}, BenchmarkConflictStart)
	// Written by an older server: pending with no admission, its executor
	// may already have sent load.
	legacy := createRun(t, s, BenchmarkRun{Name: "legacy pending", LoadOrigin: "server", State: "pending"}, BenchmarkConflictStart)
	admitted := createRun(t, s, BenchmarkRun{Name: "admitted", LoadOrigin: "server"}, BenchmarkConflictStart)
	agent := createRun(t, s, BenchmarkRun{Name: "agent", LoadOrigin: "node-1", State: "running"}, BenchmarkConflictStart)
	if err := s.InTenant(DefaultTenantID).UpsertBenchmarkPoint(&BenchmarkPoint{RunID: left.ID, Seq: 1, OutputTput: 42}); err != nil {
		t.Fatal(err)
	}
	w := s.BenchmarkExecutionWrites(context.Background())

	// The second sweep, after the overlap window, touches running runs only.
	failed, err := w.FailInterrupted([]uint{executing.ID}, false)
	if err != nil || !reflect.DeepEqual(failed, []uint{left.ID}) {
		t.Fatalf("second sweep failed %v err %v", failed, err)
	}
	// The term's first sweep also fails the pending rows never admitted.
	failed, err = w.FailInterrupted([]uint{executing.ID}, true)
	if err != nil || !reflect.DeepEqual(failed, []uint{legacy.ID}) {
		t.Fatalf("first sweep failed %v err %v", failed, err)
	}
	for id, want := range map[uint]string{left.ID: "failed", legacy.ID: "failed", executing.ID: "running", admitted.ID: "pending", agent.ID: "running"} {
		run, _ := s.GetBenchmarkRun(id)
		if run.State != want {
			t.Errorf("%s: %q, want %q", run.Name, run.State, want)
		}
		if want == "failed" {
			var p proto.BenchmarkStatus
			if json.Unmarshal([]byte(run.Progress), &p) != nil || p.ID != id || p.State != "failed" || p.Code != BenchmarkErrorServerRestarted || p.StopReason != proto.BenchmarkStopFatal {
				t.Errorf("inconsistent interruption %q", run.Progress)
			}
		}
		if want == "failed" && (run.Error != BenchmarkErrorServerRestarted || run.EndedAt == nil) {
			t.Errorf("%s: error %q ended %v", run.Name, run.Error, run.EndedAt)
		}
	}
	if points, _ := s.InTenant(DefaultTenantID).ListBenchmarkPoints(left.ID); len(points) != 1 {
		t.Fatalf("the interrupted run lost its points: %+v", points)
	}
}

func TestClaimTakesAPendingRunOnce(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	run := createRun(t, s, BenchmarkRun{Name: "r", LoadOrigin: "server"}, BenchmarkConflictRefuse)
	w := s.BenchmarkExecutionWrites(context.Background())
	pending, err := w.PendingServerRuns()
	if err != nil || len(pending) != 1 || pending[0].ID != run.ID {
		t.Fatalf("pending %+v err %v", pending, err)
	}
	if ok, err := w.Claim(run.ID); !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if ok, err := w.Claim(run.ID); ok || err != nil {
		t.Fatalf("second claim: %v %v", ok, err)
	}
	claimed, _ := s.GetBenchmarkRun(run.ID)
	if claimed.State != "running" || claimed.StartedAt == nil {
		t.Fatalf("claimed: %q started %v", claimed.State, claimed.StartedAt)
	}
	canceled := createRun(t, s, BenchmarkRun{Name: "c", LoadOrigin: "node-2"}, BenchmarkConflictRefuse)
	if err := s.InTenant(DefaultTenantID).CancelBenchmarkRun(canceled.ID, "canceled by user"); err != nil {
		t.Fatal(err)
	}
	if ok, err := w.Claim(canceled.ID); ok || err != nil {
		t.Fatalf("claim of a canceled run: %v %v", ok, err)
	}
}

// Once the term's context ends, an executor left behind can neither claim
// a run nor write to one.
func TestExecutionWritesStopWithTheTerm(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	pending := createRun(t, s, BenchmarkRun{Name: "p", LoadOrigin: "server"}, BenchmarkConflictRefuse)
	running := createRun(t, s, BenchmarkRun{Name: "r", LoadOrigin: "server", State: "running"}, BenchmarkConflictStart)
	ctx, end := context.WithCancel(context.Background())
	w := s.BenchmarkExecutionWrites(ctx)
	end()
	if ok, err := w.Claim(pending.ID); ok || err == nil {
		t.Fatalf("claim after the term: %v %v", ok, err)
	}
	if err := w.ApplyStatus(proto.BenchmarkStatus{ID: running.ID, State: "done"}); err == nil {
		t.Fatal("status written after the term")
	}
	if err := w.AddWarning(running.ID, proto.BenchmarkWarningAgenticDrift); err == nil {
		t.Fatal("warning written after the term")
	}
	if err := w.AppendCurveSample(running.ID, 1, time.Now(), metrics.ProcessSample{OutputTput: 1}); err == nil {
		t.Fatal("sample written after the term")
	}
	if _, err := w.FailInterrupted(nil, true); err == nil {
		t.Fatal("sweep ran after the term")
	}
	for _, id := range []uint{pending.ID, running.ID} {
		run, _ := s.GetBenchmarkRun(id)
		if run.State != map[uint]string{pending.ID: "pending", running.ID: "running"}[id] || run.Warnings != "" {
			t.Fatalf("run %d changed after the term: %q %s", id, run.State, run.Warnings)
		}
	}
}
