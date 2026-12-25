package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// GWKS-719: only the server commits a detail reference. The detail path in a
// point result an agent reports is not stored (no agent fills it; the sink
// commits an agent-started run's detail after publishing it), and a later
// agent point does not clear what the sink committed. A server-started run's
// point result, from the leader's own executor (node 0), keeps the name its
// writer gave, and an agent's report of such a run is refused (ADR 0118
// decision 16).
//
//	go test -run '^TestOnlyTheServerCommitsADetailReference$' ./internal/server/store/
func TestOnlyTheServerCommitsADetailReference(t *testing.T) {
	st := newTestStore(t)
	node, _, err := st.CreateNodePending("load-node", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	point := func(run uint, detail string) json.RawMessage {
		raw, err := json.Marshal(proto.BenchmarkPointResult{Seq: 1, State: "done", Success: 1, DetailPath: detail})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	name := func(run uint) string { return fmt.Sprintf("run-%d-point-1-%s.jsonl.gz", run, strings.Repeat("a", 64)) }
	stored := func(run uint) string {
		t.Helper()
		p, err := st.GetBenchmarkPoint(run, 1)
		if err != nil {
			t.Fatal(err)
		}
		return p.DetailPath
	}

	agentRun, err := st.InTenant(DefaultTenantID).CreateBenchmarkRun(&BenchmarkRun{Name: "agent", LoadOrigin: node.UUID, KeepDetail: true}, BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyBenchmarkStatus(node.ID, proto.BenchmarkStatus{ID: agentRun.ID, State: "running", PointIndex: 1, Point: point(agentRun.ID, name(agentRun.ID+1))}); err != nil {
		t.Fatal(err)
	}
	if got := stored(agentRun.ID); got != "" {
		t.Fatalf("an agent's point result committed detail_path %q", got)
	}
	if err := st.SetBenchmarkPointDetail(agentRun.TenantID, agentRun.ID, 1, name(agentRun.ID)); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyBenchmarkStatus(node.ID, proto.BenchmarkStatus{ID: agentRun.ID, State: "running", PointIndex: 1, Point: point(agentRun.ID, "/elsewhere/benchmark-artifacts/x")}); err != nil {
		t.Fatal(err)
	}
	if got := stored(agentRun.ID); got != name(agentRun.ID) {
		t.Fatalf("a later agent point changed the sink's reference to %q", got)
	}
	if err := st.ApplyBenchmarkStatus(node.ID, proto.BenchmarkStatus{ID: agentRun.ID, State: "running", PointIndex: 1, Point: point(agentRun.ID, "")}); err != nil {
		t.Fatal(err)
	}
	if got := stored(agentRun.ID); got != name(agentRun.ID) {
		t.Fatalf("a later agent point without detail cleared the sink's reference to %q", got)
	}

	serverRun, err := st.InTenant(DefaultTenantID).CreateBenchmarkRun(&BenchmarkRun{Name: "server", LoadOrigin: "server", KeepDetail: true}, BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyBenchmarkStatus(0, proto.BenchmarkStatus{ID: serverRun.ID, State: "running", PointIndex: 1, Point: point(serverRun.ID, name(serverRun.ID))}); err != nil {
		t.Fatal(err)
	}
	if got := stored(serverRun.ID); got != name(serverRun.ID) {
		t.Fatalf("the server executor's point result stored %q, want %q", got, name(serverRun.ID))
	}
	// A server-started run has no agent executor, so an agent's report naming
	// it is refused whole: its point, carrying the fixed name, another digest
	// or no detail, never replaces the name the writer committed.
	for _, wire := range []string{fmt.Sprintf("run-%d-point-1.jsonl.gz", serverRun.ID), fmt.Sprintf("run-%d-point-1-%s.jsonl.gz", serverRun.ID, strings.Repeat("c", 64)), ""} {
		err := st.ApplyBenchmarkStatus(node.ID, proto.BenchmarkStatus{ID: serverRun.ID, State: "running", PointIndex: 1, Point: point(serverRun.ID, wire)})
		var refused *messages.ProductError
		if !errors.As(err, &refused) || refused.Code() != messages.ErrorBenchmarkStatusNodeMismatch || refused.Params()["run"] != serverRun.ID {
			t.Fatalf("an agent's report of a server-started run (detail %q) = %v, want %s for run %d", wire, err, messages.ErrorBenchmarkStatusNodeMismatch, serverRun.ID)
		}
		if got := stored(serverRun.ID); got != name(serverRun.ID) {
			t.Fatalf("an agent's report of a server-started run changed detail_path to %q", got)
		}
	}
}

// The other point write, the one that keeps a canceled run's final point
// over its running placeholder, follows the same rule: an agent's canceled
// point leaves the reference the sink committed, the server executor's
// carries the name its writer gave (ADR 0118 decision 16).
//
//	go test -run '^TestACanceledPointKeepsOnlyTheServersDetailReference$' ./internal/server/store/
func TestACanceledPointKeepsOnlyTheServersDetailReference(t *testing.T) {
	st := newTestStore(t)
	node, _, err := st.CreateNodePending("load-node", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	result := func(state, detail string) json.RawMessage {
		raw, err := json.Marshal(proto.BenchmarkPointResult{Seq: 1, State: state, Success: 1, DetailPath: detail})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	name := func(run uint) string { return fmt.Sprintf("run-%d-point-1-%s.jsonl.gz", run, strings.Repeat("b", 64)) }
	for _, tc := range []struct {
		origin string
		nodeID uint
		sink   bool // the sink committed a reference before the cancel
		wire   func(run uint) string
		want   func(run uint) string
	}{
		{origin: node.UUID, nodeID: node.ID, sink: true, wire: func(uint) string { return "/elsewhere/benchmark-artifacts/x" }, want: name},
		{origin: node.UUID, nodeID: node.ID, sink: true, wire: func(uint) string { return "" }, want: name},
		{origin: "server", wire: name, want: name},
	} {
		run, err := st.InTenant(DefaultTenantID).CreateBenchmarkRun(&BenchmarkRun{Name: "canceled " + tc.origin, LoadOrigin: tc.origin, KeepDetail: true}, BenchmarkConflictStart)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.ApplyBenchmarkStatus(tc.nodeID, proto.BenchmarkStatus{ID: run.ID, State: "running", PointIndex: 1, Point: result("running", "")}); err != nil {
			t.Fatal(err)
		}
		if tc.sink {
			if err := st.SetBenchmarkPointDetail(run.TenantID, run.ID, 1, name(run.ID)); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.InTenant(DefaultTenantID).CancelBenchmarkRun(run.ID, "test"); err != nil {
			t.Fatal(err)
		}
		if err := st.ApplyBenchmarkStatus(tc.nodeID, proto.BenchmarkStatus{ID: run.ID, State: "canceled", PointIndex: 1, Point: result("canceled", tc.wire(run.ID))}); err != nil {
			t.Fatal(err)
		}
		p, err := st.GetBenchmarkPoint(run.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if p.State != "canceled" || p.DetailPath != tc.want(run.ID) {
			t.Fatalf("origin %s wire %q: point state=%q detail_path=%q, want canceled %q", tc.origin, tc.wire(run.ID), p.State, p.DetailPath, tc.want(run.ID))
		}
	}
}
