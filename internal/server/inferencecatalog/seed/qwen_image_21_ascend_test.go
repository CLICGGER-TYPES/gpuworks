package seed

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/placement"
)

func TestQwenImage21Ascend(t *testing.T) {
	for _, model := range []string{"qwen/qwen-image-2.1", "qwen/qwen-image-2.1-turbo"} {
		t.Run(model, func(t *testing.T) {
			_, spec := catalogSpec(t, model, "bf16-vllm-omni-ascend-910b-32g-tp4")
			for _, tc := range []struct {
				cards, nodes, gib int
				ok                bool
			}{
				{4, 1, 32, true},
				{4, 1, 64, true},
				{4, 1, 16, false},
				{2, 1, 64, false},
				{4, 2, 32, false},
				{8, 1, 32, false},
			} {
				gpu := placement.GPU{Count: tc.cards, NNodes: tc.nodes, MinMemoryGiB: float64(tc.gib), Vendor: "ascend"}
				result, err := placement.Resolve(t.Context(), spec.Placement.Resolver, gpu)
				if err != nil || (result.Reason == "") != tc.ok || (tc.ok && result.GPUMemoryMiBPerDevice != 28672) {
					t.Errorf("placement %+v: result %+v, err %v", gpu, result, err)
				}
			}
			if statedParallelism(spec.Args, "--num-gpus") != 4 || statedParallelism(spec.Args, "--tensor-parallel-size") != 4 {
				t.Errorf("launcher must match four-card placement: %v", spec.Args)
			}
			if spec.API == nil {
				t.Fatal("missing image API")
			}
			want := map[string]string{"openai.image.generate": "json", "openai.image.edit": "multipart"}
			for _, op := range spec.API.Operations {
				if enc, ok := want[op.Type]; !ok || enc != op.RequestEncoding || op.Mode != "sync" {
					t.Errorf("unexpected image operation: %s %s %s", op.Type, op.Mode, op.RequestEncoding)
				}
				delete(want, op.Type)
				_, steps := op.RequestDefaults["num_inference_steps"]
				for _, in := range op.Inputs {
					steps = steps || in.Name == "num_inference_steps"
				}
				if steps != (model == "qwen/qwen-image-2.1") {
					t.Errorf("%s: only the base checkpoint accepts a step count", op.Type)
				}
			}
			if len(want) > 0 {
				t.Errorf("missing operations: %v", want)
			}
		})
	}
}
