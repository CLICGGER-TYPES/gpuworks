package planning

import (
	"encoding/json"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// GWKS-999 regression: even when a caller bypasses OrderSleep and writes a
// sleep order directly while a wake is in flight, a stale pre-wake sleep report
// carrying an older command generation must NOT be treated as confirming the
// new sleep order. The card retains the full claim, the co-tenant cannot wake
// onto it, and only once the agent confirms the current generation does the
// card open for the co-tenant.
func TestBypassingOrderSleepCannotLeaveTwoDeploymentsAwakeOnOneCard(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "sleep-gen-gwks-999"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	node, err := st.RegisterNode("gen-node", store.HashToken("t"), "gen-node")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateNodeStatus(node.UUID, proto.NodeStatus{
		GPUs: []proto.GPUInfo{{Index: 0, UUID: "GPU-0", Name: "L40S", MemoryTotalBytes: 48 << 30, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	node, err = st.NodeWithGPUs(node.UUID)
	if err != nil {
		t.Fatal(err)
	}
	model, err := st.UpsertModel(&store.Model{Name: "m-24g", Source: "huggingface", SourceID: "org/m-24g", WeightBytes: 24 << 30, Dtype: "bfloat16"})
	if err != nil {
		t.Fatal(err)
	}
	makeDep := func(name, instUUID string) (*store.Deployment, *store.Instance) {
		dep, err := createDeployment(st, &store.Deployment{
			ModelID: model.ID, NodeID: node.ID, Name: name, ServedName: name,
			Engine: "vllm", Sleepable: true, State: store.DeployActive,
			YieldPolicy: yieldpolicy.TimeSlice, IdleSec: 30, MaxServeSec: 120,
			QuickParams: `{"gpu_memory_utilization":0.7}`,
		})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(proto.InstanceDesiredState{
			UUID: instUUID, Engine: "vllm", DesiredState: "running", Sleepable: true, GPUIndexes: []int{0},
		})
		inst, err := st.CreateInstance(&store.Instance{
			UUID: instUUID, DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning,
			GPUIndexes: "[0]", DesiredStateJSON: string(raw),
		})
		if err != nil {
			t.Fatal(err)
		}
		return dep, inst
	}

	depA, instA := makeDep("dep-a", "inst-a")
	depB, instB := makeDep("dep-b", "inst-b")

	// Step 1: Put both a and b to sleep (gen 1) and have the modern agent echo gen 1.
	for _, tc := range []struct {
		dep  *store.Deployment
		uuid string
	}{{depA, instA.UUID}, {depB, instB.UUID}} {
		if err := st.OrderDeploymentSleep(tc.dep.ID, 1, proto.SleepModeWait); err != nil {
			t.Fatal(err)
		}
		if err := st.UpdateInstanceStatus(proto.InstanceStatus{
			UUID: tc.uuid, State: proto.InstRunning, SleepLevel: 1, SleepGen: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Step 2: Wake b (gen 2). b's agent is disconnected / stalled and does NOT report.
	if err := st.OrderDeploymentSleep(depB.ID, 0, proto.SleepModeWait); err != nil {
		t.Fatal(err)
	}

	// Step 3: Bypass planning.OrderSleep and directly order b to sleep (gen 3).
	// b now has DesiredSleep=1, DesiredSleepGen=3, SleepLevel=1, ObservedSleepGen=1.
	if err := st.OrderDeploymentSleep(depB.ID, 1, proto.SleepModeWait); err != nil {
		t.Fatal(err)
	}
	bRow, err := st.InstanceByUUID(instB.UUID)
	if err != nil {
		t.Fatal(err)
	}
	if bRow.DesiredSleepGen != 3 || bRow.ObservedSleepGen != 1 || bRow.SleepLevel != 1 {
		t.Fatalf("b state = desiredGen=%d observedGen=%d level=%d, want 3/1/1", bRow.DesiredSleepGen, bRow.ObservedSleepGen, bRow.SleepLevel)
	}
	if chargesResidue(st, bRow) {
		t.Fatal("stale gen 1 sleep report was treated as confirming gen 3 sleep order")
	}

	// FleetCards must also charge b's full claim and mark the card switching.
	cards, err := NodeCards(st, node)
	if err != nil || len(cards) != 1 {
		t.Fatalf("NodeCards = %v err=%v", cards, err)
	}
	if !cards[0].Switching || cards[0].AwakeBytes == 0 {
		t.Fatalf("card with unconfirmed gen 3 sleep = %+v, want Switching=true and AwakeBytes>0", cards[0])
	}

	// Step 4: Try to wake a -> MUST be refused because b still holds the card!
	aRow, err := st.InstanceByUUID(instA.UUID)
	if err != nil {
		t.Fatal(err)
	}
	admitted, refused, err := AdmitWake(st, [][]store.Instance{{*aRow}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(admitted) != 0 || len(refused) != 1 {
		t.Fatalf("AdmitWake(a) while b gen 3 unconfirmed: admitted=%d refused=%d, want 0/1", len(admitted), len(refused))
	}

	// Step 5: b's agent recovers: first reports gen 2 wake landing (awake) -> a still refused.
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{
		UUID: instB.UUID, State: proto.InstRunning, SleepLevel: 0, SleepGen: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if admitted, refused, err := AdmitWake(st, [][]store.Instance{{*aRow}}, false); err != nil || len(admitted) != 0 || len(refused) != 1 {
		t.Fatalf("AdmitWake(a) after b gen 2 wake: admitted=%d refused=%d err=%v, want 0/1", len(admitted), len(refused), err)
	}

	// Step 6: b's agent executes gen 3 sleep and reports SleepLevel=1, SleepGen=3 -> NOW a is admitted!
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{
		UUID: instB.UUID, State: proto.InstRunning, SleepLevel: 1, SleepGen: 3,
	}); err != nil {
		t.Fatal(err)
	}
	bRow, _ = st.InstanceByUUID(instB.UUID)
	if !chargesResidue(st, bRow) {
		t.Fatal("confirmed gen 3 sleep did not charge residue")
	}
	if admitted, refused, err := AdmitWake(st, [][]store.Instance{{*aRow}}, false); err != nil || len(admitted) != 1 || len(refused) != 0 {
		t.Fatalf("AdmitWake(a) after b gen 3 landed: admitted=%d refused=%d err=%v, want 1/0", len(admitted), len(refused), err)
	}
}

// Legacy agents predating CapSleepOrderGen never echo SleepGen (ObservedSleepGen == 0)
// and continue to derive confirmed sleepers by SleepLevel under the compat rule.
func TestLegacyAgentWithoutSleepGenStillChargesResidue(t *testing.T) {
	st, _, dep := residueFixture(t, 40<<30, "bfloat16")
	if err := st.OrderDeploymentSleep(dep.ID, 1, proto.SleepModeWait); err != nil {
		t.Fatal(err)
	}
	// Legacy agent report: SleepGen == 0.
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{
		UUID: "residue-1", State: proto.InstRunning, SleepLevel: 1,
	}); err != nil {
		t.Fatal(err)
	}
	in, err := st.InstanceByUUID("residue-1")
	if err != nil {
		t.Fatal(err)
	}
	if in.DesiredSleepGen != 1 || in.ObservedSleepGen != 0 {
		t.Fatalf("legacy instance gens = %d/%d, want 1/0", in.DesiredSleepGen, in.ObservedSleepGen)
	}
	if !chargesResidue(st, in) {
		t.Fatal("legacy agent report (ObservedSleepGen==0) was not treated as confirmed sleeper")
	}
}

// Multi-node headless followers confirm their sleep generation from their
// running generation leader's ObservedSleepGen.
func TestMultiNodeFollowerConfirmsSleepGenFromLeader(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "sleep-gen-multinode"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	node, err := st.RegisterNode("mn-node", store.HashToken("t"), "mn-node")
	if err != nil {
		t.Fatal(err)
	}
	dep, err := createDeployment(st, &store.Deployment{
		ModelID: 1, NodeID: node.ID, Name: "mn-gen", ServedName: "mn-gen",
		Engine: "vllm", Sleepable: true, State: store.DeployActive, NNodes: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	specJSON := func(uuid string, headless bool) string {
		b, _ := json.Marshal(proto.InstanceDesiredState{
			UUID: uuid, DesiredState: "running", Sleepable: true, Headless: headless,
			DistGroup: "g1", DistAttempt: 1, NNodes: 2,
		})
		return string(b)
	}
	if _, err := st.CreateInstance(InstanceForGenTest{}.make(dep.ID, node.ID, "mn-leader", false, 0, specJSON("mn-leader", false))); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateInstance(InstanceForGenTest{}.make(dep.ID, node.ID, "mn-follower", true, 1, specJSON("mn-follower", true))); err != nil {
		t.Fatal(err)
	}

	if err := st.OrderDeploymentSleep(dep.ID, 1, proto.SleepModeWait); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{UUID: "mn-leader", State: proto.InstRunning, SleepLevel: 1, SleepGen: 1}); err != nil {
		t.Fatal(err)
	}
	follower, _ := st.InstanceByUUID("mn-follower")
	if !chargesResidue(st, follower) {
		t.Fatal("follower did not charge residue when leader confirmed gen 1")
	}

	// Wake (gen 2) then direct sleep (gen 3) without leader reporting yet.
	if err := st.OrderDeploymentSleep(dep.ID, 0, proto.SleepModeWait); err != nil {
		t.Fatal(err)
	}
	if err := st.OrderDeploymentSleep(dep.ID, 1, proto.SleepModeWait); err != nil {
		t.Fatal(err)
	}
	follower, _ = st.InstanceByUUID("mn-follower")
	if chargesResidue(st, follower) {
		t.Fatal("follower charged residue while leader had only confirmed gen 1 of gen 3")
	}
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{UUID: "mn-leader", State: proto.InstRunning, SleepLevel: 1, SleepGen: 3}); err != nil {
		t.Fatal(err)
	}
	follower, _ = st.InstanceByUUID("mn-follower")
	if !chargesResidue(st, follower) {
		t.Fatal("follower did not charge residue once leader confirmed gen 3")
	}
}

// FleetCards and NodeCards must mark a card Switching while a wake order's
// command generation has not yet been confirmed by the agent, symmetrically
// with an unconfirmed sleep order, and clear Switching once confirmed.
func TestFleetCardsSwitchingSymmetricForUnconfirmedWakeGen(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "sleep-gen-wake-switching"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	node, err := st.RegisterNode("wake-sw-node", store.HashToken("t"), "wake-sw-node")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateNodeStatus(node.UUID, proto.NodeStatus{
		GPUs: []proto.GPUInfo{{Index: 0, UUID: "GPU-ws-0", Name: "RTX 4090", MemoryTotalBytes: 24 << 30, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	node, err = st.NodeWithGPUs(node.UUID)
	if err != nil {
		t.Fatal(err)
	}
	dep, err := createDeployment(st, &store.Deployment{
		ModelID: 1, NodeID: node.ID, Name: "wake-sw", ServedName: "wake-sw",
		Engine: "vllm", Sleepable: true, State: store.DeployActive, Replicas: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(proto.InstanceDesiredState{UUID: "ws-inst", DesiredState: "running", Sleepable: true})
	if _, err := st.CreateInstance(&store.Instance{
		UUID: "ws-inst", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning,
		GPUIndexes: "[0]", DesiredStateJSON: string(raw),
	}); err != nil {
		t.Fatal(err)
	}
	// Gen 1 sleep lands, then gen 2 wake is ordered. Even if SleepLevel were
	// already 0 while ObservedSleepGen is still 1 (unconfirmed wake gen), both
	// FleetCards and NodeCards must report Switching=true.
	if err := st.OrderDeploymentSleep(dep.ID, 1, proto.SleepModeWait); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{UUID: "ws-inst", State: proto.InstRunning, SleepLevel: 1, SleepGen: 1}); err != nil {
		t.Fatal(err)
	}
	if err := st.OrderDeploymentSleep(dep.ID, 0, proto.SleepModeWait); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&store.Instance{}).Where("uuid = ?", "ws-inst").Update("sleep_level", 0).Error; err != nil {
		t.Fatal(err)
	}
	fleet, err := FleetCards(st, []store.Node{*node})
	if err != nil {
		t.Fatal(err)
	}
	if !fleet.Cards[node.ID][0].Switching {
		t.Fatal("FleetCards Switching=false while wake gen 2 is unconfirmed (observed gen 1)")
	}
	nodeCards, err := NodeCards(st, node)
	if err != nil {
		t.Fatal(err)
	}
	if !nodeCards[0].Switching {
		t.Fatal("NodeCards Switching=false while wake gen 2 is unconfirmed (observed gen 1)")
	}

	// Once agent confirms gen 2 awake, Switching clears.
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{UUID: "ws-inst", State: proto.InstRunning, SleepLevel: 0, SleepGen: 2}); err != nil {
		t.Fatal(err)
	}
	fleet, err = FleetCards(st, []store.Node{*node})
	if err != nil {
		t.Fatal(err)
	}
	if fleet.Cards[node.ID][0].Switching {
		t.Fatal("FleetCards Switching=true after wake gen 2 confirmed")
	}
	nodeCards, err = NodeCards(st, node)
	if err != nil {
		t.Fatal(err)
	}
	if nodeCards[0].Switching {
		t.Fatal("NodeCards Switching=true after wake gen 2 confirmed")
	}
}

type InstanceForGenTest struct{}

func (InstanceForGenTest) make(depID, nodeID uint, uuid string, headless bool, rank int, spec string) *store.Instance {
	return &store.Instance{
		UUID: uuid, DeploymentID: depID, NodeID: nodeID, State: proto.InstRunning,
		DistGroup: "g1", DistAttempt: 1, NNodes: 2, NodeRank: rank, Headless: headless,
		GPUIndexes: "[0]", DesiredStateJSON: spec,
	}
}
