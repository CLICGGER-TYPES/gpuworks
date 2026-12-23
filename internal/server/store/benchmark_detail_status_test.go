package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// A detail chunk is validated like any benchmark status but writes nothing:
// the progress document, the error and updated_at of the run stay as the
// last real status left them, so the chunk's bytes are not replicated and
// the console's progress does not flicker (ADR 0118 decision 10).
func TestBenchmarkDetailChunkDoesNotReplaceProgress(t *testing.T) {
	st := newTestStore(t)
	node, _, err := st.CreateNodePending("load-node", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.InTenant(DefaultTenantID).CreateBenchmarkRun(&BenchmarkRun{Name: "detail", LoadOrigin: node.UUID, KeepDetail: true}, BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	progress := proto.BenchmarkStatus{ID: run.ID, State: "running", PointIndex: 2, PointTotal: 4, Completed: 40, Message: "point 2 measuring"}
	if err := st.ApplyBenchmarkStatus(node.ID, progress); err != nil {
		t.Fatal(err)
	}
	before, err := st.GetBenchmarkRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, chunk := range []proto.BenchmarkStatus{
		{ID: run.ID, State: "running", PointIndex: 2, DetailSeq: 0, DetailChunk: make([]byte, proto.BenchmarkDetailChunkSize)},
		{ID: run.ID, State: "running", PointIndex: 2, DetailSeq: 1, DetailChunk: []byte("tail"), DetailFinal: true},
		{ID: run.ID, State: "running", PointIndex: 2, DetailSeq: 2, DetailFinal: true},
	} {
		if err := st.ApplyBenchmarkStatus(node.ID, chunk); err != nil {
			t.Fatalf("chunk %d: %v", chunk.DetailSeq, err)
		}
	}
	after, err := st.GetBenchmarkRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Progress != before.Progress || after.Error != "point 2 measuring" || !after.UpdatedAt.Equal(before.UpdatedAt) || after.State != "running" {
		t.Fatalf("a detail chunk changed the run:\nbefore %q %q %v\nafter  %q %q %v", before.Progress, before.Error, before.UpdatedAt, after.Progress, after.Error, after.UpdatedAt)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(after.Progress), &doc); err != nil || doc["detail_chunk"] != nil || doc["point_total"] != float64(4) || doc["completed"] != float64(40) {
		t.Fatalf("progress=%s", after.Progress)
	}
	// Ownership is still checked: another node's chunk is refused.
	other, _, err := st.CreateNodePending("other-node", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyBenchmarkStatus(other.ID, proto.BenchmarkStatus{ID: run.ID, State: "running", PointIndex: 2, DetailChunk: []byte("x")}); err == nil {
		t.Fatal("a chunk from a node that does not own the run was accepted")
	}
	// So is the state transition of an active run: a chunk without a state
	// is refused before the early return.
	if err := st.ApplyBenchmarkStatus(node.ID, proto.BenchmarkStatus{ID: run.ID, PointIndex: 2, DetailChunk: []byte("x")}); err == nil {
		t.Fatal("a chunk with an invalid state transition was accepted")
	}
	// A finished run takes no running chunk as
	// a reopening, and the chunk is still not an error.
	if err := st.ApplyBenchmarkStatus(node.ID, proto.BenchmarkStatus{ID: run.ID, State: "done"}); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyBenchmarkStatus(node.ID, proto.BenchmarkStatus{ID: run.ID, State: "running", PointIndex: 2, DetailSeq: 3, DetailFinal: true}); err != nil {
		t.Fatalf("a late chunk of a finished run: %v", err)
	}
	if done, _ := st.GetBenchmarkRun(run.ID); done.State != "done" {
		t.Fatalf("a late chunk reopened the run: %s", done.State)
	}
	if err := st.ApplyBenchmarkStatus(node.ID, proto.BenchmarkStatus{ID: run.ID + 100, State: "running", DetailChunk: []byte("x")}); err == nil {
		t.Fatal("a chunk of a missing run was accepted")
	}
}

// The detail sink adds its warning while the agent's statuses keep merging
// theirs; neither write loses the other's codes.
func TestBenchmarkWarningsFromTheSinkAndStatusesBothSurvive(t *testing.T) {
	st := newTestStore(t)
	node, _, err := st.CreateNodePending("load-node", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.InTenant(DefaultTenantID).CreateBenchmarkRun(&BenchmarkRun{Name: "warnings", LoadOrigin: node.UUID}, BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for i := range 20 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			errs <- st.ApplyBenchmarkStatus(node.ID, proto.BenchmarkStatus{ID: run.ID, State: "running", Completed: i, Warnings: []string{proto.BenchmarkWarningWarmupUnsupported}})
		}()
		go func() {
			defer wg.Done()
			errs <- st.AddBenchmarkWarning(run.ID, proto.BenchmarkWarningDetailPartsMissing)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.GetBenchmarkRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var warnings []string
	if err := json.Unmarshal([]byte(got.Warnings), &warnings); err != nil || len(warnings) != 2 {
		t.Fatalf("warnings=%s", got.Warnings)
	}
	seen := map[string]bool{}
	for _, warning := range warnings {
		seen[warning] = true
	}
	if !seen[proto.BenchmarkWarningWarmupUnsupported] || !seen[proto.BenchmarkWarningDetailPartsMissing] {
		t.Fatalf("warnings=%s", got.Warnings)
	}
	if err := st.AddBenchmarkWarning(run.ID+100, proto.BenchmarkWarningDetailPartsMissing); err == nil {
		t.Fatal("a warning for a missing run was accepted")
	}
}

// The detail sink's own writes tell an open console: a prefix published or a
// warning added after the run ended is read without a refresh. A point that
// does not exist is reported, not taken as committed.
func TestBenchmarkDetailWritesPublishTheRun(t *testing.T) {
	st := newTestStore(t)
	run, err := st.InTenant(DefaultTenantID).CreateBenchmarkRun(&BenchmarkRun{Name: "events", LoadOrigin: "node", State: "done"}, BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InTenant(DefaultTenantID).UpsertBenchmarkPoint(&BenchmarkPoint{RunID: run.ID, Seq: 1, State: "done"}); err != nil {
		t.Fatal(err)
	}
	sub := st.Bus.Subscribe(8, "benchmark")
	defer sub.Close()
	expect := func(reason string) {
		t.Helper()
		select {
		case event := <-sub.C():
			if event.Key != fmt.Sprint(run.ID) || event.Reason != reason {
				t.Fatalf("event %+v, want %s of run %d", event, reason, run.ID)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no %s event", reason)
		}
	}
	if err := st.SetBenchmarkPointDetail(run.TenantID, run.ID, 1, "/data/benchmark-artifacts/run-1-point-1-x.jsonl.gz"); err != nil {
		t.Fatal(err)
	}
	expect("detail")
	if err := st.AddBenchmarkWarning(run.ID, proto.BenchmarkWarningDetailPartsMissing); err != nil {
		t.Fatal(err)
	}
	expect("warning")
	if err := st.SetBenchmarkPointDetail(run.TenantID, run.ID, 2, "/elsewhere"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a missing point: %v", err)
	}
	select {
	case event := <-sub.C():
		t.Fatalf("a failed write published %+v", event)
	case <-time.After(100 * time.Millisecond):
	}
}
