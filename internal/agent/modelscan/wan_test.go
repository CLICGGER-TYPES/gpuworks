package modelscan

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/pkg/model/modelmetadata"
)

const wanExpertConfig = `{"_class_name":"WanModel","model_type":"t2v"}`

func nativeWanFixture(t *testing.T) (string, string) {
	t.Helper()
	storage := t.TempDir()
	root := filepath.Join(storage, "renamed")
	for file, body := range map[string]string{
		"README.md":                       "---\npipeline_tag: text-to-video\nlibrary_name: wan2.2\n---\n",
		"configuration.json":              `{"framework":"Pytorch","task":"image-to-video"}`,
		"models_t5_umt5-xxl-enc-bf16.pth": "encoder",
		"Wan2.1_VAE.pth":                  "vae",
		"google/umt5-xxl/spiece.model":    "tokenizer",
	} {
		write(t, p(root, file), body)
	}
	for _, name := range []string{"high_noise_model", "low_noise_model"} {
		dir := filepath.Join(root, name)
		write(t, p(dir, "config.json"), wanExpertConfig)
		write(t, p(dir, "diffusion_pytorch_model.safetensors.index.json"), `{"weight_map":{"block.weight":"part.safetensors"}}`)
		write(t, p(dir, "part.safetensors"), "weight")
	}
	return storage, root
}

func TestNativeWanLocalRegistration(t *testing.T) {
	storage, root := nativeWanFixture(t)
	for _, scope := range []string{"", storage} {
		inspection, err := InspectDir(t.Context(), scope, root)
		if err != nil || !inspection.Complete() || !slices.Equal(inspection.Report.Tasks, []string{"text-to-video"}) || len(inspection.Findings) != 0 {
			t.Fatalf("root (scope %q): %+v, %v", scope, inspection, err)
		}
		for _, name := range []string{"high_noise_model", "low_noise_model"} {
			expert, err := InspectDir(t.Context(), scope, filepath.Join(root, name))
			if err != nil || expert.Complete() || !expert.Report.Component || len(expert.Report.Entries) != 0 {
				t.Errorf("expert %s (scope %q): %+v, %v", name, scope, expert, err)
			}
		}
	}
	result, err := Scan(t.Context(), storage, Options{MaxDepth: 8})
	candidate, found := byRel(result)["renamed"]
	if err != nil || !found || len(result.Candidates) != 1 || candidate.Incomplete {
		t.Fatalf("scan: %+v, %v", result, err)
	}
}

func TestNativeWanIncomplete(t *testing.T) {
	for _, missing := range []string{"low_noise_model", "high_noise_model/part.safetensors", "Wan2.1_VAE.pth", "models_t5_umt5-xxl-enc-bf16.pth", "google/umt5-xxl/spiece.model"} {
		t.Run(missing, func(t *testing.T) {
			_, root := nativeWanFixture(t)
			if err := os.RemoveAll(p(root, missing)); err != nil {
				t.Fatal(err)
			}
			report, err := ParseMetadata(t.Context(), root)
			if err != nil || len(report.Entries) != 1 || !report.Entries[0].Incomplete || !slices.ContainsFunc(report.Entries[0].Missing, func(name string) bool { return name == missing || strings.HasPrefix(name, missing+" or ") }) {
				t.Fatalf("missing %s: %+v, %v", missing, report, err)
			}
			if missing == "high_noise_model/part.safetensors" && !slices.ContainsFunc(report.Findings(), func(f modelmetadata.Finding) bool {
				return f.Check == modelmetadata.CheckDeclaredFileMissing && f.Path == missing
			}) {
				t.Fatalf("missing indexed shard was not identified: %+v", report.Findings())
			}
		})
	}
}

func TestWanExpertNamesAloneDoNotChangeCheckpointOwnership(t *testing.T) {
	scope := t.TempDir()
	for _, name := range []string{"high_noise_model", "low_noise_model"} {
		hfModel(t, scope, name)
		report, err := ParseMetadata(t.Context(), p(scope, name))
		if err != nil || !report.Recognized() || report.Component {
			t.Fatalf("%s: %+v, %v", name, report, err)
		}
	}
	report, err := ParseMetadata(t.Context(), scope)
	if err != nil || len(report.Entries) != 0 {
		t.Fatalf("unrelated parent: %+v, %v", report, err)
	}
}

func TestNativeWanMixedExperts(t *testing.T) {
	_, root := nativeWanFixture(t)
	write(t, p(root, "low_noise_model/config.json"), `{"_class_name":"WanModel","model_type":"i2v"}`)
	report, err := ParseMetadata(t.Context(), root)
	if err != nil || report.Recognized() || !slices.ContainsFunc(report.Issues, func(i modelmetadata.Issue) bool {
		return i.Path == "low_noise_model/config.json" && i.Code == "invalid_metadata"
	}) {
		t.Fatalf("mixed expert types: %+v, %v", report, err)
	}
}
