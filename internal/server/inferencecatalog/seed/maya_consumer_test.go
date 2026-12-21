package seed

import (
	"context"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/placement"
)

const mayaModel = "deepseek-ai/deepseek-v4.1-flash-1214"

var mayaSpecs = []string{
	"maya-xs-nvidia-rtx4090-48g",
	"maya-xs-nvidia-rtx3090-x2",
	"maya-xs-nvidia-rtx5090-32g",
	"maya-xs-nvidia-rtx5090-96g",
}

// All four consumer-card specs run the same Project Maya image and the same
// nine weight files; only the card gate differs.
func TestMayaConsumerSpecsShareOneEngineAndWeightSet(t *testing.T) {
	for _, name := range mayaSpecs {
		_, spec := catalogSpec(t, mayaModel, name)
		if spec.Engine != "callable" || spec.Image != "quay.io/gpuworks/gpuworks-runner:cuda13.0-maya1.2.19-r4@sha256:48d1d92b5e2a9eb2dc1e083374fe09ba6384bdd9919728cad8f3e0fbd81621bb" {
			t.Errorf("%s: engine %q image %q", name, spec.Engine, spec.Image)
		}
		if want := []string{"swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:cuda13.0-maya1.2.19-r4@sha256:48d1d92b5e2a9eb2dc1e083374fe09ba6384bdd9919728cad8f3e0fbd81621bb"}; !slices.Equal(spec.ImageSources, want) {
			t.Errorf("%s: image_sources = %v, want %v", name, spec.ImageSources, want)
		}
		if !slices.Equal(spec.Entrypoint, []string{"/opt/maya/gpuworks-entrypoint.sh"}) {
			t.Errorf("%s: entrypoint = %v", name, spec.Entrypoint)
		}
		if !spec.MemlockUnlimited || spec.StartTimeoutSec < 3600 {
			t.Errorf("%s: memlock_unlimited %v, start_timeout_sec %d", name, spec.MemlockUnlimited, spec.StartTimeoutSec)
		}
		if len(spec.Dirs) != 1 || spec.Dirs[0].Name != "maya-state" || spec.Dirs[0].MountPath != "/var/cache/maya" {
			t.Errorf("%s: dirs = %+v", name, spec.Dirs)
		}
		// Maya-XS 278,123,497,220 + dspark 4,251,824,714 + vision 970,556,746.
		if spec.Weights.Quantization != "maya-xs" || spec.WeightBytes != 283345878680 {
			t.Errorf("%s: weights = %+v (%d bytes)", name, spec.Weights, spec.WeightBytes)
		}
		sources := map[string]string{}
		for _, source := range spec.Weights.Sources {
			sources[source.Provider+" "+source.RepoID] = source.Revision
		}
		wantSources := map[string]string{
			"huggingface peasantsmith/DeepSeek-V4.1-Flash-1214-Maya-GGUF": "5e71ff63eef9af739a935b8577391a9487c625be",
			"modelscope gpuworks/DeepSeek-V4.1-Flash-1214-Maya-GGUF":      "59e986b5ae298e95e8be3f8fa8027841afa7c185",
		}
		if len(sources) != len(wantSources) {
			t.Errorf("%s: weight sources = %+v", name, spec.Weights.Sources)
		}
		for key, revision := range wantSources {
			if sources[key] != revision {
				t.Errorf("%s: %s revision = %q, want %q", name, key, sources[key], revision)
			}
		}
		// The measured defaults, in the order the adapter documents them.
		args := strings.Join(spec.Args, " ")
		for _, want := range []string{
			"--model ${GPUWORKS_MODEL_PATH}", "--host ${GPUWORKS_API_HOST}", "--port ${GPUWORKS_API_PORT}",
			"--served-model-name ${GPUWORKS_SERVED_MODEL_NAME}", "--max-context 262144", "--parallel 4",
			"--dspark on", "--vision on", "--quant Maya-XS",
		} {
			if !strings.Contains(args, want) {
				t.Errorf("%s: args %q lack %q", name, args, want)
			}
		}
		if spec.API == nil || spec.API.HealthEndpoint != "/health" || len(spec.API.Operations) != 1 ||
			spec.API.Operations[0].Type != inferenceapi.OperationChat {
			t.Errorf("%s: api = %+v", name, spec.API)
			continue
		}
		if spec.API.Metrics == nil || spec.API.Metrics.Endpoint != "/metrics/prometheus" || spec.API.Metrics.Inherit != "" {
			t.Errorf("%s: metrics = %+v", name, spec.API.Metrics)
		} else if got := spec.API.Metrics.Map["llamacpp:prompt_tokens_cached_total"].To; got != "prompt_tokens_cache_hit_total" {
			t.Errorf("%s: cached-token metric maps to %q", name, got)
		}
		for path, want := range map[string]inferenceapi.MetricTarget{
			"timings.prompt_ms":    {To: "prefill_seconds", Scale: 0.001},
			"timings.predicted_ms": {To: "decode_seconds", Scale: 0.001},
		} {
			if got := spec.API.RequestStats[path]; got != want {
				t.Errorf("%s: request_stats[%s] = %+v, want %+v", name, path, got, want)
			}
		}
	}
}

// Each spec matches only its own card family by name, and its resolver
// accepts the card's real memory (what nvidia-smi reports in GiB) while
// refusing the other variants of the family, so the 32 GB and 96 GB RTX 5090
// are never both admitted and a 24 GB RTX 4090 is refused.
func TestMayaConsumerSpecsGateOnTheCardAndItsMemory(t *testing.T) {
	cards := []struct {
		raw, cc string
	}{
		{"NVIDIA GeForce RTX 3090", "8.6"},
		{"NVIDIA GeForce RTX 3080", "8.6"},
		{"NVIDIA GeForce RTX 4090", "8.9"},
		{"NVIDIA GeForce RTX 5090", "12.0"},
		{"NVIDIA GeForce RTX 5080", "12.0"},
		{"NVIDIA RTX PRO 6000 Blackwell Server Edition", "12.0"},
		{"NVIDIA A100-SXM4-80GB", "8.0"},
		{"NVIDIA GB10", "12.1"},
	}
	byName := map[string]string{
		"maya-xs-nvidia-rtx4090-48g": "NVIDIA GeForce RTX 4090",
		"maya-xs-nvidia-rtx3090-x2":  "NVIDIA GeForce RTX 3090",
		"maya-xs-nvidia-rtx5090-32g": "NVIDIA GeForce RTX 5090",
		"maya-xs-nvidia-rtx5090-96g": "NVIDIA GeForce RTX 5090",
	}
	for name, card := range byName {
		_, spec := catalogSpec(t, mayaModel, name)
		predicate := chipmatch.Predicate{Vendor: spec.GPUs.Vendor, CC: spec.GPUs.CC, Name: spec.GPUs.Name}
		for _, c := range cards {
			gpu := chipmatch.ReportedGPU(accelerator.NormalizeGPUName(c.raw), "nvidia", "", c.cc)
			if got := chipmatch.Evaluate(gpu, predicate).Matched; got != (c.raw == card) {
				t.Errorf("%s on %s: matched = %v", name, c.raw, got)
			}
		}
	}

	resolve := func(spec string, count int, gib float64) placement.Result {
		t.Helper()
		_, s := catalogSpec(t, mayaModel, spec)
		result, err := placement.Resolve(context.Background(), s.Placement.Resolver,
			placement.GPU{Count: count, NNodes: 1, Vendor: "nvidia", MinMemoryGiB: gib})
		if err != nil {
			t.Fatalf("%s: %v", spec, err)
		}
		return result
	}
	cases := []struct {
		spec   string
		count  int
		gib    float64
		accept int64 // admitted MiB per card, 0 for a refusal
	}{
		{"maya-xs-nvidia-rtx4090-48g", 1, 47.99, 44032},
		{"maya-xs-nvidia-rtx4090-48g", 1, 23.99, 0}, // the 24 GB card
		{"maya-xs-nvidia-rtx4090-48g", 2, 47.99, 0},
		{"maya-xs-nvidia-rtx3090-x2", 2, 24, 22016},
		{"maya-xs-nvidia-rtx3090-x2", 1, 24, 0},
		{"maya-xs-nvidia-rtx3090-x2", 4, 24, 0},
		{"maya-xs-nvidia-rtx5090-32g", 1, 31.84, 28672},
		{"maya-xs-nvidia-rtx5090-32g", 1, 95.59, 0}, // the 96 GB card has its own spec
		{"maya-xs-nvidia-rtx5090-32g", 2, 31.84, 0},
		{"maya-xs-nvidia-rtx5090-96g", 1, 95.59, 88064},
		{"maya-xs-nvidia-rtx5090-96g", 1, 31.84, 0},
		{"maya-xs-nvidia-rtx5090-96g", 2, 95.59, 0},
	}
	for _, tc := range cases {
		got := resolve(tc.spec, tc.count, tc.gib)
		if (tc.accept == 0) != (got.Reason != "") || got.GPUMemoryMiBPerDevice != tc.accept {
			t.Errorf("%s with %d x %.2f GiB: %+v, want accept %d MiB", tc.spec, tc.count, tc.gib, got, tc.accept)
		}
		// The scheduler counts 90% of a card for a callable engine (its default
		// gpu_memory_utilization), so a larger claim never fits the card.
		if limit := 0.9 * tc.gib * 1024; tc.accept > 0 && float64(tc.accept) > limit {
			t.Errorf("%s claims %d MiB a card, more than the %.0f MiB the scheduler counts on a %.2f GiB card", tc.spec, tc.accept, limit, tc.gib)
		}
	}
}
