package store

import (
	"errors"
	"testing"

	"gorm.io/gorm"
)

// userTemplateWithMarketCopy is a user's template that a market copy of the
// same model shares the row of, with a deployment pinning the copy's release.
func userTemplateWithMarketCopy(t *testing.T) (*Store, string, CommunityRelease) {
	t.Helper()
	s := newTestStore(t)
	t.Cleanup(func() { _ = s.Close() })
	in := communityInput("P1", "R12")
	mine := communityInput("local", "local").Model
	mine.DisplayTitle = "mine"
	if err := s.ImportUserInferenceCatalog([]InferenceModel{mine}, false); err != nil {
		t.Fatal(err)
	}
	rel, _, err := s.StoreCommunitySpec(in)
	if err != nil {
		t.Fatal(err)
	}
	pin := DeploymentOrigin{TenantID: 1, OwnerAccountID: 7, DeploymentID: 9, LocalReleaseID: rel.ID, CopyID: rel.CopyID, EffectiveConfigSHA: "sha", EffectiveParams: []byte("{}"), ArtifactRefs: []byte("[]")}
	if err := s.DB().Create(&pin).Error; err != nil {
		t.Fatal(err)
	}
	return s, "qwen/qwen3-8b", rel
}

func retireForTest(t *testing.T, s *Store, rel CommunityRelease) {
	t.Helper()
	if err := s.DB().Transaction(func(tx *gorm.DB) error { return retireCommunityCopy(tx, rel) }); err != nil {
		t.Fatal(err)
	}
}

// A retired release the catalog no longer shows does not keep its owner from
// deleting the template, and survives it for the deployment that runs it.
func TestRetiredCommunityReleaseDoesNotHoldAUserTemplate(t *testing.T) {
	const spec = "h20-bf16-vllm"
	for name, remove := range map[string]func(*Store, string) error{
		"whole template": func(s *Store, model string) error { return s.DeleteUserInferenceTemplate(model) },
		"last spec": func(s *Store, model string) error {
			if _, err := s.deleteUserSpec(model, spec, CatalogOwner{}, true); !errors.Is(err, ErrStateChanged) {
				return errors.Join(errors.New("a plan-only deletion removed the last visible plan"), err)
			}
			deleted, err := s.DeleteUserInferenceSpec(model, spec)
			if err == nil && !deleted {
				err = errors.New("the last visible plan left an empty template")
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, model, rel := userTemplateWithMarketCopy(t)
			if err := s.DeleteUserInferenceTemplate(model); !errors.Is(err, ErrInferenceTemplateMixedSources) {
				t.Fatalf("a template the current copy shares was deleted whole: %v", err)
			}
			retireForTest(t, s, rel)
			if err := remove(s, model); err != nil {
				t.Fatal(err)
			}
			if shown, err := s.InTenant(1).VisibleInferenceModels(7); err != nil || len(shown) != 0 {
				t.Fatalf("still shown: %+v, %v", shown, err)
			}
			row, err := s.InferenceModelByModelID(model)
			if err != nil || row.ID != rel.TemplateID || len(row.Specs) != 1 || row.Specs[0].Name != rel.LocalSpecName {
				t.Fatalf("the pinned release is gone: %+v, %v", row, err)
			}
			again := communityInput("local", "again").Model
			if err := s.ImportUserInferenceCatalog([]InferenceModel{again}, false); err != nil {
				t.Fatal("the model cannot be imported again", err)
			}
			if got, err := s.InTenant(1).VisibleInferenceModel(7, model); err != nil || len(got.Specs) != 1 || got.Specs[0].Source != "user" {
				t.Fatalf("imported again: %+v, %v", got, err)
			}
		})
	}
}

// While the copy is current, deleting the user's own spec keeps the row.
func TestDeletingTheUserSpecKeepsACurrentCommunityCopy(t *testing.T) {
	s, model, rel := userTemplateWithMarketCopy(t)
	if deleted, err := s.DeleteUserInferenceSpec(model, "h20-bf16-vllm"); err != nil || deleted {
		t.Fatalf("deleted %v, %v", deleted, err)
	}
	got, err := s.InTenant(1).VisibleInferenceModel(7, model)
	if err != nil || len(got.Specs) != 1 || got.Specs[0].Name != rel.LocalSpecName {
		t.Fatalf("%+v, %v", got, err)
	}
}
