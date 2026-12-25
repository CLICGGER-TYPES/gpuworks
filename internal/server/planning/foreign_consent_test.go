package planning

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/estimate"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// An operator's decision about a card reaches the scheduler through the
// snapshot (the card takes work), and their choice of cards for one
// deployment through Input.Consent.
func TestEvaluateAppliesTheCardsDecisionAndTheOperatorsConsent(t *testing.T) {
	st := foreignStore(t)
	node := foreignHeldNode(t, st, "h20", proto.PartitionSafetyForeignTracked, reporterForeign)
	node.GPUs[1].ForeignProcesses = node.GPUs[0].ForeignProcesses // both cards held
	in := Input{
		Model: &store.Model{WeightBytes: 15 << 30}, Node: node, Engine: "vllm",
		Quick: deploy.LaunchConfig{GPUMemUtil: 0.9}, VRAMLimitBytes: 50 << 30,
		PartitionBackend: accelerator.BackendNVIDIALogical,
	}
	out := in.Evaluate(st)
	if out.Result.OK || out.Result.Message.Code != scheduler.ReasonHeldOutsidePlatformNotAllowed ||
		out.Result.Message.Params["node"] != node.UUID || out.Result.Message.Params["count"] != 2 {
		t.Fatalf("not enabled, automatic = ok %v %+v", out.Result.OK, out.Result.Message)
	}
	if _, named := out.Result.Message.Params["setting"]; named {
		t.Fatalf("the refusal names a setting: %+v", out.Result.Message.Params)
	}
	// The card list is judged as picked by the operator.
	if !candidateAvailable(t, out.GPUCandidates, 0) {
		t.Fatalf("held card not offered while not enabled: %+v", out.GPUCandidates)
	}
	for _, candidate := range out.GPUCandidates {
		if candidate.Index == 0 && (candidate.Note == nil || candidate.Note.Code != scheduler.ReasonForeignSharedCard) {
			t.Fatalf("held card note = %+v", candidate.Note)
		}
	}
	chosen := in
	chosen.GPUIndexes, chosen.Consent = []int{0}, scheduler.Consent{CardsChosen: true}
	if out := chosen.Evaluate(st); !out.Result.OK || out.Result.Plan.GPUIndexes[0] != 0 {
		t.Fatalf("not enabled, chosen card = ok %v %+v", out.Result.OK, out.Result.Message)
	}
	// Enabling scheduling on card 1 lets the scheduler choose it, and the
	// plan says it shares the card.
	now := time.Now().UTC()
	node.GPUs[1].SchedulingAllowedAt = &now
	out = in.Evaluate(st)
	if !out.Result.OK || out.Result.Plan == nil || out.Result.Plan.GPUIndexes[0] != 1 {
		t.Fatalf("card 1 enabled = ok %v %+v plan %+v, want GPU 1", out.Result.OK, out.Result.Message, out.Result.Plan)
	}
	var noted bool
	for _, reason := range out.Result.Plan.Reasons {
		noted = noted || reason.Code == scheduler.ReasonForeignSharedGPUsUsed
	}
	if !noted {
		t.Fatalf("plan reasons = %+v, want %s", out.Result.Plan.Reasons, scheduler.ReasonForeignSharedGPUsUsed)
	}
}

// Consent comes from the "gpus" key alone: a launch built from a stored
// placement carries it, an echoed plan ("gpu_indexes") and an unpinned
// placement do not.
func TestLaunchInputConsentsOnlyForTheOperatorsCards(t *testing.T) {
	st := foreignStore(t)
	node := foreignHeldNode(t, st, "h20", proto.PartitionSafetyForeignTracked, reporterForeign)
	model := &store.Model{WeightBytes: 15 << 30}
	for _, tc := range []struct {
		name      string
		placement string
		want      bool
	}{
		{"operator's cards", `{"gpus":[0]}`, true},
		{"echoed plan", `{"gpu_indexes":[0]}`, false},
		{"scheduler's choice", `{"tp":1}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			placement, err := ParsePlacement(tc.placement)
			if err != nil {
				t.Fatal(err)
			}
			input, err := launchInput(st, LaunchRequest{Engine: "vllm", Model: model, Node: node, Placement: placement, Topology: DistTopology{NNodes: 1}})
			if err != nil {
				t.Fatal(err)
			}
			if input.Consent.CardsChosen != tc.want {
				t.Fatalf("consent = %+v, want CardsChosen %v", input.Consent, tc.want)
			}
		})
	}
}

// A replica the pool places elsewhere lets the scheduler pick its cards:
// DeploymentLaunch drops the indexes, and the consent with them.
func TestDeploymentLaunchOffItsPinnedNodeCarriesNoConsent(t *testing.T) {
	st := foreignStore(t)
	node := foreignHeldNode(t, st, "h20", proto.PartitionSafetyForeignTracked, reporterForeign)
	dep := &store.Deployment{Engine: "vllm", Placement: `{"gpus":[0]}`, NNodes: 1}
	pinned := map[string][]string{"gpuworks.ai/node": {node.UUID}}
	for _, tc := range []struct {
		name string
		reqs map[string][]string
		want bool
	}{
		{"pinned to the node", pinned, true},
		{"placed by the pool", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _, _, err := DeploymentLaunch(dep, tc.reqs, node, &store.Model{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if req.Placement.OperatorPinned() != tc.want {
				t.Fatalf("operator pinned = %v, want %v (%+v)", req.Placement.OperatorPinned(), tc.want, req.Placement)
			}
		})
	}
}

// What the holders take is kept out of what the platform may offer whether
// or not an operator enabled scheduling on the card.
func TestForeignHoldIsCountedWhateverTheCardsDecision(t *testing.T) {
	st := foreignStore(t)
	node := foreignHeldNode(t, st, "h20", proto.PartitionSafetyForeignTracked, reporterForeign)
	if node.GPUs[0].CanTakeWork() {
		t.Fatal("a held card nobody enabled takes work")
	}
	policy := st.DeploymentPolicy()
	if held, headroom, known := ForeignHold(node, &node.GPUs[0], policy); !known || held != reporterForeign.MemoryBytes || headroom <= 0 {
		t.Fatalf("foreign hold = %d + %d %v, want the holder's memory and headroom", held, headroom, known)
	}
	now := time.Now().UTC()
	node.GPUs[0].SchedulingAllowedAt = &now
	if !node.GPUs[0].CanTakeWork() {
		t.Fatal("an enabled held card takes no work")
	}
	if held, headroom, known := ForeignHold(node, &node.GPUs[0], policy); !known || held != reporterForeign.MemoryBytes || headroom <= 0 {
		t.Fatalf("foreign hold on an enabled card = %d + %d %v", held, headroom, known)
	}
}

// Cards an operator pins on a PD unit or a multi-node rank are the
// operator's choice as much as the top-level "gpus": the rank's launch
// carries the consent, so a hand-picked held card that fits by memory is
// admitted though nobody enabled scheduling on the card. A unit the platform places names
// no cards, and gives none.
func TestPDRankLaunchConsentsForTheUnitsPinnedCards(t *testing.T) {
	st := foreignStore(t)
	node := foreignHeldNode(t, st, "h20", proto.PartitionSafetyForeignTracked, reporterForeign)
	model := &store.Model{WeightBytes: 15 << 30}
	mode, _ := pdmode.Lookup("vllm-nixl")
	pd := &PDPlacement{}
	for _, tc := range []struct {
		name string
		unit PDUnit
		want bool
	}{
		{"pinned unit", PDUnit{NodeUUID: node.UUID, GPUIndexes: []int{0}}, true},
		{"placed unit", PDUnit{NodeUUID: node.UUID}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := LaunchRequest{Engine: "vllm", Model: model, Node: node}
			pd.RankLaunch(mode, pdmode.RolePrefill, tc.unit, 0, DistTopology{NNodes: 1}, PDRankPorts{}).Apply(&req)
			input, err := launchInput(st, req)
			if err != nil {
				t.Fatal(err)
			}
			if input.Consent.CardsChosen != tc.want {
				t.Fatalf("consent = %+v, want CardsChosen %v", input.Consent, tc.want)
			}
		})
	}
}

// The headroom kept beside processes outside the platform is the stored
// deployment policy's, read for every snapshot: admission, a quota change in
// place and the free figure all follow one setting, and storing zero hands
// the headroom back.
func TestForeignHeadroomFollowsTheDeploymentPolicy(t *testing.T) {
	st := foreignStore(t)
	node := foreignHeldNode(t, st, "h20", proto.PartitionSafetyForeignTracked, reporterForeign)
	total := node.GPUs[0].MemoryTotal
	shipped := estimate.ForeignHeadroomBytes(total, 5, 4<<30)
	card := func() scheduler.GPU { return NodeSnapshot(st, node, true, "").GPUs[0] }
	if got := card(); got.ForeignHeadroomBytes != shipped || got.Available() != total-reporterForeign.MemoryBytes-shipped {
		t.Fatalf("shipped policy: headroom %d available %d, want %d and total less both", got.ForeignHeadroomBytes, got.Available(), shipped)
	}
	// A card nothing outside the platform holds keeps no headroom.
	if got := NodeSnapshot(st, node, true, "").GPUs[1]; got.ForeignHeadroomBytes != 0 {
		t.Fatalf("free card headroom = %d", got.ForeignHeadroomBytes)
	}
	// 77.9 GiB is left beside the holder; a 74 GiB slice needs the headroom.
	in := Input{
		Model: &store.Model{WeightBytes: 15 << 30}, Node: node, Engine: "vllm",
		Quick: deploy.LaunchConfig{GPUMemUtil: 0.9}, VRAMLimitBytes: 74 << 30,
		PartitionBackend: accelerator.BackendNVIDIALogical,
		GPUIndexes:       []int{0}, Consent: scheduler.Consent{CardsChosen: true},
	}
	out := in.Evaluate(st)
	if out.Result.OK || out.Result.Message.Code != scheduler.ReasonNoFit || out.Result.Message.Params["foreign_headroom_bytes"] != shipped {
		t.Fatalf("shipped policy, 74 GiB slice = ok %v %+v, want %s naming the headroom", out.Result.OK, out.Result.Message, scheduler.ReasonNoFit)
	}

	policy := st.DeploymentPolicy()
	policy.ForeignHeadroomPct, policy.ForeignHeadroomMinBytes = 0, 0
	raw, _ := json.Marshal(policy)
	if err := st.SetSetting(store.SettingDeploymentPolicy, string(raw)); err != nil {
		t.Fatal(err)
	}
	if got := card(); got.ForeignHeadroomBytes != 0 || got.Available() != total-reporterForeign.MemoryBytes {
		t.Fatalf("no headroom: headroom %d available %d, want 0 and total less the holder", got.ForeignHeadroomBytes, got.Available())
	}
	if held, headroom, known := ForeignHold(node, &node.GPUs[0], st.DeploymentPolicy()); !known || held != reporterForeign.MemoryBytes || headroom != 0 {
		t.Fatalf("foreign hold with no headroom = %d + %d %v", held, headroom, known)
	}
	if out := in.Evaluate(st); !out.Result.OK || out.Result.Plan == nil || out.Result.Plan.GPUIndexes[0] != 0 {
		t.Fatalf("no headroom, 74 GiB slice = ok %v %+v, want placed on GPU 0", out.Result.OK, out.Result.Message)
	}

	// Only a floor: 8 GiB whatever the card's size.
	policy.ForeignHeadroomMinBytes = 8 << 30
	raw, _ = json.Marshal(policy)
	if err := st.SetSetting(store.SettingDeploymentPolicy, string(raw)); err != nil {
		t.Fatal(err)
	}
	if got := card(); got.ForeignHeadroomBytes != 8<<30 {
		t.Fatalf("floor only: headroom %d, want 8 GiB", got.ForeignHeadroomBytes)
	}
}

func TestPartiallyOccupiedNodeNamesForeignCardBlockingTP2(t *testing.T) {
	st := foreignStore(t)
	node := foreignHeldNode(t, st, "h20-tp2", proto.PartitionSafetyOwnership, reporterForeign)
	in := Input{
		Model: &store.Model{WeightBytes: 15 << 30}, Node: node, Engine: "vllm",
		Quick: deploy.LaunchConfig{GPUMemUtil: 0.9}, Parallel: parallelism.Spec{TP: 2},
	}
	out := in.Evaluate(st)
	if out.Result.OK || out.Result.Message.Code != scheduler.ReasonGPUsHeldOutsidePlatform {
		t.Fatalf("TP2 with GPU 0 held and GPU 1 free = ok %v %+v, want %s", out.Result.OK, out.Result.Message, scheduler.ReasonGPUsHeldOutsidePlatform)
	}
	if got, ok := out.Result.Message.Params["gpus"].([]int); !ok || len(got) != 1 || got[0] != 0 {
		t.Fatalf("gpus = %v, want [0]", out.Result.Message.Params["gpus"])
	}
	if !scheduler.CardsTaken(out.Result.Message) {
		t.Fatal("expected foreign-release refusal to preserve CardsTaken for controller retry decisions")
	}

	// An unloaded capacity check must never report transient outside occupancy.
	unloaded := Input{
		Model: &store.Model{WeightBytes: 150 << 30}, Node: node, Engine: "vllm",
		Quick: deploy.LaunchConfig{GPUMemUtil: 0.9}, GPUIndexes: []int{0},
		Consent: scheduler.Consent{CardsChosen: true}, Unloaded: true,
	}
	unloadedOut := unloaded.Evaluate(st)
	if unloadedOut.Result.OK || unloadedOut.Result.Message.Code == scheduler.ReasonGPUsHeldOutsidePlatform {
		t.Fatalf("unloaded evaluation leaked transient outside occupancy: %+v", unloadedOut.Result.Message)
	}
}

func TestDistributedCardConsentStaysOnSelectedHosts(t *testing.T) {
	dep := &store.Deployment{Engine: "vllm", Placement: `{"gpus":[0,1],"tp":4}`, NNodes: 2, NodeIDs: "[1,2]"}
	for _, id := range []uint{1, 2, 3} {
		node := &store.Node{}
		node.ID = id
		req, _, _, err := DeploymentLaunch(dep, nil, node, &store.Model{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := req.Placement.OperatorPinned(); got != (id <= 2) {
			t.Fatalf("node %d consent=%t", id, got)
		}
		if id == 3 {
			req.Placement.GPUIndexes = []int{0}
			if req.Placement.OperatorPinned() {
				t.Fatal("scheduler-provided indexes inherited operator consent")
			}
		}
	}
}

func TestMovingDistributedReplicaKeepsCardsOnSurvivingHost(t *testing.T) {
	dep := &store.Deployment{Engine: "vllm", Placement: `{"gpus":[4,5],"tp":4,"pp":1}`, NNodes: 2, NodeIDs: "[1,2]"}
	nodes := map[string]*store.Node{}
	for i, uuid := range []string{"leader", "follower", "replacement"} {
		n := &store.Node{UUID: uuid, State: store.NodeStateOnline, GPUCount: 8}
		n.ID = uint(i + 1)
		nodes[uuid] = n
	}
	// Moving back or rewriting an unchanged list must not restore lost consent.
	for _, follower := range []string{"replacement", "replacement", "follower"} {
		patch, err := PlanReplicaUnits(dep, nil, NodeFacts{}, []PDUnit{{NodeUUID: "leader", Followers: []PDRank{{NodeUUID: follower}}}}, nodes)
		if err != nil {
			t.Fatal(err)
		}
		dep.NodeIDs, dep.Placement = patch.NodeIDs, patch.Placement
		for _, uuid := range []string{"leader", follower} {
			req, _, _, err := DeploymentLaunch(dep, nil, nodes[uuid], &store.Model{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			want := uuid == "leader"
			if req.Placement.OperatorPinned() != want || (want && !slices.Equal(req.Placement.GPUIndexes, []int{4, 5})) || (!want && len(req.Placement.GPUIndexes) != 0) {
				t.Fatalf("node %s: indexes %v, pinned %t", uuid, req.Placement.GPUIndexes, req.Placement.OperatorPinned())
			}
		}
	}
}

func TestNewReplicaSharingFollowerDoesNotInheritItsCards(t *testing.T) {
	nodes := map[string]*store.Node{}
	for i, uuid := range []string{"a", "b", "c"} {
		n := &store.Node{UUID: uuid, State: store.NodeStateOnline, GPUCount: 8}
		n.ID = uint(i + 1)
		nodes[uuid] = n
	}
	first := PDUnit{NodeUUID: "a", Followers: []PDRank{{NodeUUID: "b"}}}
	newcomer := PDUnit{NodeUUID: "c", Followers: []PDRank{{NodeUUID: "b"}}}
	for _, stored := range []string{
		`{"gpus":[4,5],"tp":4}`,
		`{"units":[{"node_uuid":"a","followers":[{"node_uuid":"b","gpus":[4,5]}]}],"tp":4}`,
	} {
		for _, units := range [][]PDUnit{{newcomer, first}, {first, newcomer}, {newcomer}} {
			dep := &store.Deployment{Engine: "vllm", Placement: stored, NNodes: 2, NodeIDs: "[1,2]"}
			patch, err := PlanReplicaUnits(dep, nil, NodeFacts{}, units, nodes)
			if err != nil {
				t.Fatal(err)
			}
			got, err := ParsePlacement(patch.Placement)
			if err != nil {
				t.Fatal(err)
			}
			for i, u := range got.Units {
				// A replacement of the original leader keeps the same
				// follower; adding a replica grants it no cards on B.
				want := len(units) == 1 || u.NodeUUID == "a"
				rank := got.OnReplicaRank(i, 1, "b")
				if rank.OperatorPinned() != want || (want && !slices.Equal(rank.GPUIndexes, []int{4, 5})) || (!want && len(rank.GPUIndexes) != 0) {
					t.Fatalf("old %s, new %s: %s follower choice %v (pinned %t)", stored, patch.Placement, u.NodeUUID, rank.GPUIndexes, rank.OperatorPinned())
				}
			}
		}
	}
}
