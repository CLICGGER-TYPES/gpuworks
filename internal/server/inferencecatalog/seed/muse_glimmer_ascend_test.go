package seed

import (
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/placement"
)

func TestMuseGlimmerAscend910BDFlash2PlacementAndContract(t *testing.T) {
	_, spec := catalogSpec(t, "meta-models/muse-glimmer-1.5-30b", "bf16-vllm-ascend-910b-dflash2")
	if spec.Scenario != "latency" {
		t.Fatalf("scenario = %q, want latency", spec.Scenario)
	}
	if spec.Env["PYTORCH_NPU_ALLOC_CONF"] != "expandable_segments:True" {
		t.Fatalf("PYTORCH_NPU_ALLOC_CONF = %q, want expandable_segments:True", spec.Env["PYTORCH_NPU_ALLOC_CONF"])
	}
	argsJoined := strings.Join(spec.Args, " ")
	for _, want := range []string{
		`"method":"dflash"`,
		`"model":"/models/draft"`,
		`"num_speculative_tokens":15`,
		`"fuse_qknorm_rope":false`,
		`"cudagraph_capture_sizes":[1,16,32,64]`,
	} {
		if !strings.Contains(argsJoined, want) {
			t.Errorf("spec args missing %s: %v", want, spec.Args)
		}
	}
	if len(spec.Components) != 2 || spec.Components[1].Role != "speculative_draft" || spec.Components[1].ModelID != "meta-models/muse-glimmer-1.5-30b-assistant" {
		t.Fatalf("unexpected components: %+v", spec.Components)
	}
	if !slices.Contains(spec.Args, "--enable-auto-tool-choice") {
		t.Fatalf("expected tool calling flag in args: %v", spec.Args)
	}

	for _, tc := range []struct {
		name   string
		cards  int
		gib    int
		accept bool
		wantTP int64
	}{
		{"4x32 GiB 910B4", 4, 32, true, 4},
		{"2x64 GiB 910B3", 2, 64, true, 2},
		{"4x64 GiB 910B3", 4, 64, true, 4},
		{"8x64 GiB 910B3", 8, 64, true, 8},
		{"2x32 GiB insufficient", 2, 32, false, 0},
		{"1x64 GiB insufficient", 1, 64, false, 0},
		{"4x24 GiB below 32 GiB min", 4, 24, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gpu := placement.GPU{Count: tc.cards, NNodes: 1, MinMemoryGiB: float64(tc.gib), Vendor: "ascend"}
			res, err := placement.Resolve(t.Context(), spec.Placement.Resolver, gpu)
			if err != nil || (res.Reason == "") != tc.accept {
				t.Fatalf("placement %+v: res=%+v err=%v", gpu, res, err)
			}
			if tc.accept && res.Variables["TP_SIZE"] != tc.wantTP {
				t.Errorf("TP_SIZE = %v, want %d", res.Variables["TP_SIZE"], tc.wantTP)
			}
		})
	}
}
