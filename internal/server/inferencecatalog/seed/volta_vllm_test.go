package seed

import (
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
)

// voltaRunner and onecatRunner are the engine images built for sm_70: the
// 1Cat-vLLM runner and 1CatRT 2.0 (build/onecat-runner), which replaced it
// upstream. Both stay out of the system image catalog (catalog: false in the
// runner matrix), so a V100 reaches them only through a spec that names one
// and pins cc 7.0.
const (
	voltaRunner  = "gpuworks/gpuworks-runner:cuda12.8-v100-vllm1cat1.5.1-r1"
	onecatRunner = "quay.io/gpuworks/gpuworks-runner:cuda12.8-v100-onecat2.0.0-r1@sha256:52c0048899e626c9bff480b053b7dec56f7af215a6bc4ad1cb07a5bb1a978383"
)

// The 1Cat-vLLM specs were run on Aliyun gn6v (V100-SXM2-16GB) and gn6e
// (V100-SXM2-32GB): V100 has no bf16, and 1Cat-vLLM was only verified with its
// Volta attention backend named explicitly. The 1CatRT specs run onecat serve
// through the callable engine (4 x V100-SXM2-32GB, December 2026): the
// platform's facts are the template's to place, the weight pack lives in the
// managed cache directory passed as --cache-dir, and readiness is /ready
// (/health answers before the model has loaded).
func TestVoltaSpecsUseTheVoltaRunnerWithVerifiedArgs(t *testing.T) {
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	volta, onecat := 0, 0
	for _, model := range catalog.Models {
		for _, spec := range model.Specs {
			where := model.ModelID + "/" + spec.Name
			pinned := spec.GPUs.Vendor == "nvidia" && spec.GPUs.CC == "7.0"
			if (spec.Image == voltaRunner || spec.Image == onecatRunner) != pinned {
				t.Errorf("%s: image %s with gpus %+v; the Volta runners and cc 7.0 go together", where, spec.Image, spec.GPUs)
				continue
			}
			if !pinned {
				continue
			}
			volta++
			args := strings.Join(spec.Args, " ")
			if spec.Image == onecatRunner {
				onecat++
				checkOnecatSpec(t, where, spec)
				continue
			}
			if spec.Engine != "vllm" || !strings.Contains(args, "--dtype float16") || !strings.Contains(args, "--attention-backend FLASH_ATTN_V100") {
				t.Errorf("%s: engine %s args %q", where, spec.Engine, args)
			}
			if !strings.HasPrefix(spec.DisplayNameEN, "V100 (Volta)") || !strings.HasPrefix(spec.DisplayNameZHCN, "V100 (Volta)") {
				t.Errorf("%s is named %q / %q", where, spec.DisplayNameZHCN, spec.DisplayNameEN)
			}
		}
	}
	if volta == 0 || onecat == 0 {
		t.Fatalf("V100 specs: %d, of which 1CatRT: %d", volta, onecat)
	}
}

func checkOnecatSpec(t *testing.T, where string, spec inferencecatalog.InferenceSpec) {
	t.Helper()
	args := strings.Join(spec.Args, " ")
	if spec.Engine != "callable" || !slices.Equal(spec.Entrypoint, []string{"/opt/1catrt/bin/onecat"}) {
		t.Errorf("%s: engine %s entrypoint %v", where, spec.Engine, spec.Entrypoint)
	}
	for _, want := range []string{"serve --model ${GPUWORKS_MODEL_PATH} --served-name ${GPUWORKS_SERVED_MODEL_NAME}",
		"--host ${GPUWORKS_API_HOST} --port ${GPUWORKS_API_PORT}", "--tp ${GPUWORKS_GPU_COUNT}", "--cache-dir /var/cache/onecat"} {
		if !strings.Contains(args, want) {
			t.Errorf("%s: args %q lack %q", where, args, want)
		}
	}
	if len(spec.Dirs) != 1 || spec.Dirs[0].MountPath != "/var/cache/onecat" || spec.Dirs[0].LimitBytes < spec.WeightBytes {
		t.Errorf("%s: dirs %+v must hold the weight pack (%d bytes) at /var/cache/onecat", where, spec.Dirs, spec.WeightBytes)
	}
	if !spec.MemlockUnlimited || spec.API == nil || spec.API.HealthEndpoint != "/ready" || len(spec.ImageSources) != 1 {
		t.Errorf("%s: memlock %v api %+v sources %v", where, spec.MemlockUnlimited, spec.API, spec.ImageSources)
	}
	for _, c := range spec.Components {
		if c.Role == "speculative_draft" && (c.MountPath != "/models/draft" || !strings.Contains(args, "--dflash2-dir /models/draft")) {
			t.Errorf("%s: draft mounted at %s, args %q", where, c.MountPath, args)
		}
	}
}

// A V100 node gets a Volta spec of Qwen3-0.6B (1CatRT, listed before the
// 1Cat-vLLM one), and no other NVIDIA card does.
func TestQwen3SmallPicksTheVoltaSpecOnlyOnV100(t *testing.T) {
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(catalog.Models, func(m inferencecatalog.InferenceModel) bool { return m.ModelID == "qwen/qwen3-0.6b" })
	if index < 0 {
		t.Fatal("qwen/qwen3-0.6b is missing")
	}
	model := catalog.Models[index]
	specs := make([]chipmatch.Spec, len(model.Specs))
	for i, spec := range model.Specs {
		specs[i] = chipmatch.Spec{Name: spec.Name, GPUs: chipmatch.Predicate{Vendor: spec.GPUs.Vendor, CC: spec.GPUs.CC, Name: spec.GPUs.Name}, Quantization: spec.Weights.Quantization}
	}
	for _, card := range []struct {
		name, cc string
		volta    bool
	}{
		{"Tesla V100-SXM2-16GB", "7.0", true},
		{"Tesla V100-SXM2-32GB", "7.0", true},
		{"Tesla T4", "7.5", false},
		{"NVIDIA A10", "8.6", false},
	} {
		selection := chipmatch.Select(chipmatch.ReportedGPU(card.name, "nvidia", "", card.cc), specs, nil)
		got := selection.SpecIndex >= 0 && model.Specs[selection.SpecIndex].Image == onecatRunner
		if got != card.volta {
			t.Errorf("%s (cc %s): selected %+v, Volta spec = %v", card.name, card.cc, selection, got)
		}
	}
}
