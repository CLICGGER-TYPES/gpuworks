package deploy

import (
	"errors"
	"math"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// vLLM's CPU weight offload (--cpu-offload-gb) is a feature a target has to
// declare. vllm-ascend refuses it when the engine starts ("not supported in:
// npu", GWKS-817), so an Ascend launch that asks for it is refused before it
// is placed, however the flag is spelled, while a vendor that declares it
// keeps the same launch.
func TestCPUWeightOffloadIsRefusedWhereTheTargetDoesNotDeclareIt(t *testing.T) {
	engine, err := SelectEngine("vllm")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*ResolveLaunchInput)
		gated  bool
	}{
		{"quick parameter", func(in *ResolveLaunchInput) { in.Params.Quick.CPUOffloadGB = 1 }, true},
		{"user argv", func(in *ResolveLaunchInput) { in.Params.ExtraArgs = []string{"--cpu-offload-gb", "1"} }, true},
		{"template argv, equals form", func(in *ResolveLaunchInput) { in.Params.TemplateArgs = []string{"--cpu-offload-gb=0.5"} }, true},
		{"underscore spelling", func(in *ResolveLaunchInput) { in.Params.ExtraArgs = []string{"--cpu_offload_gb=2"} }, true},
		{"manual argv array", func(in *ResolveLaunchInput) {
			in.ContainerOverrides = ContainerOverrides{CommandMode: string(CommandManual), CmdDisplay: `["vllm","serve","/model","--cpu-offload-gb","1"]`}
		}, true},
		// The last value is the one argparse keeps; zero is no offload.
		{"overridden to zero", func(in *ResolveLaunchInput) {
			in.Params.ExtraArgs = []string{"--cpu-offload-gb", "4", "--cpu-offload-gb=0"}
		}, false},
		{"flag inside a model name", func(in *ResolveLaunchInput) {
			in.ContainerOverrides = ContainerOverrides{CommandMode: string(CommandManual), CmdDisplay: `["vllm","serve","/models/--cpu-offload-gb"]`}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, vendor := range []string{"ascend", "kunlunxin"} {
				in := ResolveLaunchInput{Engine: engine, Params: Params{Vendor: vendor, ModelPath: "/model", AssignedGPUs: 1, TensorParallel: 1}}
				tc.change(&in)
				_, err := ResolveLaunch(in)
				var product *messages.ProductError
				gated := errors.As(err, &product) && product.Code() == messages.ErrorAcceleratorFeatureUnsupported && product.Params()["feature"] == "cpu_weight_offload"
				if gated != tc.gated {
					t.Fatalf("%s: gated = %v, want %v (err = %v)", vendor, gated, tc.gated, err)
				}
				if !tc.gated && err != nil {
					t.Fatalf("%s: a launch without CPU weight offload was refused: %v", vendor, err)
				}
			}
			in := ResolveLaunchInput{Engine: engine, Params: Params{Vendor: "nvidia", ModelPath: "/model", AssignedGPUs: 1, TensorParallel: 1}}
			tc.change(&in)
			if _, err := ResolveLaunch(in); err != nil {
				t.Fatalf("the gate reached a vendor that declares CPU weight offload: %v", err)
			}
		})
	}
}

// Ascend leaves out only CPU weight offload, which vllm-ascend refuses itself
// at start. A command the platform cannot read keeps running there, as it
// did before; Kunlun, which leaves out engine sleep and PD, still refuses one.
func TestAscendStillRunsACommandThePlatformCannotRead(t *testing.T) {
	engine, err := SelectEngine("vllm")
	if err != nil {
		t.Fatal(err)
	}
	for vendor, wantCode := range map[string]string{"ascend": "", "kunlunxin": messages.ErrorLaunchFeaturesUnknown} {
		in := ResolveLaunchInput{Engine: engine, Params: Params{Vendor: vendor, ModelPath: "/model", AssignedGPUs: 1, TensorParallel: 1}}
		in.ContainerOverrides = ContainerOverrides{CommandMode: string(CommandManual), CmdDisplay: "vllm serve /model --port 30000"}
		_, err := ResolveLaunch(in)
		var product *messages.ProductError
		got := ""
		if errors.As(err, &product) {
			got = product.Code()
		} else if err != nil {
			t.Fatalf("%s: %v", vendor, err)
		}
		if got != wantCode {
			t.Fatalf("%s: unreadable command answered %q, want %q (err = %v)", vendor, got, wantCode, err)
		}
	}
}

// TestCPUOffloadBytesGuardsEngineAndBounds verifies that CPUOffloadBytes gates
// on engine support (ignoring SGLang), rejects NaN/non-positive values, and
// clamps overflow or +Inf to math.MaxInt64.
func TestCPUOffloadBytesGuardsEngineAndBounds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		engine string
		gb     float64
		want   int64
	}{
		{"vllm normal", EngineVLLM, 2, 2 << 30},
		{"sglang ignores cpu_offload_gb", EngineSGLang, 2, 0},
		{"nan returns zero", EngineVLLM, math.NaN(), 0},
		{"negative returns zero", EngineVLLM, -1, 0},
		{"positive inf clamps", EngineVLLM, math.Inf(1), math.MaxInt64},
		{"huge finite clamps", EngineVLLM, 1e20, math.MaxInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := CPUOffloadBytes(tc.engine, LaunchConfig{CPUOffloadGB: tc.gb}); got != tc.want {
				t.Fatalf("CPUOffloadBytes(%q, %v) = %d, want %d", tc.engine, tc.gb, got, tc.want)
			}
		})
	}
}
