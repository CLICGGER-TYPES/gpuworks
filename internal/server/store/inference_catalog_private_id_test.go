package store

import (
	"errors"
	"testing"
)

// An online import into the shared library meets a model ID that a private
// copy has: it is refused and leaves the copy as it was.
func TestImportOnlineSpecRefusesPrivateModelID(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	release, _, err := s.StoreCommunitySpec(communityInput("P1", "R12"))
	if err != nil {
		t.Fatal(err)
	}
	private := communityInput("P1", "R12").Model
	private.ModelID = "acme/taken"
	copied, err := s.InTenant(2).CommitCommunityMutation(t.Context(), CopyMutation{Account: 7, CopyID: release.CopyID, Key: "clone", Revision: 1}, &private)
	if err != nil {
		t.Fatal(err)
	}
	online := communityInput("P1", "R12").Model
	online.ModelID, online.Specs[0].Name = "acme/taken", "online"
	for _, overwrite := range []bool{false, true} {
		if err := s.ImportOnlineInferenceSpec([]InferenceModel{online}, overwrite, "nightly", "v1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("overwrite %v: %v", overwrite, err)
		}
	}
	kept, err := s.InferenceModelByID(copied.TemplateID)
	if err != nil || len(kept.Specs) != 1 || kept.Specs[0].Name != copied.SpecName {
		t.Fatalf("the private copy changed: %+v, %v", kept, err)
	}
}
