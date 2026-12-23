package seed

import (
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/engines"
)

func TestYOLOXSCatalogSpecsUseCallableRoutesAndVerifiedHardware(t *testing.T) {
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, model := range catalog.Models {
		if model.ModelID != "megvii/yolox-s" {
			continue
		}
		found = true
		if !slices.Equal(model.InputModalities, []string{"image"}) {
			t.Fatalf("input_modalities = %v, want [image]", model.InputModalities)
		}
		if model.ReadmeZHCN != "README.zh-CN.md" || model.ReadmeEN != "README.en.md" {
			t.Fatalf("readmes = %q/%q", model.ReadmeZHCN, model.ReadmeEN)
		}
		wantSpecs := map[string]string{
			"fp32-callable-nvidia-ampere": "nvidia",
			"fp32-callable-ppu":           "ppu",
			"fp32-callable-ascend-910b":   "ascend",
		}
		if len(model.Specs) != len(wantSpecs) {
			t.Fatalf("spec count = %d, want %d", len(model.Specs), len(wantSpecs))
		}
		for _, spec := range model.Specs {
			wantVendor, ok := wantSpecs[spec.Name]
			if !ok {
				t.Fatalf("unexpected spec %q", spec.Name)
			}
			if spec.Engine != engines.Callable {
				t.Errorf("%s engine = %q, want callable", spec.Name, spec.Engine)
			}
			if spec.GPUs.Vendor != wantVendor {
				t.Errorf("%s vendor = %q, want %q", spec.Name, spec.GPUs.Vendor, wantVendor)
			}
			if spec.API == nil || len(spec.API.Operations) != 0 || len(spec.API.Routes) != 4 {
				t.Fatalf("%s api = %+v, want 0 operations and 4 routes", spec.Name, spec.API)
			}
			if spec.API.HealthEndpoint != "/health" {
				t.Errorf("%s health_endpoint = %q, want /health", spec.Name, spec.API.HealthEndpoint)
			}
			paths := make([]string, 0, len(spec.API.Routes))
			for _, r := range spec.API.Routes {
				paths = append(paths, r.Path)
			}
			for _, wantPath := range []string{"/detect", "/v1/detect", "/classes", "/v1/classes"} {
				if !slices.Contains(paths, wantPath) {
					t.Errorf("%s missing route path %q in %v", spec.Name, wantPath, paths)
				}
			}
		}
	}
	if !found {
		t.Fatal("megvii/yolox-s not found in embedded catalog")
	}
}
