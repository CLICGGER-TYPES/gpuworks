package controller

import (
	"context"
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// recordedOutput is the server's ingested instance output as the
// controller reads it, with every read recorded.
type recordedOutput struct {
	lines map[string][]string
	reads []string
}

func (o *recordedOutput) LastOutput(instanceUUID string, lines int) []string {
	o.reads = append(o.reads, instanceUUID)
	out := o.lines[instanceUUID]
	if len(out) > lines {
		out = out[len(out)-lines:]
	}
	return out
}

// A multi-node leader that ran out of its start timeout while its follower
// sat "running" fails the generation with the follower's last lines on the
// failure: the line that explains the stuck group is on the other rank
// (GWKS-590, ADR 0057 2026-12-02 revision).
func TestAGenerationFailedDuringStartupCarriesTheOtherRanksOutput(t *testing.T) {
	st, dep, nodes, rows := groupFixture(t, "startup_peers", store.Deployment{}, [2]string{proto.InstStarting, proto.InstRunning})
	if err := st.SetInstanceFailed(rows[0].UUID, proto.RuntimeFailure{Code: proto.ErrorEngineHealthTimeout, Phase: proto.PhaseHealthCheck, Evidence: []string{"vLLM is using nccl==2.31.2"}}, "health check timed out"); err != nil {
		t.Fatal(err)
	}
	hub := &distributedTestHub{online: map[string]bool{nodes[0].UUID: true, nodes[1].UUID: true}, updates: map[string][]proto.StateUpdate{}}
	output := &recordedOutput{lines: map[string][]string{
		rows[0].UUID: {"leader line"},
		rows[1].UUID: {"older", "world_size=2 rank=1", "SymmMemCommunicator: Device capability 8.6 not supported", "FlashInfer All Reduce is disabled"},
	}}
	c := New(st, hub, nil)
	c.Retries().Set(0, 3)
	c.Configure(WithInstanceViews(nil, output))
	if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
		t.Fatal(err)
	}
	leader, _ := st.InstanceByUUID(rows[0].UUID)
	f := leader.Failure()
	// The leader failed by itself: its failure is its agent's report.
	if leader.State != proto.InstFailed || f == nil || f.Code != proto.ErrorEngineHealthTimeout {
		t.Fatalf("leader = %s %+v", leader.State, f)
	}
	want := []proto.PeerOutput{{Rank: 1, Node: nodes[1].DisplayName(), Evidence: []string{"world_size=2 rank=1", "SymmMemCommunicator: Device capability 8.6 not supported", "FlashInfer All Reduce is disabled"}}}
	if !reflect.DeepEqual(f.Peers, want) {
		t.Fatalf("peers = %+v, want %+v", f.Peers, want)
	}
	if !reflect.DeepEqual(f.Evidence, []string{"vLLM is using nccl==2.31.2"}) {
		t.Fatalf("the leader's own evidence changed: %q", f.Evidence)
	}
	// The failing rank's own output is its evidence already; only the
	// other ranks are read, once each, and a later pass reads nothing.
	if !reflect.DeepEqual(output.reads, []string{rows[1].UUID}) {
		t.Fatalf("reads = %v, want the follower once", output.reads)
	}
	if follower, _ := st.InstanceByUUID(rows[1].UUID); follower.State != proto.InstRemoving {
		t.Fatalf("follower = %s, want removing", follower.State)
	}
	if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
		t.Fatal(err)
	}
	if len(output.reads) != 1 {
		t.Fatalf("a later pass read again: %v", output.reads)
	}
}

// A follower that fails during startup ends the generation through
// checkGeneration: the failure, reported on the leader as the follower's,
// carries the leader's last lines.
func TestAFollowerFailedDuringStartupCarriesTheLeadersOutput(t *testing.T) {
	st, dep, nodes, rows := groupFixture(t, "follower_peers", store.Deployment{}, [2]string{proto.InstStarting, proto.InstStarting})
	if err := st.SetInstanceFailed(rows[1].UUID, proto.RuntimeFailure{Code: proto.ErrorWorkerReadinessTimeout, Phase: proto.PhaseHealthCheck}, "headless worker readiness timed out"); err != nil {
		t.Fatal(err)
	}
	hub := &distributedTestHub{online: map[string]bool{nodes[0].UUID: true, nodes[1].UUID: true}, updates: map[string][]proto.StateUpdate{}}
	output := &recordedOutput{lines: map[string][]string{rows[0].UUID: {"pynccl.py:148 vLLM is using nccl==2.31.2"}}}
	c := New(st, hub, nil)
	c.Retries().Set(0, 3)
	c.Configure(WithInstanceViews(nil, output))
	if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
		t.Fatal(err)
	}
	leader, _ := st.InstanceByUUID(rows[0].UUID)
	f := leader.Failure()
	if leader.State != proto.InstFailed || f == nil || f.Code != proto.ErrorWorkerReadinessTimeout || f.Rank == nil || *f.Rank != 1 {
		t.Fatalf("leader = %s %+v", leader.State, f)
	}
	want := []proto.PeerOutput{{Rank: 0, Node: nodes[0].DisplayName(), Evidence: []string{"pynccl.py:148 vLLM is using nccl==2.31.2"}}}
	if !reflect.DeepEqual(f.Peers, want) || !reflect.DeepEqual(output.reads, []string{rows[0].UUID}) {
		t.Fatalf("peers = %+v reads %v, want %+v", f.Peers, output.reads, want)
	}
}

// A generation that fails while serving, or for a reason no rank printed
// (a rank gone, a node offline), reads no output: the read is for startup
// failures only.
func TestAGenerationFailedWhileServingReadsNoOutput(t *testing.T) {
	st, dep, nodes, rows := groupFixture(t, "serving_peers", store.Deployment{}, [2]string{proto.InstRunning, proto.InstRunning})
	if err := st.SetInstanceFailed(rows[1].UUID, proto.RuntimeFailure{Code: proto.ErrorContainerExited, Phase: proto.PhaseServing}, "container exited while running"); err != nil {
		t.Fatal(err)
	}
	hub := &distributedTestHub{online: map[string]bool{nodes[0].UUID: true, nodes[1].UUID: true}, updates: map[string][]proto.StateUpdate{}}
	output := &recordedOutput{lines: map[string][]string{rows[0].UUID: {"leader line"}}}
	c := New(st, hub, nil)
	c.Retries().Set(0, 3)
	c.Configure(WithInstanceViews(nil, output))
	if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
		t.Fatal(err)
	}
	leader, _ := st.InstanceByUUID(rows[0].UUID)
	if f := leader.Failure(); leader.State != proto.InstFailed || f == nil || f.Peers != nil {
		t.Fatalf("leader = %s %+v", leader.State, f)
	}
	if len(output.reads) != 0 {
		t.Fatalf("a serving failure read output: %v", output.reads)
	}
}
