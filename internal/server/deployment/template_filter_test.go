package deployment

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var (
	_ TemplateCatalog  = (*store.Store)(nil)
	_ DetectedCards    = (*store.Store)(nil)
	_ OnlineCardReader = (*store.Store)(nil)
	_ ChipReader       = (*store.Store)(nil)
)

var errTemplateRead = errors.New("disk I/O error")

// templateFake is a catalog, the nodes with their cards and the distinct
// cards ever detected. fail breaks a read by the name calls records it under.
type templateFake struct {
	models   []store.InferenceModel
	detected []store.DetectedGPU
	online   []store.DetectedGPU
	nodes    []store.Node
	fail     map[string]error
	calls    []string
}

func (f *templateFake) read(name string) error {
	f.calls = append(f.calls, name)
	return f.fail[name]
}

func (f *templateFake) wantCalls(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(f.calls, want) {
		t.Fatalf("reads = %q, want %q", f.calls, want)
	}
}

func (f *templateFake) ListInferenceModels() ([]store.InferenceModel, error) {
	if err := f.read("catalog"); err != nil {
		return nil, err
	}
	return f.models, nil
}

func (f *templateFake) ListDistinctDetectedGPUs() ([]store.DetectedGPU, error) {
	if err := f.read("detected"); err != nil {
		return nil, err
	}
	return f.detected, nil
}

func (f *templateFake) ListDistinctOnlineDetectedGPUs() ([]store.DetectedGPU, error) {
	if err := f.read("online"); err != nil {
		return nil, err
	}
	return f.online, nil
}

func (f *templateFake) FleetNodes() ([]store.Node, error) {
	if err := f.read("fleet"); err != nil {
		return nil, err
	}
	return f.nodes, nil
}

func (f *templateFake) NodeWithGPUs(uuid string) (*store.Node, error) {
	if err := f.read("node " + uuid); err != nil {
		return nil, err
	}
	for _, node := range f.nodes {
		if node.UUID == uuid {
			return &node, nil
		}
	}
	return nil, store.ErrNotFound
}

// hardwareTemplate has a spec for each way a card is matched, and denies fp8
// on the H100.
func hardwareTemplate() store.InferenceModel {
	spec := func(name, engine, quantization, gpus string) store.InferenceSpecRow {
		return store.InferenceSpecRow{Name: name, Source: "upstream", Engine: engine, Quantization: quantization, GPUs: gpus}
	}
	return store.InferenceModel{
		ModelID: "acme/hardware", DisplayTitle: "Hardware Support", Source: "upstream",
		Unsupported: `[{"gpus":{"vendor":"nvidia","name":"H100"},"quantization":"fp8","reason":"known fp8 failure"}]`,
		Specs: []store.InferenceSpecRow{
			spec("nv-general", "vllm", "bf16", `{"vendor":"nvidia","cc":">=8.0"}`),
			spec("nv-specific", "sglang", "bf16", `{"vendor":"nvidia","name":"H100","cc":"9.0"}`),
			spec("nv-denied", "vllm", "fp8", `{"vendor":"nvidia","name":"H100","cc":"9.0"}`),
			spec("ascend", "vllm", "bf16", `{"vendor":"ascend","name":"910B4"}`),
			spec("amd", "vllm", "bf16", `{"vendor":"amd","name":"8060S","arch_id":"gfx1151"}`),
			spec("apple", "vllm", "bf16", `{"vendor":"apple"}`),
		},
	}
}

func specNames(models []store.InferenceModel) []string {
	var names []string
	for _, model := range models {
		for _, spec := range model.Specs {
			names = append(names, spec.Name)
		}
	}
	return names
}

func wantTemplateError(t *testing.T, err error, kind Kind, text string) {
	t.Helper()
	if err == nil || KindOf(err) != kind || !strings.HasPrefix(err.Error(), text) {
		t.Fatalf("err = %v (kind %d), want kind %d: %s", err, KindOf(err), kind, text)
	}
}

func TestFilterTemplatesKeeps(t *testing.T) {
	user := flatAPIFixture("me/custom", "mine")
	user.Specs[0].Source = "user"
	all := []string{"nv-general", "nv-specific", "nv-denied", "ascend", "amd", "apple", "mine"}
	for _, tc := range []struct {
		name   string
		filter TemplateFilter
		want   []string
	}{
		{"nothing asked", TemplateFilter{}, all},
		{"a vendor without a GPU", TemplateFilter{Vendor: "amd"}, all},
		{"id", TemplateFilter{Query: " CUSTOM "}, []string{"mine"}},
		{"title", TemplateFilter{Query: "hardware support"}, all[:6]},
		{"no such text", TemplateFilter{Query: "none"}, nil},
		{"engine", TemplateFilter{Engine: " SGLang "}, []string{"nv-specific"}},
		{"source", TemplateFilter{Source: "User"}, []string{"mine"}},
		{"most specific first, denied left out", TemplateFilter{GPU: "NVIDIA H100", Vendor: "nvidia", CC: "9.0"}, []string{"nv-specific", "nv-general", "mine"}},
		{"engine and GPU", TemplateFilter{Engine: "sglang", GPU: "H100", Vendor: "nvidia", CC: "9"}, []string{"nv-specific"}},
		{"vendor known by the GPU's name", TemplateFilter{GPU: "Ascend 910B4"}, []string{"ascend"}},
		{"a GPU nobody knows runs nothing", TemplateFilter{GPU: "NoSuchChipXYZ"}, nil},
		{"architecture", TemplateFilter{GPU: "Radeon 8060S", Vendor: "amd", ArchID: "gfx1151"}, []string{"amd"}},
		{"another architecture", TemplateFilter{GPU: "Radeon 8060S", Vendor: "amd", ArchID: "gfx942"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &templateFake{models: []store.InferenceModel{hardwareTemplate(), user}}
			kept, err := FilterTemplates(f, tc.filter)
			if err != nil {
				t.Fatal(err)
			}
			if got := specNames(kept); !slices.Equal(got, tc.want) {
				t.Fatalf("kept %q, want %q", got, tc.want)
			}
			for _, model := range kept {
				if len(model.Specs) == 0 {
					t.Fatalf("%s is kept without a spec", model.ModelID)
				}
			}
			f.wantCalls(t, "catalog")
			if len(f.models[0].Specs) != 6 || len(f.models[1].Specs) != 1 {
				t.Fatal("the filter changed the models it read")
			}
		})
	}
}

func TestFilterTemplatesRefusals(t *testing.T) {
	const archAlone, ccInvalid = "arch_id requires gpu", "cc must be positive and requires gpu"
	brokenSpec, brokenRules := hardwareTemplate(), hardwareTemplate()
	brokenSpec.Specs[1].GPUs = `[]`
	brokenRules.Unsupported = `{}`
	for _, tc := range []struct {
		name   string
		filter TemplateFilter
		model  store.InferenceModel
		text   string
	}{
		{"architecture alone", TemplateFilter{ArchID: "gfx1151"}, hardwareTemplate(), archAlone},
		{"architecture before cc", TemplateFilter{ArchID: "gfx1151", CC: "abc"}, hardwareTemplate(), archAlone},
		{"cc alone", TemplateFilter{CC: "9.0"}, hardwareTemplate(), ccInvalid},
		{"cc no number", TemplateFilter{GPU: "H100", CC: "abc"}, hardwareTemplate(), ccInvalid},
		{"cc zero", TemplateFilter{GPU: "H100", CC: "0"}, hardwareTemplate(), ccInvalid},
		{"cc negative", TemplateFilter{GPU: "H100", CC: "-1"}, hardwareTemplate(), ccInvalid},
		{"cc NaN", TemplateFilter{GPU: "H100", CC: "NaN"}, hardwareTemplate(), ccInvalid},
		{"cc infinite", TemplateFilter{GPU: "H100", CC: "Inf"}, hardwareTemplate(), ccInvalid},
		{"with nothing left to filter", TemplateFilter{CC: "abc", Weight: TemplateWeight{Repo: "org/none"}}, hardwareTemplate(), ccInvalid},
		{"broken predicate", TemplateFilter{GPU: "H100", Vendor: "nvidia"}, brokenSpec, "spec nv-specific has invalid gpus predicate: "},
		{"broken predicate, vendor unknown", TemplateFilter{GPU: "NoSuchChipXYZ"}, brokenSpec, "spec nv-specific has invalid gpus predicate: "},
		{"broken unsupported rules", TemplateFilter{GPU: "H100"}, brokenRules, "json: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &templateFake{models: []store.InferenceModel{tc.model}}
			kept, err := FilterTemplates(f, tc.filter)
			wantTemplateError(t, err, KindInvalid, tc.text)
			if kept != nil {
				t.Fatalf("a refused filter kept %q", specNames(kept))
			}
			f.wantCalls(t, "catalog")
		})
	}
	f := &templateFake{fail: map[string]error{"catalog": errTemplateRead}}
	_, err := FilterTemplates(f, TemplateFilter{CC: "abc"})
	wantTemplateError(t, err, KindInternal, errTemplateRead.Error())
}

func TestFilterTemplatesByTheRepositoryRootOfItsWeights(t *testing.T) {
	model := flatAPIFixture("org/repo", "root")
	model.Specs[0].WeightSources = `[{"provider":"huggingface","repo_id":"org/repo","revision":"abc"}]`
	other := model.Specs[0]
	other.Name, other.WeightSources = "gguf", `[{"provider":"huggingface","repo_id":"org/repo","revision":"abc","subfolder":"gguf"}]`
	model.Specs = append(model.Specs, other)
	for _, tc := range []struct {
		weight TemplateWeight
		want   []string
	}{
		{TemplateWeight{}, []string{"root", "gguf"}},
		{TemplateWeight{Provider: "huggingface", Revision: "abc"}, []string{"root", "gguf"}},
		{TemplateWeight{"huggingface", "org/repo", "abc"}, []string{"root"}},
		{TemplateWeight{"modelscope", "org/repo", "abc"}, nil},
		{TemplateWeight{"huggingface", "org/repo-new", "abc"}, nil},
		{TemplateWeight{"huggingface", "org/repo", "def"}, nil},
		{TemplateWeight{"huggingface", "org/repo", ""}, nil},
	} {
		kept, err := FilterTemplates(&templateFake{models: []store.InferenceModel{model}}, TemplateFilter{Weight: tc.weight})
		if err != nil {
			t.Fatal(err)
		}
		if got := specNames(kept); !slices.Equal(got, tc.want) {
			t.Fatalf("%+v keeps %q, want %q", tc.weight, got, tc.want)
		}
	}
}

// A card of no known vendor is tried against every vendor a spec declares,
// but never runs a spec that says nothing about the card itself.
func TestMatchingSpecsOfACardWithoutAVendor(t *testing.T) {
	model := hardwareTemplate()
	for _, tc := range []struct {
		gpu  chipmatch.GPU
		want []string
	}{
		{chipmatch.GPU{Name: "NoSuchChipXYZ"}, nil},
		{chipmatch.GPU{Name: "910B4"}, []string{"ascend"}},
		{chipmatch.GPU{Name: "NoSuchChipXYZ", CC: 8.6}, []string{"nv-general"}},
	} {
		matched, err := matchingTemplateSpecs(model, tc.gpu)
		if err != nil {
			t.Fatal(err)
		}
		if got := specNames([]store.InferenceModel{{Specs: matched}}); !slices.Equal(got, tc.want) {
			t.Fatalf("%+v runs %q, want %q", tc.gpu, got, tc.want)
		}
	}
}
