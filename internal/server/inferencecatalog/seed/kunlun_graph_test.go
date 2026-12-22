package seed

import (
	"encoding/json"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
)

// Use the write boundary and real engine renderer: dropping the template flag
// alone is insufficient if materialization restores eager mode or loses the
// runner-specific Gated DeltaNet graph boundaries.
func TestBuiltinKunlunQwen38DefaultsToPiecewiseGraph(t *testing.T) {
	_, spec := catalogSpec(t, "qwen/qwen3.8-27b", "bf16-vllm-kunlun-p800-xre502146")
	engine, err := deploy.SelectEngine(spec.Engine)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		raw   map[string]any
		eager bool
	}{
		{name: "template defaults"},
		{name: "explicit off", raw: map[string]any{"enforce_eager": false}},
		{name: "compatibility override", raw: map[string]any{"enforce_eager": true}, eager: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			materialized, err := deploy.Materialize(deploy.MaterializeInput{
				Engine: spec.Engine, EngineVersion: "0.25.1", Raw: tc.raw, TemplateArgs: spec.Args,
			})
			if err != nil {
				t.Fatal(err)
			}
			launch, err := deploy.ResolveLaunch(deploy.ResolveLaunchInput{
				Engine: engine, Image: spec.Image, Entrypoint: spec.Entrypoint, APIContract: spec.API,
				Params: deploy.Params{
					Vendor: "kunlunxin", RuntimeDriver: "docker", ModelPath: "/model", APIPort: 30000,
					AssignedGPUs: 1, TensorParallel: 1, NNodes: 1,
					Quick: materialized.Quick, TemplateArgs: materialized.TemplateResidual,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, eager := deploy.LaunchFlag(launch.Argv, "--enforce-eager"); eager != tc.eager {
				t.Fatalf("enforce-eager = %t, want %t", eager, tc.eager)
			}
			graph, found := deploy.LaunchFlag(launch.Argv, "--compilation-config")
			var config struct {
				Mode         int             `json:"mode"`
				GraphMode    string          `json:"cudagraph_mode"`
				Backend      string          `json:"backend"`
				Sizes        []int           `json:"cudagraph_capture_sizes"`
				SplittingOps []string        `json:"splitting_ops"`
				PassConfig   map[string]bool `json:"pass_config"`
			}
			if !found || json.Unmarshal([]byte(graph), &config) != nil || config.Mode != 3 || config.GraphMode != "PIECEWISE" || config.Backend != "eager" {
				t.Fatalf("missing runner-specific piecewise graph configuration: %q", graph)
			}
			if !slices.Equal(config.Sizes, []int{1}) || materialized.Quick.MaxNumSeqs != 0 || slices.Contains(spec.Args, "--max-model-len") || slices.Contains(spec.Args, "--max-num-batched-tokens") || materialized.Quick.Dtype != "float16" {
				t.Fatal("expected single-stream graph capture and engine-sized budgets on the FP16 general profile")
			}
			for _, pass := range []string{"fuse_norm_quant", "fuse_act_quant"} {
				if enabled, present := config.PassConfig[pass]; !present || enabled {
					t.Fatalf("unvalidated fusion %s must be explicitly disabled", pass)
				}
			}
			// These stateful operations must stay outside captured regions. In
			// particular both the model wrapper and XPU GDN kernel need splits.
			for _, op := range []string{
				"vllm::unified_attention_with_output", "vllm::qwen_gdn_attention_core",
				"vllm::gdn_attention_core_xpu", "vllm::gdn_attention_core",
				"vllm::unified_kv_cache_update", "vllm::unified_mla_kv_cache_update",
			} {
				if !slices.Contains(config.SplittingOps, op) {
					t.Errorf("missing stateful graph boundary %s", op)
				}
			}
			if len(config.SplittingOps) != 18 || commandFlagCount(launch.Argv, "--compilation-config") != 1 {
				t.Fatal("runner graph boundary list or argument count changed")
			}
		})
	}
}

func TestBuiltinKunlunSmallQwenLaunch(t *testing.T) {
	_, spec := catalogSpec(t, "qwen/qwen3-0.6b", "bf16-vllm-kunlun-p800-xre502146")
	checkKunlunSmallQwenLaunch(t, spec)
}

func checkKunlunSmallQwenLaunch(t *testing.T, spec inferencecatalog.InferenceSpec) {
	t.Helper()
	engine, err := deploy.SelectEngine(spec.Engine)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		raw     map[string]any
		context string
	}{
		{name: "automatic", context: "auto"},
		{name: "explicit context", raw: map[string]any{"max_model_len": 4096}, context: "4096"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mat, err := deploy.Materialize(deploy.MaterializeInput{
				Engine: spec.Engine, TemplateArgs: spec.Args, Raw: tc.raw,
			})
			if err != nil {
				t.Fatal(err)
			}
			launch, err := deploy.ResolveLaunch(deploy.ResolveLaunchInput{
				Engine: engine, Image: spec.Image, Entrypoint: spec.Entrypoint, APIContract: spec.API,
				Params: deploy.Params{Vendor: "kunlunxin", RuntimeDriver: "docker", ModelPath: "/model",
					APIPort: 30000, AssignedGPUs: 1, TensorParallel: 1, NNodes: 1,
					Quick: mat.Quick, TemplateArgs: mat.TemplateResidual},
			})
			if err != nil {
				t.Fatal(err)
			}
			args := launch.Argv
			ctx, _ := deploy.LaunchFlag(args, "--max-model-len")
			if ctx != tc.context || !slices.Contains(args, "--enable-prefix-caching") {
				t.Fatalf("unexpected context or prefix cache argument: %v", args)
			}
			for _, flag := range []string{"--max-num-seqs", "--max-num-batched-tokens", "--enforce-eager", "--no-enable-prefix-caching"} {
				if slices.Contains(args, flag) {
					t.Errorf("unexpected %s in %v", flag, args)
				}
			}
			graph, _ := deploy.LaunchFlag(args, "--compilation-config")
			var cfg struct {
				GraphMode string `json:"cudagraph_mode"`
				Sizes     []int  `json:"cudagraph_capture_sizes"`
			}
			if spec.Env["VLLM_USE_V2_MODEL_RUNNER"] != "0" || json.Unmarshal([]byte(graph), &cfg) != nil || cfg.GraphMode != "PIECEWISE" || !slices.Equal(cfg.Sizes, []int{1, 2, 4}) {
				t.Fatalf("unexpected decode graph: %s", graph)
			}
		})
	}
}
