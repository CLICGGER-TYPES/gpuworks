package app

import (
	"encoding/json"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Deleting an unused private copy of a retired plan succeeds while another
// derivative of the same plan runs, and keeps the release that one runs.
func TestCommunityDeleteUnusedPrivateCopyOfRetiredPlan(t *testing.T) {
	r := newImportRig(t)
	rel := r.install(t, importFixture(t, yamlFixture), "install")
	var copies []dto.CommunityCloneResult
	for _, key := range []string{"used", "unused"} {
		w := r.mutate(rel.CopyID, key, `"1"`, false)
		expectImport(t, w, 201, "")
		var result dto.CommunityCloneResult
		requireImport(t, json.Unmarshal(w.Body.Bytes(), &result))
		copies = append(copies, result)
	}
	expectImport(t, r.mutate(rel.CopyID, "retire", `"1"`, true), 204, "")
	_, err := createDeployment(r.db, &store.Deployment{Name: "running", State: store.DeployActive, TemplateID: uint(copies[0].TemplateID), TemplateSpecSource: "user", TemplateSpecName: copies[0].SpecName})
	requireImport(t, err)
	unused, err := r.db.InferenceModelByID(uint(copies[1].TemplateID))
	requireImport(t, err)
	requireImport(t, r.db.InTenant(1).DeleteUserTemplate(1, unused.ModelID))
	var kept store.CommunityRelease
	requireImport(t, r.db.DB().Take(&kept, rel.ID).Error)
	if _, err := r.files.ReadReceived(rel.ReceivedFileSHA, dto.CommunityMaxArtifactBytes); err != nil {
		t.Fatal("the running derivative lost its original", err)
	}
}
