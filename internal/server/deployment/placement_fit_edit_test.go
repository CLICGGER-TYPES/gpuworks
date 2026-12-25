package deployment

import (
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestSameStoredPlacementNormalizesPDNamesWithoutChangingTheDraft(t *testing.T) {
	edited := &placement.Document{PD: &placement.PD{
		Mode: "vllm-nixl-ucx",
		Roles: map[string]placement.Role{
			"prefill": {TP: 1, Units: []placement.Unit{{NodeUUID: "p"}}},
			"decode":  {TP: 1, Units: []placement.Unit{{NodeUUID: "d"}}},
		},
	}}
	stored := documentJSON(edited)
	edited.PD.Mode = "vllm-nixl"
	if !SameStoredPlacement(stored, edited) || edited.PD.Mode != "vllm-nixl" {
		t.Fatal("a legacy PD name must compare equal without rewriting the edit")
	}
	edited.PD.Mode = "vllm-mooncake"
	if SameStoredPlacement(stored, edited) {
		t.Fatal("different transports must remain distinct")
	}
}

// The placement an edit sends back is the stored one when it says what the
// column means: its text, or the document the draft reads it as.
func TestSameStoredPlacement(t *testing.T) {
	two, one := 2, 1
	for _, tc := range []struct {
		name, stored string
		edited       *placement.Document
		same         bool
	}{
		{"same text", `{"gpus":[0,1],"tp":2}`, &placement.Document{GPUs: []int{0, 1}, TP: &two}, true},
		{"older keys the draft leaves out", `{"gpus":[0],"tp":1,"nnodes":1,"mode":"manual"}`, &placement.Document{GPUs: []int{0}, TP: &one}, true},
		{"nothing stored, nothing sent", "", nil, true},
		{"a changed degree", `{"gpus":[0,1],"tp":2}`, &placement.Document{GPUs: []int{0, 1}, TP: &one}, false},
		{"a changed card", `{"gpus":[0,1],"tp":2}`, &placement.Document{GPUs: []int{0}, TP: &two}, false},
		{"an unreadable column, anything sent", `{"pd":`, &placement.Document{TP: &two}, false},
	} {
		if got := SameStoredPlacement(tc.stored, tc.edited); got != tc.same {
			t.Errorf("%s: same = %v, want %v", tc.name, got, tc.same)
		}
	}
}

// The edit judges the pinned cards only when it changes what the rule reads;
// a create always does.
func TestEditChangesPinnedParallelism(t *testing.T) {
	two := 2
	stored := &store.Deployment{Placement: `{"gpus":[0,1],"tp":2}`, QuickParams: `{"max_model_len":4096}`, ExtraArgs: "--seed 1"}
	launch := deploy.Materialized{Quick: deploy.LaunchConfig{MaxModelLen: 4096}, UserResidual: []string{"--seed", "1"}}
	req := placementRequest(&placement.Document{GPUs: []int{0, 1}, TP: &two})
	if editChangesPinnedParallelism(req, launch, stored) {
		t.Fatal("an edit that changes none of the rule's inputs was judged")
	}
	if !editChangesPinnedParallelism(req, launch, nil) {
		t.Fatal("a create was not judged")
	}
	other := launch
	other.UserResidual = []string{"--seed", "2"}
	if !editChangesPinnedParallelism(req, other, stored) {
		t.Fatal("an edit of the arguments was not judged")
	}
	quick := launch
	quick.Quick.MaxModelLen = 8192
	if !editChangesPinnedParallelism(req, quick, stored) {
		t.Fatal("an edit of the launch configuration was not judged")
	}
	if !editChangesPinnedParallelism(placementRequest(&placement.Document{GPUs: []int{0}, TP: &two}), launch, stored) {
		t.Fatal("an edit of the placement was not judged")
	}
}

func placementRequest(doc *placement.Document) *dto.DeployRequest {
	return &dto.DeployRequest{PlacementMode: "manual", NNodes: 1, Placement: doc}
}

// A failover followed by an edit used to erase the surviving host's pins.
func TestEditPreservesFailoverRankCards(t *testing.T) {
	for _, key := range []string{"gpus", "gpu_indexes"} {
		dep := &store.Deployment{Engine: "vllm", NNodes: 2, NodeIDs: "[1,2]", Placement: `{"tp":4,"` + key + `":[4,5]}`}
		nodes := map[string]*store.Node{}
		for i, uuid := range []string{"a", "b", "c"} {
			n := &store.Node{UUID: uuid, GPUCount: 8, State: store.NodeStateOnline}
			n.ID = uint(i + 1)
			nodes[uuid] = n
		}
		units := []placement.Unit{{NodeUUID: "a", Followers: []placement.Rank{{NodeUUID: "c"}}}}
		moved, err := planning.PlanReplicaUnits(dep, nil, planning.NodeFacts{}, units, nodes)
		if err != nil {
			t.Fatal(err)
		}
		dep.Placement, dep.NodeIDs = moved.Placement, moved.NodeIDs
		tp, pp := 2, 2
		edited, err := WithStoredUnits(dep.Placement, &placement.Document{TP: &tp, PP: &pp})
		if err != nil {
			t.Fatal(err)
		}
		dep.Placement = KeepStoredPlacement(dep.Placement, edited)
		for _, uuid := range []string{"a", "c"} {
			req, _, _, err := planning.DeploymentLaunch(dep, nil, nodes[uuid], &store.Model{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var want []int
			if uuid == "a" {
				want = []int{4, 5}
			}
			if !slices.Equal(req.Placement.GPUIndexes, want) || req.Placement.OperatorPinned() != (uuid == "a" && key == "gpus") {
				t.Fatalf("%s on %s after edit: %s, indexes %v consent %t", key, uuid, dep.Placement, req.Placement.GPUIndexes, req.Placement.OperatorPinned())
			}
		}
	}
}
