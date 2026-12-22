package deployment

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestCommunityPlacementFailureKeepsScopedCandidates(t *testing.T) {
	model := flatMatchModel()
	model.ID = 19
	model.Specs = model.Specs[:2]
	model.Specs[1].Source = store.CommunitySpecSource
	s := &Service{target: &store.DeploymentTemplate{Model: model}}
	req := &dto.DeployRequest{TemplateID: model.ID}
	selection, err := s.evaluateTemplateSelection(req, templateHardware{}, true)
	if err != nil || len(selection.CandidateSpecs) != 1 || selection.CandidateSpecs[0].Name != "generic" {
		t.Fatalf("unexpected placement candidates: %+v, %v", selection.CandidateSpecs, err)
	}
	req.TemplateSpecSource = store.CommunitySpecSource
	if _, err := s.evaluateTemplateSelection(req, templateHardware{}, true); err == nil {
		t.Fatal("unnamed placement included an unverified community spec")
	}
	req.TemplateID++
	if _, err := s.evaluateTemplateSelection(req, templateHardware{}, true); err == nil {
		t.Fatal("preview read outside the authorized template")
	}
}

func TestCommunitySpecsDoNotChangeDefaultSelection(t *testing.T) {
	model := flatMatchModel()
	// Start with a unique upstream match. A second equally specific
	// candidate would make the selection ambiguous without the filter.
	model.Specs = model.Specs[:1]
	model.Specs[0].Source = "upstream"
	gpu := chipmatch.GPU{Name: "NVIDIA H20", Vendor: "nvidia", CC: 9}
	choose := func(source, name string) (*store.InferenceSpecRow, error) {
		row, _, err := selectInferenceSpec(model, source, name, gpu, "vllm", "balanced")
		return row, err
	}
	before, err := choose("", "")
	if err != nil {
		t.Fatal(err)
	}
	managed := *before
	managed.Source = store.CommunitySpecSource
	managed.Name = "gwc-local"
	managed.Image = "never-selected"
	model.Specs = append([]store.InferenceSpecRow{managed}, model.Specs...)
	after, err := choose("", "")
	if err != nil || after.Name != before.Name || after.Source != before.Source || after.Image != before.Image {
		t.Fatalf("selection changed: %+v %v", after, err)
	}
	for _, source := range []string{"", store.CommunitySpecSource} {
		if row, err := choose(source, managed.Name); row != nil || err == nil {
			t.Fatal("resolved an unapproved managed spec")
		}
	}
	model.Specs = model.Specs[:1]
	if row, err := choose("", ""); row != nil || err == nil {
		t.Fatal("managed-only model selected")
	}
}

func TestCommunityDeploymentExplicitSelectionNeedsUniqueVerifiedRow(t *testing.T) {
	model := flatMatchModel()
	managed := model.Specs[0]
	managed.ID, managed.Name, managed.Source = 42, "gwc-local", store.CommunitySpecSource
	model.Specs = []store.InferenceSpecRow{managed}
	gpu := chipmatch.GPU{Name: "NVIDIA H20", Vendor: "nvidia", CC: 9}
	choose := func(source, name string, id uint) bool {
		row, _, err := selectAuthorizedSpec(model, source, name, gpu, "", "", id)
		return err == nil && row != nil
	}
	if !choose(managed.Source, managed.Name, 42) || choose(managed.Source, managed.Name, 43) || choose("", managed.Name, 42) || choose(managed.Source, "", 42) {
		t.Fatal("incorrect authorization scope")
	}
	model.Specs = append(model.Specs, managed)
	if choose(managed.Source, managed.Name, 42) {
		t.Fatal("accepted ambiguous rows")
	}
}
