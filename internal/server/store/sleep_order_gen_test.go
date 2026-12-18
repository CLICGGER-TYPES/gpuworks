package store

import (
	"encoding/json"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
)

// Sleep and wake orders monotonically increment DesiredSleepGen on both the
// instance column and spec.SleepGen, keep multi-node ranks in lockstep, ignore
// stale generation reports and stale rollbacks, and preserve DesiredSleepGen on
// a matching rollback so it matches ObservedSleepGen.
func TestSleepOrderGenerationMonotonicityAndRollback(t *testing.T) {
	st := newTestStore(t)
	defer st.Close()
	node, err := st.RegisterNode("sleep-gen-node", HashToken("token"), "sleep-gen-node")
	if err != nil {
		t.Fatal(err)
	}
	dep, err := st.CreateDeployment(&Deployment{
		ModelID: 1, NodeID: node.ID, Name: "sleep-gen", ServedName: "sleep-gen",
		Engine: "vllm", Sleepable: true, State: DeployActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	rawSpec := func(uuid string, headless bool, rank int) string {
		b, err := json.Marshal(proto.InstanceDesiredState{
			UUID: uuid, DesiredState: "running", Sleepable: true,
			DistGroup: "g1", DistAttempt: 1, NNodes: 2, NodeRank: rank, Headless: headless,
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	leader, err := st.CreateInstance(&Instance{
		UUID: "gen-leader", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning,
		DistGroup: "g1", DistAttempt: 1, NNodes: 2, NodeRank: 0, Headless: false,
		DesiredStateJSON: rawSpec("gen-leader", false, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	follower, err := st.CreateInstance(&Instance{
		UUID: "gen-follower", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning,
		DistGroup: "g1", DistAttempt: 1, NNodes: 2, NodeRank: 1, Headless: true,
		DesiredStateJSON: rawSpec("gen-follower", true, 1),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Order 1: sleep L1 -> gen 1 on both ranks.
	if err := st.OrderDeploymentSleep(dep.ID, 1, proto.SleepModeWait); err != nil {
		t.Fatal(err)
	}
	for _, uuid := range []string{leader.UUID, follower.UUID} {
		got, err := st.InstanceByUUID(uuid)
		if err != nil {
			t.Fatal(err)
		}
		spec, err := got.DesiredState()
		if err != nil {
			t.Fatal(err)
		}
		if got.DesiredSleepGen != 1 || spec.SleepGen != 1 || spec.DesiredSleep != 1 {
			t.Fatalf("%s after sleep 1: col=%d spec.gen=%d spec.level=%d, want 1/1/1", uuid, got.DesiredSleepGen, spec.SleepGen, spec.DesiredSleep)
		}
	}

	// Changing only SleepMode does not advance DesiredSleepGen.
	if err := st.OrderDeploymentSleep(dep.ID, 1, proto.SleepModeAbort); err != nil {
		t.Fatal(err)
	}
	gotLeader, _ := st.InstanceByUUID(leader.UUID)
	if gotLeader.DesiredSleepGen != 1 {
		t.Fatalf("mode-only change bumped DesiredSleepGen to %d, want 1", gotLeader.DesiredSleepGen)
	}

	// Agent reports gen 1 sleep landed.
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{
		UUID: leader.UUID, State: proto.InstRunning, SleepLevel: 1, SleepGen: 1,
	}); err != nil {
		t.Fatal(err)
	}
	gotLeader, _ = st.InstanceByUUID(leader.UUID)
	if gotLeader.ObservedSleepGen != 1 || gotLeader.SleepLevel != 1 {
		t.Fatalf("after gen 1 report: observed=%d level=%d, want 1/1", gotLeader.ObservedSleepGen, gotLeader.SleepLevel)
	}

	// Order 2: wake -> gen 2; Order 3: sleep -> gen 3.
	if err := st.OrderDeploymentSleep(dep.ID, 0, proto.SleepModeWait); err != nil {
		t.Fatal(err)
	}
	if err := st.OrderDeploymentSleep(dep.ID, 2, proto.SleepModeWait); err != nil {
		t.Fatal(err)
	}
	gotLeader, _ = st.InstanceByUUID(leader.UUID)
	if gotLeader.DesiredSleepGen != 3 || gotLeader.ObservedSleepGen != 1 {
		t.Fatalf("after gen 3 order: desired=%d observed=%d, want 3/1", gotLeader.DesiredSleepGen, gotLeader.ObservedSleepGen)
	}

	// A stale failure report from gen 2 must NOT roll back gen 3.
	wakeTarget := 0
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{
		UUID: leader.UUID, State: proto.InstRunning, SleepLevel: 1, SleepTarget: &wakeTarget, SleepGen: 2,
		Phase: proto.PhaseSleep, Message: "stale gen 2 wake failure",
	}); err != nil {
		t.Fatal(err)
	}
	gotLeader, _ = st.InstanceByUUID(leader.UUID)
	gotDep, _ := st.GetDeployment(dep.ID)
	if gotLeader.SleepIntent() != 2 || gotLeader.DesiredSleepGen != 3 || gotDep.DesiredSleep != 2 {
		t.Fatalf("stale gen 2 rollback mutated gen 3: intent=%d gen=%d dep=%d", gotLeader.SleepIntent(), gotLeader.DesiredSleepGen, gotDep.DesiredSleep)
	}
	if gotLeader.ObservedSleepGen != 2 {
		t.Fatalf("observed_sleep_gen = %d, want 2", gotLeader.ObservedSleepGen)
	}

	// An even older gen 1 report must not regress ObservedSleepGen or SleepLevel.
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{
		UUID: leader.UUID, State: proto.InstRunning, SleepLevel: 0, SleepGen: 1,
	}); err != nil {
		t.Fatal(err)
	}
	gotLeader, _ = st.InstanceByUUID(leader.UUID)
	if gotLeader.ObservedSleepGen != 2 || gotLeader.SleepLevel != 1 {
		t.Fatalf("stale gen 1 regressed state: observed=%d level=%d, want 2/1", gotLeader.ObservedSleepGen, gotLeader.SleepLevel)
	}

	// A matching failure report for gen 3 rolls back intent to 1 and keeps gen 3
	// so DesiredSleepGen == ObservedSleepGen == 3.
	sleepTarget := 2
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{
		UUID: leader.UUID, State: proto.InstRunning, SleepLevel: 1, SleepTarget: &sleepTarget, SleepGen: 3,
		Phase: proto.PhaseSleep, Message: "sleep L2 failed",
	}); err != nil {
		t.Fatal(err)
	}
	gotLeader, _ = st.InstanceByUUID(leader.UUID)
	gotFollower, _ := st.InstanceByUUID(follower.UUID)
	if gotLeader.SleepIntent() != 1 || gotLeader.DesiredSleepGen != 3 || gotLeader.ObservedSleepGen != 3 {
		t.Fatalf("after matching gen 3 rollback: intent=%d desiredGen=%d observedGen=%d, want 1/3/3",
			gotLeader.SleepIntent(), gotLeader.DesiredSleepGen, gotLeader.ObservedSleepGen)
	}
	if gotFollower.SleepIntent() != 1 || gotFollower.DesiredSleepGen != 3 {
		t.Fatalf("follower after matching gen 3 rollback: intent=%d desiredGen=%d, want 1/3",
			gotFollower.SleepIntent(), gotFollower.DesiredSleepGen)
	}
}

// ApplyInstanceProgress must defer a progress report when the row carries a
// non-zero observed_sleep_gen so the full UpdateInstanceStatusFromNode path
// resets observed_sleep_gen to 0 and publishes the sleep change.
func TestApplyInstanceProgressDefersNonZeroObservedSleepGen(t *testing.T) {
	st := newTestStore(t)
	defer st.Close()
	node, err := st.RegisterNode("prog-gen-node", HashToken("t"), "prog-gen-node")
	if err != nil {
		t.Fatal(err)
	}
	dep, err := st.CreateDeployment(&Deployment{
		ModelID: 1, NodeID: node.ID, Name: "prog-gen", ServedName: "prog-gen",
		Engine: "vllm", Sleepable: true, State: DeployActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateInstance(&Instance{
		UUID: "prog-gen-inst", DeploymentID: dep.ID, NodeID: node.ID,
		State: proto.InstStarting, Phase: proto.PhaseHealthCheck,
		SleepLevel: 0, ObservedSleepGen: 2,
	}); err != nil {
		t.Fatal(err)
	}

	report := proto.InstanceStatus{
		UUID: "prog-gen-inst", State: proto.InstStarting, Phase: proto.PhaseHealthCheck,
		Message: "still loading",
	}
	unapplied, err := st.ApplyInstanceProgress(node.ID, []proto.InstanceStatus{report})
	if err != nil {
		t.Fatal(err)
	}
	if len(unapplied) != 1 || unapplied[0].UUID != report.UUID {
		t.Fatalf("ApplyInstanceProgress unapplied = %+v, want deferred report for non-zero observed_sleep_gen", unapplied)
	}
	// Full path resets observed_sleep_gen to 0.
	if err := st.UpdateInstanceStatusFromNode(node.ID, report); err != nil {
		t.Fatal(err)
	}
	got, err := st.InstanceByUUID("prog-gen-inst")
	if err != nil {
		t.Fatal(err)
	}
	if got.ObservedSleepGen != 0 {
		t.Fatalf("after full path: ObservedSleepGen = %d, want 0", got.ObservedSleepGen)
	}
}
