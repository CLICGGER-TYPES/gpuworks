package seed

import (
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/placement"
)

// The two A100 recipes were measured on 8x A100-SXM4-80GB with vLLM 0.35.0,
// the first release with DeepSeek-V4.1 kernels for SM80. These facts are what
// those runs used; changing one means measuring again.
func TestDeepSeekV41Flash1214A100KeepsTheMeasuredRecipes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tp     int64
		args   [][2]string
		absent []string
	}{
		{
			name: "fp4-vllm-nvidia-a100-tp8-dspark", tp: 8,
			args: [][2]string{
				{"--engram-config", `{"cpu_offload":true}`},
				{"--speculative-config", `{"method":"dspark","num_speculative_tokens":5,"num_speculative_tokens_per_batch_size":[[1,4,5],[5,64,3],[65,128,2],[129,256,1]]}`},
				{"--max-num-seqs", "256"},
				{"--max-num-batched-tokens", "16384"},
			},
			absent: []string{"--data-parallel-size", "--enable-expert-parallel"},
		},
		{
			name: "fp4-vllm-nvidia-a100-dp8-ep", tp: 1,
			args: [][2]string{
				{"--data-parallel-size", "8"},
				{"--engram-config", `{"cpu_offload":true}`},
				{"--gpu-memory-utilization", "0.95"},
				{"--max-num-seqs", "64"},
				{"--max-num-batched-tokens", "4096"},
			},
			absent: []string{"--speculative-config"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, spec := catalogSpec(t, "deepseek-ai/deepseek-v4.1-flash-1214", tc.name)
			if spec.Engine != "vllm" || spec.Image != "gpuworks/gpuworks-runner:cuda13.2-vllm0.35.0-r1" {
				t.Fatalf("engine/image = %s/%s, want the vLLM 0.35.0 runner the runs used", spec.Engine, spec.Image)
			}
			if spec.WeightBytes != 510296712944 || len(spec.Weights.Sources) != 2 {
				t.Fatalf("weights = %d bytes from %+v, want the official 1214 checkpoint", spec.WeightBytes, spec.Weights.Sources)
			}
			for _, pair := range tc.args {
				if !containsArgumentPair(spec.Args, pair[0], pair[1]) {
					t.Errorf("args %v lack %s %s", spec.Args, pair[0], pair[1])
				}
			}
			joined := strings.Join(spec.Args, " ")
			// The A100 two-shot all-reduce needs the custom all-reduce, and SM80
			// rejects Humming experts and adaptive verification at startup.
			for _, flag := range append(tc.absent, "--disable-custom-all-reduce", "--moe-backend", "enable_adaptive_verification") {
				if strings.Contains(joined, flag) {
					t.Errorf("args carry %s", flag)
				}
			}
			predicate := chipmatch.Predicate{Vendor: spec.GPUs.Vendor, Name: spec.GPUs.Name, CC: spec.GPUs.CC}
			for name, want := range map[string]bool{
				"A100-SXM4-80GB": true, "A800-SXM4-80GB": true, "H100-SXM5-80GB": false, "RTX A1000": false,
			} {
				if got := chipmatch.Evaluate(chipmatch.GPU{Name: name, Vendor: "nvidia"}, predicate).Matched; got != want {
					t.Errorf("%s matched = %v, want %v", name, got, want)
				}
			}
			resolve := func(count int, memoryGiB float64) placement.Result {
				t.Helper()
				result, err := placement.Resolve(t.Context(), spec.Placement.Resolver, placement.GPU{
					Count: count, NNodes: 1, MinMemoryGiB: memoryGiB, Vendor: "nvidia",
				})
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			if result := resolve(8, 80); result.Reason != "" || result.Variables["TP_SIZE"] != tc.tp {
				t.Errorf("8x 80 GiB = %+v, want TP_SIZE %d", result, tc.tp)
			}
			if resolve(4, 80).Reason == "" || resolve(8, 40).Reason == "" {
				t.Error("accepted 4 GPUs or 40 GB cards")
			}
		})
	}
}
