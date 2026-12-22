package planning

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestDistributedTemplateDegrees(t *testing.T) {
	nodes := []*store.Node{{UUID: "a", GPUCount: 8}, {UUID: "b", GPUCount: 8}}
	for _, node := range nodes {
		for i := range 8 {
			node.GPUs = append(node.GPUs, store.GPU{Index: i})
		}
	}
	for _, tc := range []struct {
		name, expression string
		hint             Placement
		dp, tp, pp       int
	}{
		{"rank count with cross-node TP", "gpu.count", Placement{TP: 16, PP: 1}, 1, 16, 1},
		{"rank count with partial allocation", "gpu.count", Placement{TP: 4, PP: 1}, 1, 4, 1},
		{"rank count with four replicas", "gpu.count", Placement{TP: 4, PP: 1}, 4, 4, 1},
		{"rank count uses node default", "gpu.count", Placement{}, 1, 8, 2},
		{"rank-local TP1 launch variable", "1", Placement{}, 1, 8, 2},
		{"cross-node declaration", "16", Placement{}, 1, 16, 1},
		{"four pinned cards", "gpu.count", Placement{GPUIndexes: []int{0, 1, 2, 3}, PP: 1}, 1, 8, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := "def resolve(gpu):\n    return {\"TP_SIZE\": " + tc.expression + "}"
			got, vars, err := DistributedParallelism(t.Context(), tc.hint, tc.dp, nodes, resolver)
			if err != nil || got.TP != tc.tp || got.PP != tc.pp || len(vars) != 2 {
				t.Fatalf("got %+v vars=%v err=%v", got, vars, err)
			}
		})
	}
	// An explicit declaration remains global even when it fits on one node.
	resolver := "def resolve(gpu):\n    return {\"DISTRIBUTED_TP_SIZE\": 4, \"TP_SIZE\": gpu.count}"
	got, vars, err := DistributedParallelism(t.Context(), Placement{}, 1, nodes, resolver)
	if err != nil || got.TP != 4 || got.PP != 4 || len(vars) != 2 || vars[0]["TP_SIZE"] != int64(8) {
		t.Fatalf("explicit global degree: %+v vars=%v err=%v", got, vars, err)
	}
}
