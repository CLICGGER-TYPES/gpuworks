package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// expectNotCloneable checks every read says the deployment cannot be cloned,
// and the clone itself is refused for the same reason.
func (r *importRig) expectNotCloneable(t *testing.T, id uint) {
	t.Helper()
	want := dto.Eligibility{Reason: messages.ErrorDeploymentCloneManaged}
	var draft dto.DeploymentDraft
	r.read(t, fmt.Sprintf("deployments/%d/draft", id), &draft)
	var detail dto.Deployment
	r.read(t, fmt.Sprintf("deployments/%d", id), &detail)
	var page dto.DeploymentPage
	r.read(t, "deployments?page=1&page_size=20", &page)
	if draft.CloneEligible != want || detail.CloneEligible != want || len(page.Items) != 1 || page.Items[0].CloneEligible != want {
		t.Fatalf("clone_eligible: draft %+v, detail %+v, list %+v", draft.CloneEligible, detail.CloneEligible, page.Items)
	}
	expectImport(t, r.call(t, http.MethodPost, fmt.Sprintf("deployments/%d/clone", id), map[string]string{"name": "copy"}), 409, messages.ErrorDeploymentCloneManaged)
	r.launchCounts(t, 1)
}

func TestCommunityDeploymentCannotBeCloned(t *testing.T) {
	r, draft, _ := managedDraft(t, yamlFixture)
	check := r.checkedDraft(t, draft).CommunityCheck
	created := launched(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check)))
	r.expectNotCloneable(t, created.ID)
}

func TestCommunityPrivateDeploymentCannotBeCloned(t *testing.T) {
	r, draft, rel := managedDraft(t, yamlFixture)
	result := r.mutate(rel.CopyID, "clone-private", `"1"`, false)
	expectImport(t, result, 201, "")
	var clone dto.CommunityCloneResult
	requireImport(t, json.Unmarshal(result.Body.Bytes(), &clone))
	draft.TemplateID, draft.TemplateSpecName, draft.TemplateSpecSource = uint(clone.TemplateID), clone.SpecName, "user"
	check := r.checkedDraft(t, draft).CommunityCheck
	created := launched(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check)))
	r.expectNotCloneable(t, created.ID)
}
