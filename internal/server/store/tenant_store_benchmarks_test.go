package store

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/benchqueue"
)

// Run with the tag that compiles the dynamic check in, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestTenantBenchmark' ./internal/server/store/

// Benchmark runs are tenant data and their points the runs' (ADR 0099
// decisions 1 and 2): a tenant lists, reads, cancels and deletes only its
// own runs, a run of another tenant reads as missing by its id and so do its
// points, while the flows that drive every tenant's runs (agent reports,
// the curve writer, the admission loop) find them across tenants and write
// a run's points in its tenant.
func TestTenantBenchmarkRunsStayInTheirTenant(t *testing.T) {
	st := newTestStore(t)
	first, second := st.InTenant(DefaultTenantID), secondTenant(t, st)
	alice, _, err := first.CreateExternalUser("alice", "acme", "corp:1")
	if err != nil {
		t.Fatal(err)
	}
	carol, _, err := second.CreateExternalUser("carol", "acme", "corp:9")
	if err != nil {
		t.Fatal(err)
	}
	mine, err := first.CreateBenchmarkRun(&BenchmarkRun{Name: "mine", LoadOrigin: "node-a", State: "running", CreatedBy: alice.ID}, BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := second.CreateBenchmarkRun(&BenchmarkRun{Name: "theirs", LoadOrigin: "server", State: "running", CreatedBy: carol.ID}, BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	if mine.TenantID != DefaultTenantID || theirs.TenantID != 2 {
		t.Fatalf("runs created in tenants %d and %d", mine.TenantID, theirs.TenantID)
	}
	for _, c := range []struct {
		h          *TenantStore
		own, other *BenchmarkRun
	}{{first, mine, theirs}, {second, theirs, mine}} {
		if err := c.h.UpsertBenchmarkPoint(&BenchmarkPoint{RunID: c.own.ID, Seq: 1, Concurrency: 2, State: "done"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		h          *TenantStore
		own, other *BenchmarkRun
	}{{first, mine, theirs}, {second, theirs, mine}} {
		tenant := c.h.Tenant()
		runs, _, err := c.h.BenchmarkRunPage(BenchmarkRunFilter{}, 0, 200)
		if err != nil || len(runs) != 1 || runs[0].ID != c.own.ID {
			t.Fatalf("tenant %d lists %+v (%v), want only run %d", tenant, runs, err, c.own.ID)
		}
		if n, err := c.h.CountActiveBenchmarkRuns(); err != nil || n != 1 {
			t.Fatalf("tenant %d counts %d active runs (%v), want 1", tenant, n, err)
		}
		if points, err := c.h.ListBenchmarkPoints(c.own.ID); err != nil || len(points) != 1 {
			t.Fatalf("tenant %d lists its points %+v (%v)", tenant, points, err)
		}
		if _, err := c.h.GetBenchmarkRun(c.other.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("tenant %d reads the other tenant's run: %v", tenant, err)
		}
		if points, err := c.h.ListBenchmarkPoints(c.other.ID); err != nil || len(points) != 0 {
			t.Fatalf("tenant %d lists the other tenant's points %+v (%v)", tenant, points, err)
		}
		if _, err := c.h.GetBenchmarkPoint(c.other.ID, 1); !errors.Is(err, ErrNotFound) {
			t.Fatalf("tenant %d reads the other tenant's point: %v", tenant, err)
		}
		if err := c.h.UpsertBenchmarkPoint(&BenchmarkPoint{RunID: c.other.ID, Seq: 2}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("tenant %d writes a point of the other tenant's run: %v", tenant, err)
		}
		if err := c.h.CancelBenchmarkRun(c.other.ID, "canceled by user"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("tenant %d cancels the other tenant's run: %v", tenant, err)
		}
		if err := c.h.DeleteBenchmarkRun(c.other.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("tenant %d deletes the other tenant's run: %v", tenant, err)
		}
	}
	if run, err := second.GetBenchmarkRun(theirs.ID); err != nil || run.State != "running" {
		t.Fatalf("tenant 2's run after tenant 1's cancel = %+v (%v)", run, err)
	}

	// The executor's report and the curve writer name a run of tenant 2 by
	// id and write its points in tenant 2.
	point, _ := json.Marshal(proto.BenchmarkPointResult{Seq: 2, Concurrency: 4, State: "done", OutputTput: 10})
	if err := st.ApplyBenchmarkStatus(0, proto.BenchmarkStatus{ID: theirs.ID, State: "running", Point: point}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendBenchmarkCurveSample(theirs.ID, 3, time.Now().UTC(), BenchmarkCurveSample{}); err != nil {
		t.Fatal(err)
	}
	if points, err := second.ListBenchmarkPoints(theirs.ID); err != nil || len(points) != 3 {
		t.Fatalf("tenant 2's points after the report and the curve = %+v (%v), want 3", points, err)
	}
	if points, err := first.ListBenchmarkPoints(theirs.ID); err != nil || len(points) != 0 {
		t.Fatalf("tenant 1 lists tenant 2's points %+v (%v)", points, err)
	}
	if open, err := st.ActiveBenchmarkRuns(); err != nil || len(open) != 2 {
		t.Fatalf("open runs across tenants = %+v (%v), want both", open, err)
	}
	if err := second.CancelBenchmarkRun(theirs.ID, "canceled by user"); err != nil {
		t.Fatal(err)
	}
	if err := second.DeleteBenchmarkRun(theirs.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := second.GetBenchmarkRun(theirs.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("tenant 2's deleted run reads %v", err)
	}
	if run, err := first.GetBenchmarkRun(mine.ID); err != nil || run.State != "running" {
		t.Fatalf("tenant 1's run after tenant 2 deleted its own = %+v (%v)", run, err)
	}
}

// The conflict check weighs a new run against every tenant's open runs, so
// a run of one tenant holds back another tenant's on the same load origin,
// but neither the refusal nor the queue names a run of another tenant: it
// carries the kind and count, without the run's id or name (ADR 0099
// decision 6). A tenant's own blocker is named as before.
func TestTenantBenchmarkConflictsNameOnlyTheTenantsRuns(t *testing.T) {
	st := newTestStore(t)
	first, second := st.InTenant(DefaultTenantID), secondTenant(t, st)
	held, err := first.CreateBenchmarkRun(&BenchmarkRun{Name: "first-server", LoadOrigin: "server"}, BenchmarkConflictRefuse)
	if err != nil || held.State != "pending" {
		t.Fatalf("first run = %+v (%v)", held, err)
	}

	_, err = second.CreateBenchmarkRun(&BenchmarkRun{Name: "second-server", LoadOrigin: "server"}, BenchmarkConflictRefuse)
	var conflict *BenchmarkConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("tenant 2's run on the busy origin = %v, want a conflict", err)
	}
	if b := conflict.Standing.Blockers[0]; b.RunID != 0 || b.RunName != "" || b.Kind != benchqueue.KindLoadOrigin || conflict.Conflicts != 1 {
		t.Fatalf("tenant 2 is told %+v (%d conflicts), want the kind without tenant 1's run", b, conflict.Conflicts)
	}

	_, err = first.CreateBenchmarkRun(&BenchmarkRun{Name: "first-again", LoadOrigin: "server"}, BenchmarkConflictRefuse)
	if !errors.As(err, &conflict) {
		t.Fatalf("tenant 1's second run = %v, want a conflict", err)
	}
	if b := conflict.Standing.Blockers[0]; b.RunID != held.ID || b.RunName != "first-server" {
		t.Fatalf("tenant 1 is told %+v, want its own run %d named", b, held.ID)
	}

	queued, err := second.CreateBenchmarkRun(&BenchmarkRun{Name: "second-queued", LoadOrigin: "server"}, BenchmarkConflictQueue)
	if err != nil || queued.State != "queued" {
		t.Fatalf("queued = %+v (%v)", queued, err)
	}
	view, err := second.BenchmarkQueueView()
	if err != nil {
		t.Fatal(err)
	}
	standing, ok := view.Standing(queued.ID)
	if !ok || len(standing.Blockers) != 1 || standing.Blockers[0].RunID != 0 || standing.Blockers[0].RunName != "" {
		t.Fatalf("tenant 2's queued run stands %+v (%v), want tenant 1's run unnamed", standing, ok)
	}
	mineQueued, err := first.CreateBenchmarkRun(&BenchmarkRun{Name: "first-queued", LoadOrigin: "server"}, BenchmarkConflictQueue)
	if err != nil {
		t.Fatal(err)
	}
	view, err = first.BenchmarkQueueView()
	if err != nil {
		t.Fatal(err)
	}
	if standing, ok := view.Standing(mineQueued.ID); !ok || standing.Blockers[0].RunID != held.ID || standing.Blockers[0].RunName != "first-server" {
		t.Fatalf("tenant 1's queued run stands %+v (%v), want its own run named", standing, ok)
	}
	if n, err := st.CountQueuedBenchmarkRuns(); err != nil || n != 2 {
		t.Fatalf("queued across tenants = %d (%v), want 2", n, err)
	}
	if n, err := second.CountQueuedBenchmarkRuns(); err != nil || n != 1 {
		t.Fatalf("tenant 2's queued = %d (%v), want 1", n, err)
	}
}
