package seed

import (
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/placement"
)

// The GLM-5.4 recipes were measured on 8x H200 SXM with SGLang's GLM-5.4
// image: the very-long-context recipe with MXFP4 experts, the others with the
// block-128 FP8 checkpoint. Every recipe opens
// SGLang's small-batch kernels to it. The DFlash2 draft also needs a KV head
// count eight GPUs can share and the final-layer capture patch: without either,
// SGLang refuses the draft or feeds it four of its five features.
func TestGLM54HopperKeepsTheMeasuredRecipes(t *testing.T) {
	const model = "zai-org/glm-5.4"
	for _, tc := range []struct {
		name string
		args [][2]string
	}{
		{name: "fp8-sglang-nvidia-h200-tp8-mtp", args: [][2]string{{"--speculative-algorithm", "EAGLE"}, {"--chunked-prefill-size", "8192"}}},
		{name: "fp8-sglang-nvidia-h200-tp8-dflash2", args: [][2]string{
			{"--speculative-algorithm", "DFLASH"},
			{"--speculative-draft-model-path", "/tmp/glm-5.4-dflash2"},
			// 32768 runs out of memory at 16 concurrent 1K prompts.
			{"--chunked-prefill-size", "8192"},
		}},
		{name: "fp8-sglang-nvidia-h200-tp8-dflash2-c96", args: [][2]string{
			{"--speculative-algorithm", "DFLASH"},
			{"--speculative-draft-model-path", "/tmp/glm-5.4-dflash2"},
			{"--chunked-prefill-size", "8192"},
			// 96 requests start only with the smaller static share.
			{"--max-running-requests", "96"}, {"--mem-fraction-static", "0.83"},
		}},
		{name: "fp8-sglang-nvidia-h200-tp8-cp8-dflash2", args: [][2]string{
			{"--speculative-algorithm", "DFLASH"},
			{"--speculative-draft-model-path", "/tmp/glm-5.4-dflash2"},
			// 32768 runs out of memory on one 32K prompt.
			{"--chunked-prefill-size", "8192"},
			{"--cp-strategy", "interleave"}, {"--attn-cp-size", "8"},
			// Without this, decode would run every attention head on every card.
			{"--cp-decode-attn-mode", "tp"},
		}},
		{name: "mxfp4-sglang-nvidia-h200-tp8-cp8-dflash2", args: [][2]string{
			{"--speculative-algorithm", "DFLASH"},
			{"--speculative-draft-model-path", "/tmp/glm-5.4-dflash2"},
			// 32768 runs out of memory on one 32K prompt.
			{"--chunked-prefill-size", "8192"},
			{"--cp-strategy", "interleave"}, {"--attn-cp-size", "8"},
			// Without this, decode would run every attention head on every card.
			{"--cp-decode-attn-mode", "tp"},
			{"--moe-runner-backend", "marlin"},
		}},
		{name: "fp8-sglang-nvidia-h200-dp8-ep8", args: [][2]string{
			{"--attn-dp-size", "8"}, {"--ep-size", "8"}, {"--moe-a2a-backend", "deepep"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, spec := catalogSpec(t, model, tc.name)
			if spec.Engine != "sglang" || !strings.HasPrefix(spec.Image, "lmsysorg/sglang:glm-5.4@sha256:") {
				t.Fatalf("engine/image = %s/%s, want SGLang's GLM-5.4 image pinned by digest", spec.Engine, spec.Image)
			}
			quantization, weightBytes := "fp8", int64(756979118747)
			if strings.HasPrefix(tc.name, "mxfp4-") {
				quantization, weightBytes = "mxfp4", 412547909911
			}
			if spec.Weights.Quantization != quantization || int64(spec.WeightBytes) != weightBytes {
				t.Errorf("weights = %+v (%d bytes), want %s with %d bytes", spec.Weights, spec.WeightBytes, quantization, weightBytes)
			}
			if !strings.Contains(spec.PreStartScript, "is_sm(9)") || spec.Env["SGLANG_JIT_DEEPGEMM_FAST_WARMUP"] != "1" {
				t.Errorf("recipe lacks the Hopper kernels or the parallel warmup: env %v", spec.Env)
			}
			for _, pair := range tc.args {
				if !containsArgumentPair(spec.Args, pair[0], pair[1]) {
					t.Errorf("args %v lack %s %s", spec.Args, pair[0], pair[1])
				}
			}
			predicate := chipmatch.Predicate{Vendor: spec.GPUs.Vendor, Name: spec.GPUs.Name, CC: spec.GPUs.CC}
			for name, want := range map[string]bool{"H200": true, "H20-3e": true, "H100 80GB HBM3": false, "B200": false} {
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
			if result := resolve(8, 140); result.Reason != "" || result.Variables["TP_SIZE"] != int64(8) {
				t.Errorf("8x 141 GB = %+v, want TP_SIZE 8", result)
			}
			if resolve(4, 140).Reason == "" || resolve(8, 96).Reason == "" {
				t.Error("accepted 4 GPUs or 96 GB cards")
			}
		})
	}

	for _, name := range []string{"fp8-sglang-nvidia-h200-tp8-dflash2", "fp8-sglang-nvidia-h200-tp8-dflash2-c96", "fp8-sglang-nvidia-h200-tp8-cp8-dflash2", "mxfp4-sglang-nvidia-h200-tp8-cp8-dflash2"} {
		_, spec := catalogSpec(t, model, name)
		if spec.Env["SGLANG_FORCE_CUSTOM_ALL_REDUCE_V2_PUSH_SIZE_KB"] != "128" {
			t.Errorf("env %v leaves the 96 KB verify step on the two-shot all-reduce", spec.Env)
		}
		for _, want := range []string{"/draft/", `"DFlash2DraftModel"`, `"num_key_value_heads": 24`, "repeat_interleave(2, 0)", "capture=capture_final"} {
			if !strings.Contains(spec.PreStartScript, want) {
				t.Errorf("pre_start_script lacks %s", want)
			}
		}
	}

	// SGLang shards decode attention under context parallelism only for listed
	// architectures, and picks the small-batch kernel from the unsharded shape.
	for _, name := range []string{"fp8-sglang-nvidia-h200-tp8-cp8-dflash2", "mxfp4-sglang-nvidia-h200-tp8-cp8-dflash2"} {
		_, spec := catalogSpec(t, model, name)
		if !slices.Contains(spec.Args, "--enable-prefill-cp") {
			t.Errorf("%s: args %v lack --enable-prefill-cp", name, spec.Args)
		}
		if spec.Env["TMPDIR"] != "/dev/shm" {
			t.Errorf("%s: env %v: ranks cannot share GPU memory on nodes without Docker", name, spec.Env)
		}
		wants := []string{"GlmLoopForConditionalGeneration", "maybe_use_decode_attn_tp", "packed_fp8_workspace_entries", `"small_m_w8a16"`, `suffix=".sh", dir="/tmp"`}
		if strings.HasPrefix(name, "mxfp4-") {
			// The checkpoint's shared experts are FP8 and cannot join the 4-bit experts.
			if !slices.Contains(spec.Args, "--disable-shared-experts-fusion") {
				t.Errorf("%s: args %v lack --disable-shared-experts-fusion", name, spec.Args)
			}
			// The mixed checkpoint's per-layer lists, and compact column-major shards.
			wants = append(wants, "fp8_channelwise_layers", "sliced.t().contiguous().t()")
		}
		for _, want := range wants {
			if !strings.Contains(spec.PreStartScript, want) {
				t.Errorf("%s: pre_start_script lacks %s", name, want)
			}
		}
	}
}
