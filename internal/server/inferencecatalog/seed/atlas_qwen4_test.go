package seed

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/inferencemetrics"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/placement"
)

const (
	atlasQwen4Model        = "qwen/qwen4-35b-a3b"
	atlasGB10DFlashSpec    = "nvfp4-atlas-nvidia-gb10-dflash2"
	atlasGB10MTPSpec       = "nvfp4-atlas-nvidia-gb10"
	atlasRyzenDFlashSpec   = "nvfp4-atlas-amd-ryzen-ai-max-dflash2"
	atlasRyzenMTPSpec      = "nvfp4-atlas-amd-ryzen-ai-max"
	atlasQwen4DraftModelID = "radixark/qwen4-35b-a3b-dflash2"
	atlasQwen4DraftBytes   = 790326352
)

var atlasQwen4AllSpecs = []string{
	atlasGB10DFlashSpec,
	atlasGB10MTPSpec,
	atlasRyzenDFlashSpec,
	atlasRyzenMTPSpec,
}

// Both GB10 Atlas profiles match DGX Spark (GB10) and RTX Spark N1X while
// excluding unrelated NVIDIA cards; both Ryzen AI Max profiles match gfx1151
// (Radeon 8060S) while excluding Instinct MI300 (gfx942).
func TestAtlasQwen4ProfilesMatchTargetHardwareOnly(t *testing.T) {
	for _, specName := range []string{atlasGB10DFlashSpec, atlasGB10MTPSpec} {
		_, spec := catalogSpec(t, atlasQwen4Model, specName)
		pred := chipmatch.Predicate{Vendor: spec.GPUs.Vendor, CC: spec.GPUs.CC, Name: spec.GPUs.Name, ArchID: spec.GPUs.ArchID}
		for _, card := range []struct {
			raw, cc string
			want    bool
		}{
			{"NVIDIA GB10", "12.1", true},
			{"NVIDIA RTX Spark N1X (6144-core Blackwell RTX GPU)", "12.1", true},
			{"NVIDIA RTX PRO 6000 Blackwell Server Edition", "12.0", false},
			{"NVIDIA GeForce RTX 5090", "12.0", false},
		} {
			gpu := chipmatch.ReportedGPU(accelerator.NormalizeGPUName(card.raw), "nvidia", "", card.cc)
			if got := chipmatch.Evaluate(gpu, pred).Matched; got != card.want {
				t.Errorf("%s on %s: matched = %v, want %v", specName, card.raw, got, card.want)
			}
		}
	}

	for _, specName := range []string{atlasRyzenDFlashSpec, atlasRyzenMTPSpec} {
		_, spec := catalogSpec(t, atlasQwen4Model, specName)
		pred := chipmatch.Predicate{Vendor: spec.GPUs.Vendor, CC: spec.GPUs.CC, Name: spec.GPUs.Name, ArchID: spec.GPUs.ArchID}
		for _, card := range []struct {
			raw, arch string
			want      bool
		}{
			{"AMD Radeon 8060S", "gfx1151", true},
			{"AMD GPU 0x1586 (gfx1151)", "gfx1151", true},
			{"AMD Instinct MI300X", "gfx942", false},
			{"AMD Radeon 8060S", "", false},
		} {
			gpu := chipmatch.ReportedGPU(accelerator.NormalizeGPUName(card.raw), "amd", card.arch, "")
			if got := chipmatch.Evaluate(gpu, pred).Matched; got != card.want {
				t.Errorf("%s on %s (%s): matched = %v, want %v", specName, card.raw, card.arch, got, card.want)
			}
		}
	}
}

// Single-node placement contracts: GB10 requires 1 card >= 90 GiB (128 GB
// unified memory), Ryzen AI Max requires 1 card >= 48 GiB (64 GB+ unified
// memory), and both reject multi-card or multi-node requests.
func TestAtlasQwen4PlacementContracts(t *testing.T) {
	check := func(specName, vendor string, count, nnodes int, memGiB float64, wantAccept bool) {
		t.Helper()
		_, spec := catalogSpec(t, atlasQwen4Model, specName)
		names := make([]string, count)
		mems := make([]float64, count)
		for i := range names {
			names[i], mems[i] = specName, memGiB
		}
		res, err := placement.Resolve(context.Background(), spec.Placement.Resolver, placement.GPU{
			Count: count, NNodes: nnodes, Vendor: vendor, Names: names, MemoriesGiB: mems, MinMemoryGiB: memGiB,
		})
		if err != nil {
			t.Fatalf("%s resolve error: %v", specName, err)
		}
		if accepted := res.Reason == ""; accepted != wantAccept {
			t.Errorf("%s (%d cards, %d nodes, %.0f GiB): accepted=%v (reason=%q), want %v",
				specName, count, nnodes, memGiB, accepted, res.Reason, wantAccept)
		}
	}

	for _, name := range []string{atlasGB10DFlashSpec, atlasGB10MTPSpec} {
		check(name, "nvidia", 1, 1, 119, true)
		check(name, "nvidia", 1, 1, 64, false)
		check(name, "nvidia", 2, 1, 119, false)
		check(name, "nvidia", 1, 2, 119, false)
	}
	for _, name := range []string{atlasRyzenDFlashSpec, atlasRyzenMTPSpec} {
		check(name, "amd", 1, 1, 60, true)
		check(name, "amd", 1, 1, 112, true)
		check(name, "amd", 1, 1, 32, false)
		check(name, "amd", 2, 1, 60, false)
		check(name, "amd", 1, 2, 60, false)
	}
}

// Both DFlash2 profiles mount the catalog's RadixArk DFlash2 drafter at
// /models/draft and pass --draft-model /models/draft to `spark serve`.
func TestAtlasQwen4DFlash2ProfilesMountCatalogDraft(t *testing.T) {
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	models := map[string]inferencecatalog.InferenceModel{}
	for _, m := range catalog.Models {
		models[m.ModelID] = m
	}
	if _, ok := models[atlasQwen4DraftModelID]; !ok {
		t.Fatalf("catalog lacks component model %q", atlasQwen4DraftModelID)
	}
	for _, name := range []string{atlasGB10DFlashSpec, atlasRyzenDFlashSpec} {
		_, spec := catalogSpec(t, atlasQwen4Model, name)
		if !containsPair(spec.Args, "--draft-model", "/models/draft") {
			t.Errorf("%s args %v lack --draft-model /models/draft", name, spec.Args)
		}
		var draft *inferencecatalog.Component
		for i := range spec.Components {
			if spec.Components[i].MountPath == "/models/draft" {
				draft = &spec.Components[i]
			}
		}
		if draft == nil {
			t.Fatalf("%s has no component mounted at /models/draft", name)
		}
		if draft.Role != "speculative_draft" || draft.ModelID != atlasQwen4DraftModelID || draft.WeightBytes != atlasQwen4DraftBytes {
			t.Errorf("%s draft component = %+v, want role=speculative_draft model_id=%s weight_bytes=%d",
				name, draft, atlasQwen4DraftModelID, atlasQwen4DraftBytes)
		}
	}
}

// Every Atlas profile expands the platform host, port, model path and served
// name cleanly through the callable engine builder.
func TestAtlasQwen4CallableLaunchExpandsPlatformVariables(t *testing.T) {
	for _, name := range atlasQwen4AllSpecs {
		_, spec := catalogSpec(t, atlasQwen4Model, name)
		contract, err := inferenceapi.EffectiveContract(spec.API, inferenceapi.DefaultsInput{Engine: spec.Engine})
		if err != nil {
			t.Fatalf("%s contract: %v", name, err)
		}
		engine, err := deploy.SelectEngine(spec.Engine)
		if err != nil {
			t.Fatalf("%s engine: %v", name, err)
		}
		resolved, err := deploy.ResolveLaunch(deploy.ResolveLaunchInput{
			Engine: engine,
			Params: deploy.Params{
				ModelPath:    "/model",
				ServedName:   "my-qwen4",
				APIPort:      30000,
				TemplateArgs: spec.Args,
				TemplateEnv:  spec.Env,
			},
			Entrypoint:  spec.Entrypoint,
			APIContract: contract,
		})
		if err != nil {
			t.Fatalf("%s ResolveLaunch: %v", name, err)
		}
		if len(resolved.Entrypoint) != 2 || resolved.Entrypoint[0] != "spark" || resolved.Entrypoint[1] != "serve" {
			t.Errorf("%s entrypoint = %v, want [spark serve]", name, resolved.Entrypoint)
		}
		for _, pair := range [][]string{
			{"--host", "0.0.0.0"},
			{"--port", "30000"},
			{"--model-name", "my-qwen4"},
		} {
			if !containsPair(resolved.Argv, pair[0], pair[1]) {
				t.Errorf("%s argv %v lacks %s %s", name, resolved.Argv, pair[0], pair[1])
			}
		}
	}
}

// Every Prometheus family mapped by the Atlas profiles is present in a real
// /metrics capture from `spark serve` and maps into GPUWorks's inference metric
// vocabulary.
func TestAtlasQwen4MetricsMapRealExpositionFamilies(t *testing.T) {
	capture := readAtlasQwen4Capture(t)
	exposed, types := capture.exposed, capture.types

	for _, specName := range atlasQwen4AllSpecs {
		_, spec := catalogSpec(t, atlasQwen4Model, specName)
		if spec.API == nil || spec.API.Metrics == nil {
			t.Fatalf("%s has no api.metrics mapping", specName)
		}
		for source, target := range spec.API.Metrics.Map {
			family, _, _ := strings.Cut(source, "{")
			if !exposed[family] {
				t.Errorf("%s maps %q, which is absent from atlas-qwen4.metrics", specName, source)
			}
			definition, ok := inferencemetrics.Lookup(target.To)
			if !ok {
				t.Errorf("%s maps %q to unknown platform metric %q", specName, source, target.To)
				continue
			}
			// A ratio gauge such as atlas_prefix_cache_hit_rate must land on a
			// gauge, never on a counter that the monitor would take a rate of.
			if got := types[family]; got != string(definition.Kind) {
				t.Errorf("%s maps %s family %q to %s metric %q", specName, got, source, definition.Kind, target.To)
			}
		}
	}
}

// atlasQwen4Capture is the real /metrics response from `spark serve` in
// internal/inferencemetrics/testdata/atlas-qwen4.metrics.
type atlasQwen4Capture struct {
	exposed map[string]bool   // family names, histogram suffixes folded in
	types   map[string]string // family -> # TYPE
	series  []string          // sample lines, name and labels without the value
}

func readAtlasQwen4Capture(t *testing.T) atlasQwen4Capture {
	t.Helper()
	raw, err := os.ReadFile("../../../inferencemetrics/testdata/atlas-qwen4.metrics")
	if err != nil {
		t.Fatal(err)
	}
	capture := atlasQwen4Capture{exposed: map[string]bool{}, types: map[string]string{}}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if fields := strings.Fields(line); len(fields) == 4 && fields[0] == "#" && fields[1] == "TYPE" {
			capture.types[fields[2]] = fields[3]
			continue
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		series, _, _ := strings.Cut(line, " ")
		capture.series = append(capture.series, series)
		name, _, _ := strings.Cut(series, "{")
		capture.exposed[name] = true
		for _, suffix := range []string{"_bucket", "_sum", "_count"} {
			if trimmed, ok := strings.CutSuffix(name, suffix); ok {
				capture.exposed[trimmed] = true
			}
		}
	}
	return capture
}

// Some Atlas families only carry data under a particular launch. Mapping one
// on a spec that launches differently is not harmless: monitoring then shows a
// flat 0% hit rate where it should show no data, or a speculative-decoding
// panel that can never fill.
var atlasQwen4LaunchGatedFamilies = []struct {
	prefix string // family name prefix
	flag   string // the `spark serve` argument the spec must pass
	value  string // the argument's value; empty for a bare flag
}{
	// The prefix cache counts hits only when it is on; without
	// --enable-prefix-caching=true the families are still exposed, pinned at 0
	// (the capture shows hits and misses both 0).
	{prefix: "atlas_prefix_cache_", flag: "--enable-prefix-caching", value: "true"},
	// The vllm:spec_decode_* token counters come from the DFlash2 path. The
	// native MTP path (--speculative --num-drafts N) reports only
	// atlas_spec_decode_verify_total{k,outcome}; the capture has them because
	// it was taken from a DFlash2 launch, which the test checks below.
	{prefix: "vllm:spec_decode_", flag: "--dflash"},
}

// Every family an Atlas spec maps is one its own launch arguments make the
// engine fill: prefix-cache families only with prefix caching on, the vLLM
// speculative-decoding token counters only on the DFlash2 path.
func TestAtlasQwen4MetricsMapOnlyFamiliesTheLaunchFills(t *testing.T) {
	capture := readAtlasQwen4Capture(t)

	// The capture is evidence for the vllm:spec_decode_* families only as far
	// as it came from a DFlash2 launch: every speculative verify it counted
	// must be a DFlash2 one.
	verifies := 0
	for _, series := range capture.series {
		if !strings.HasPrefix(series, "atlas_spec_decode_verify_total{") {
			continue
		}
		verifies++
		if !strings.Contains(series, `k="dflash"`) {
			t.Errorf("capture series %s is not a DFlash2 verify; the capture no longer shows which launch fills vllm:spec_decode_*", series)
		}
	}
	if verifies == 0 {
		t.Error("capture has no atlas_spec_decode_verify_total series to tell which speculative path it came from")
	}

	for _, specName := range atlasQwen4AllSpecs {
		_, spec := catalogSpec(t, atlasQwen4Model, specName)
		if spec.API == nil || spec.API.Metrics == nil {
			t.Fatalf("%s has no api.metrics mapping", specName)
		}
		for source := range spec.API.Metrics.Map {
			for _, gate := range atlasQwen4LaunchGatedFamilies {
				if !strings.HasPrefix(source, gate.prefix) {
					continue
				}
				launched := slices.Contains(spec.Args, gate.flag)
				if gate.value != "" {
					launched = containsPair(spec.Args, gate.flag, gate.value)
				}
				if !launched {
					want := gate.flag
					if gate.value != "" {
						want += "=" + gate.value
					}
					t.Errorf("%s maps %q, which only carries data with %s, and the spec does not pass it", specName, source, want)
				}
			}
		}
	}
}
