package deployment

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/placement"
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
