package app

import (
	"errors"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestCommunityDeployOnly(t *testing.T) {
	for _, kind := range []string{"cancel", "expire", "launch"} {
		t.Run(kind, func(t *testing.T) {
			r, draft, rel := managedDraft(t, packageFixture)
			expectImport(t, r.mutate(rel.CopyID, "retire", "\"1\"", true), 204, "")
			raw := importFixture(t, packageFixture)
			p, tag := r.preview(t, raw)
			if p.YAML == "" || !p.CanDeploy {
				t.Fatalf("missing YAML or blockers %v", p.Blockers)
			}
			data := confirmData(t, p, "deploy_only")
			res := importResponse(t, r.send(r.request(t, raw, data, "stage", tag)))
			if res.Next != "deploy_only" || res.StageID == "" || res.LocalSpecName == "" || res.TemplateID == 0 || res.Reused {
				t.Fatal("invalid stage")
			}
			if replay := importResponse(t, r.send(r.request(t, raw, data, "stage", tag))); replay != res {
				t.Fatal("retry changed lease")
			}
			draft.TemplateID, draft.TemplateSpecName = res.TemplateID, res.LocalSpecName
			draft.StageID = res.StageID
			assertHidden := func() {
				rows, err := r.db.CommunityCopies(t.Context())
				requireImport(t, err)
				if len(rows) != 0 {
					t.Fatal("published a deployment snapshot")
				}
				if _, err := r.db.InTenant(1).DeploymentTemplate(t.Context(), 99, res.TemplateID, "community", res.LocalSpecName, res.StageID); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("cross-owner %v", err)
				}
				if _, err := r.db.InTenant(99).DeploymentTemplate(t.Context(), 1, res.TemplateID, "community", res.LocalSpecName, res.StageID); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("cross-tenant %v", err)
				}
				items, err := r.db.InTenant(1).VisibleInferenceModels(1)
				requireImport(t, err)
				if len(items) != 0 {
					t.Fatal("snapshot appeared in catalog")
				}
			}
			assertHidden()
			if _, err := r.db.InTenant(1).VisibleWeightSources(t.Context(), 1, res.TemplateID, "community", res.LocalSpecName); err != nil {
				t.Fatalf("cannot select weights for an active stage: %v", err)
			}
			check := r.checkedDraft(t, draft).CommunityCheck
			switch kind {
			case "launch":
				// Drop the lease after the initial checks, inside the creating
				// transaction. No deployment or receipt may survive that race.
				db, err := r.db.DB().DB()
				requireImport(t, err)
				_, err = db.Exec(`CREATE TRIGGER cancel_at_launch AFTER INSERT ON deployments BEGIN
					DELETE FROM community_operations WHERE operation='stage_deployment'; END`)
				requireImport(t, err)
				expectImport(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check)), 409, messages.ErrorCommunityChanged)
				r.launchCounts(t, 0)
				_, err = db.Exec("DROP TRIGGER cancel_at_launch")
				requireImport(t, err)
				launched(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check)))
				r.launchCounts(t, 1)
				r.start(t)
				r.files.PruneUnreferenced(t.Context(), r.db, slog.Default())
			case "expire":
				requireImport(t, r.db.DB().Table("community_operations").Where("operation = ?", "stage_deployment").Update("expires_at", time.Now().UTC().Add(-time.Hour)).Error)
				requireImport(t, r.db.PruneCommunityStages(t.Context()))
			case "cancel":
				req := httptest.NewRequest("DELETE", "/api/v1/community/stages/"+res.StageID, nil)
				req.Header.Set("Authorization", "Bearer "+r.token)
				expectImport(t, r.send(req), 204, "")
			}
			assertHidden()
			if kind != "launch" {
				expectImport(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check)), 400, messages.ErrorCommunityNotFound)
				r.launchCounts(t, 0)
			}
			if _, err := r.db.InTenant(1).DeploymentTemplate(t.Context(), 1, res.TemplateID, "community", res.LocalSpecName, res.StageID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("stale lease: %v", err)
			}
			saved, err := r.db.CommunityArtifact(t.Context(), p.Hub, p.PlanID, p.ReleaseID)
			requireImport(t, err)
			if kind == "launch" {
				if saved == nil || saved.PackageDigest == "" {
					t.Fatal("lost frozen package")
				}
				_, err := r.files.LoadContext(t.Context(), saved.PackageDigest)
				requireImport(t, err)
			} else if saved != nil {
				t.Fatal("unreferenced stage survived cleanup")
			}
		})
	}
}

func TestCommunityOverlappingStages(t *testing.T) {
	for _, cancelFirst := range []bool{false, true} {
		name := "cancel-newer"
		if cancelFirst {
			name = "cancel-older"
		}
		t.Run(name, func(t *testing.T) {
			r, draft, rel := managedDraft(t, packageFixture)
			expectImport(t, r.mutate(rel.CopyID, "retire", "\"1\"", true), 204, "")
			raw := importFixture(t, packageFixture)
			prepare := func(key string) dto.DeployRequest {
				p, tag := r.preview(t, raw)
				res := importResponse(t, r.send(r.request(t, raw, confirmData(t, p, "deploy_only"), key, tag)))
				body := draft
				body.TemplateID, body.TemplateSpecName, body.StageID = res.TemplateID, res.LocalSpecName, res.StageID
				return body
			}
			keep, cancel := prepare("first"), prepare("second")
			if keep.StageID == "" || cancel.StageID == "" || keep.StageID == cancel.StageID ||
				keep.TemplateID != cancel.TemplateID || keep.TemplateSpecName != cancel.TemplateSpecName {
				t.Fatal("need independent leases on one release")
			}
			if cancelFirst {
				keep, cancel = cancel, keep
			}
			for _, id := range []string{"", "wrong"} {
				_, err := r.db.InTenant(1).DeploymentTemplate(t.Context(), 1, keep.TemplateID, "community", keep.TemplateSpecName, id)
				if !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("unexpected stage resolution: %v", err)
				}
			}
			a := r.checkedDraft(t, keep).CommunityCheck
			b := r.checkedDraft(t, cancel).CommunityCheck
			expectImport(t, r.deploymentWithKey(t, "deployments", keep, "swapped", b.Token, highIDs(b)), 400, messages.ErrorCommunityPreview)
			req := httptest.NewRequest("DELETE", "/api/v1/community/stages/"+cancel.StageID, nil)
			req.Header.Set("Authorization", "Bearer "+r.token)
			expectImport(t, r.send(req), 204, "")
			expectImport(t, r.deploymentWithKey(t, "deployments", cancel, "cancelled", b.Token, highIDs(b)), 400, messages.ErrorCommunityNotFound)
			r.launchCounts(t, 0)
			launch := func() uint {
				return launched(t, r.deploymentPost(t, "deployments", keep, a.Token, highIDs(a))).ID
			}
			firstID := launch()
			if retryID := launch(); retryID != firstID {
				t.Fatalf("lost-response retry returned deployment %d, want %d", retryID, firstID)
			}
			r.launchCounts(t, 1)
			expectImport(t, r.deploymentPost(t, "deployments", cancel, a.Token, highIDs(a)), 409, messages.ErrorCommunityIdempotency)
		})
	}
}
