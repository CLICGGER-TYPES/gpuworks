package planning

import (
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// MetaX declares Docker, so its cards are admitted on a Docker node beside
// another vendor's. A node whose runtime the definition does not list still
// refuses the MetaX card and keeps offering the independently compatible
// NVIDIA one.
func TestMetaXRuntimeAdmissionOnMixedNode(t *testing.T) {
	gpus := []store.GPU{
		{Index: 0, Vendor: "metax", Name: "MXC550"},
		{Index: 1, Vendor: "nvidia", Name: "H100"},
	}
	docker := &store.Node{OS: "linux", Arch: "amd64", RuntimeDriver: "docker", GPUs: gpus}
	for _, tc := range []struct {
		name     string
		selected []int
		want     []int
	}{
		{"automatic", nil, []int{0, 1}},
		{"explicit MetaX", []int{0}, []int{0}},
		{"explicit NVIDIA", []int{1}, []int{1}},
		{"explicit mixed", []int{0, 1}, []int{0, 1}},
	} {
		t.Run("docker/"+tc.name, func(t *testing.T) {
			in := Input{Node: docker, GPUIndexes: tc.selected, RequestedFeatures: &proto.RequestedFeatures{CommandKnown: true}}
			snap := scheduler.NodeSnapshot{GPUs: []scheduler.GPU{{Index: 0}, {Index: 1}}}
			if refusal := constrainTargetGPUs(in, &snap); refusal != nil {
				t.Fatalf("refusal = %+v, want the MetaX card admitted on docker", refusal)
			}
			got := make([]int, 0, len(snap.GPUs))
			for _, gpu := range snap.GPUs {
				got = append(got, gpu.Index)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("candidates = %v, want %v", got, tc.want)
			}
		})
	}

	nerdctl := &store.Node{OS: "linux", Arch: "amd64", RuntimeDriver: "nerdctl", GPUs: gpus}
	t.Run("nerdctl/explicit MetaX", func(t *testing.T) {
		in := Input{Node: nerdctl, GPUIndexes: []int{0}, RequestedFeatures: &proto.RequestedFeatures{CommandKnown: true}}
		snap := scheduler.NodeSnapshot{GPUs: []scheduler.GPU{{Index: 0}, {Index: 1}}}
		refusal := constrainTargetGPUs(in, &snap)
		if refusal == nil || refusal.Code != scheduler.ReasonRuntimeUnsupported {
			t.Fatalf("refusal = %+v, want unsupported runtime", refusal)
		}
	})
	t.Run("nerdctl/automatic keeps NVIDIA", func(t *testing.T) {
		in := Input{Node: nerdctl, RequestedFeatures: &proto.RequestedFeatures{CommandKnown: true}}
		snap := scheduler.NodeSnapshot{GPUs: []scheduler.GPU{{Index: 0}, {Index: 1}}}
		if refusal := constrainTargetGPUs(in, &snap); refusal != nil {
			t.Fatalf("refusal = %+v, want the NVIDIA card offered", refusal)
		}
		if len(snap.GPUs) != 1 || snap.GPUs[0].Index != 1 {
			t.Fatalf("candidates = %+v, want the NVIDIA card only", snap.GPUs)
		}
	})
}
