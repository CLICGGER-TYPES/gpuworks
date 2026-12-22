package deployment

import (
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/deploy"
)

func TestRestoreTemplateSelectionPreservesSnapshotFields(t *testing.T) {
	const templateImage = "vllm/vllm-openai:v0.25.1@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	selection := catalogSelectionFixture()
	selection.Spec.Image = templateImage
	selection.Spec.CatalogChannel = "nightly"
	selection.Spec.CatalogVersion = "2026-12-16.abcdef01"
	selection.Spec.PDMode = "vllm-nixl"
	selection.Spec.ShmBytes = 4 << 30
	selection.Spec.MemlockUnlimited = true
	selection.Spec.StartTimeoutSec = 420
	selection.Spec.CPULimitMillis = 4000
	selection.Spec.MemoryLimitBytes = 64 << 30
	selection.DockerArgs = []string{"--init"}
	selection.Dirs = []deploy.ManagedDir{{Name: "work", MountPath: "/work", LimitBytes: 1 << 30}}
	selection.ImageSources = []string{"swr.example.com/runner:v0.25.1"}
	selection.RankWeights = []deploy.RankWeight{{Rank: 1, Subfolder: "rank1", StoreModelID: 3}}

	// Acquisition belongs to the deployment request. Extra and raw preserve
	// the document on disk and are not part of the restored template layer.
	ignoredFields := map[string]bool{"Acquisition": true, "Extra": true, "raw": true}
	covered := map[string]bool{}
	for _, image := range []string{templateImage, "example.com/custom:v2"} {
		want := snapshotTemplateSelection(selection, image)
		restored := restoreTemplateSelection(want)
		if restored.Spec == nil || restored.Spec.Image != templateImage {
			t.Fatalf("image %q: restored spec = %+v, want validated image %q", image, restored.Spec, templateImage)
		}
		got := snapshotTemplateSelection(restored, image)
		typ, expected, actual := reflect.TypeOf(want), reflect.ValueOf(want), reflect.ValueOf(got)
		for i := range typ.NumField() {
			name := typ.Field(i).Name
			if ignoredFields[name] {
				continue
			}
			covered[name] = covered[name] || !expected.Field(i).IsZero()
			if !reflect.DeepEqual(expected.Field(i).Interface(), actual.Field(i).Interface()) {
				t.Errorf("image %q: %s = %v, want %v", image, name, actual.Field(i).Interface(), expected.Field(i).Interface())
			}
		}
	}
	for name, nonzero := range covered {
		if !nonzero {
			t.Errorf("fixture needs a populated %s or an explicit exclusion", name)
		}
	}
}

func TestRestoreTemplateSelectionDoesNotTrustAnUnknownTemplateImage(t *testing.T) {
	const image = "example.com/custom:v2"
	legacy := deploy.CatalogSelection{TemplateID: 7, Image: image, DeviatedFields: []string{"image"}}
	restored := restoreTemplateSelection(legacy)
	if templateOwnsImage(restored, image) {
		t.Fatal("a legacy deployment's override was treated as the template's validated image")
	}
}
