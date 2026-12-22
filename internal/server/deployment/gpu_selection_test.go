package deployment

import (
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestGPUSelectionFollowsStoredPlacement(t *testing.T) {
	reqs := map[string][]string{"gpuworks.ai/node": {"a"}}
	for _, tc := range []struct {
		placement string
		indexes   []int
		clone     bool
	}{
		{`{"gpu_indexes":[0]}`, []int{0}, false},
		{`{"gpus":[1],"gpu_indexes":[0]}`, []int{1}, true},
		{`{"gpus":[],"gpu_indexes":[0]}`, nil, false},
		{`{"gpus":null,"gpu_indexes":[0]}`, []int{0}, false},
	} {
		dep := &store.Deployment{Placement: tc.placement}
		if got := GPUSelection(dep, reqs); got == nil || !slices.Equal(got.Indexes, tc.indexes) || got.Cloneable != tc.clone || !got.Editable {
			t.Errorf("%s: %+v", tc.placement, got)
		}
		if got := GPUSelection(dep, nil); got == nil || got.Editable || got.Cloneable || len(got.Indexes) != 0 {
			t.Errorf("automatic: %+v", got)
		}
		dep.State = store.DeployDeleting
		if GPUSelection(dep, reqs).Editable {
			t.Error("deleting deployment is editable")
		}
	}
	dep := &store.Deployment{NNodes: 2, Placement: `{"gpus":[0]}`}
	if !GPUSelection(dep, nil).Cloneable || !slices.Equal(SelectedRankGPUs(dep, []int{0}), []int{0}) {
		t.Error("missing manual ranks")
	}
	dep.UnitsAuto = true
	if GPUSelection(dep, nil).Editable || len(SelectedRankGPUs(dep, []int{0})) > 0 {
		t.Error("exposed automatic allocation")
	}
}
