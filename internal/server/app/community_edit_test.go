package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func (r *importRig) call(t *testing.T, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	requireImport(t, err)
	req := httptest.NewRequest(method, "/api/v1/"+path, strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+r.token)
	return r.send(req)
}

func (r *importRig) read(t *testing.T, path string, out any) {
	t.Helper()
	w := r.call(t, http.MethodGet, path, nil)
	expectImport(t, w, 200, "")
	requireImport(t, json.Unmarshal(w.Body.Bytes(), out))
}

// tryEdit previews and dry-runs one edit of the deployment as the edit page
// does; want is the code both must refuse it with, "" when both accept it.
func (r *importRig) tryEdit(t *testing.T, id uint, want string, change func(*dto.DeployRequest)) (dto.EvaluateResponse, dto.DeploymentEditRequest) {
	t.Helper()
	var draft dto.DeploymentDraft
	r.read(t, fmt.Sprintf("deployments/%d/draft", id), &draft)
	edit := dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision}
	change(&edit.Deployment)
	w := r.call(t, http.MethodPost, "evaluate", dto.EvaluateRequest{DeployRequest: edit.Deployment, DeploymentID: id})
	expectImport(t, w, 200, "")
	var preview dto.EvaluateResponse
	requireImport(t, json.Unmarshal(w.Body.Bytes(), &preview))
	save := r.call(t, http.MethodPut, fmt.Sprintf("deployments/%d?dry_run=1", id), edit)
	if preview.CommunityCheck != nil {
		t.Fatal("an edit was given a ticket to create a deployment")
	}
	if want == "" {
		if !preview.OK {
			t.Fatalf("preview refused: %+v", preview.Errors)
		}
		expectImport(t, save, 200, "")
		return preview, edit
	}
	if preview.OK || len(preview.Errors) != 1 || preview.Errors[0].Code != want {
		t.Fatalf("preview = %v %+v, want %s", preview.OK, preview.Errors, want)
	}
	expectImport(t, save, 400, want)
	return preview, edit
}

// An edit runs the release the deployment was launched on, whatever happened
// to the copy since, and is judged the same by the preview and the save.
func TestCommunityDeploymentEditKeepsPinnedRelease(t *testing.T) {
	r := unstartedImportRig(t)
	next := signedUpgrade(t, r, "P2")
	r.start(t)
	_, draft, rel := prepareManagedDraft(t, r, yamlFixture)
	check := r.checkedDraft(t, draft).CommunityCheck
	created := launched(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check)))
	edits := func(t *testing.T, length int) {
		t.Helper()
		preview, edit := r.tryEdit(t, created.ID, "", func(req *dto.DeployRequest) { req.QuickParams["max_model_len"] = length })
		if !strings.Contains(strings.Join(preview.Argv, " "), fmt.Sprint(length)) {
			t.Fatalf("the preview ignored the edit: %v", preview.Argv)
		}
		edit.Apply = "none"
		expectImport(t, r.call(t, http.MethodPut, fmt.Sprintf("deployments/%d", created.ID), edit), 200, "")
		saved, err := r.db.InTenant(1).Deployment(created.ID)
		requireImport(t, err)
		if saved.TemplateID != rel.TemplateID || saved.TemplateSpecName != rel.LocalSpecName || !strings.Contains(saved.QuickParams, fmt.Sprint(length)) {
			t.Fatalf("the edit moved the release or was not saved: %+v", saved)
		}
		r.tryEdit(t, created.ID, messages.ErrorDeploymentEditRisk, func(req *dto.DeployRequest) { req.Image = "unreviewed.example/engine:1" })
		r.tryEdit(t, created.ID, messages.ErrorDeploymentEditRisk, func(req *dto.DeployRequest) {
			// A replaced entrypoint takes no engine-side priority queue.
			off := false
			req.PriorityScheduling = &off
			req.ContainerOverrides = map[string]any{"entrypoint_display": `["/opt/unreviewed/start"]`}
		})
	}
	edits(t, 8192)
	upgraded := r.install(t, next, "upgrade")
	if upgraded.CopyID != rel.CopyID || upgraded.ID == rel.ID {
		t.Fatal("the copy was not upgraded")
	}
	edits(t, 4096)
	requireImport(t, r.db.SetDeploymentState(created.ID, store.DeployStopped))
	expectImport(t, r.mutate(rel.CopyID, "retire", `"2"`, true), 204, "")
	edits(t, 2048)

	// Without trustworthy verification data only an edit that leaves the
	// launch as it is goes through.
	r.now = r.now.Add(20 * 365 * 24 * time.Hour)
	r.tryEdit(t, created.ID, "", func(req *dto.DeployRequest) { req.Name = "renamed" })
	r.tryEdit(t, created.ID, messages.ErrorCommunityExpired, func(req *dto.DeployRequest) { req.QuickParams["max_model_len"] = 1024 })
}

// The deployment does not lend its pinned release to a request for another
// template, nor to another tenant.
func TestCommunityDeploymentEditOpensNoOtherRelease(t *testing.T) {
	r, draft, rel := managedDraft(t, yamlFixture)
	other := r.install(t, importFixture(t, packageFixture), "second-publisher")
	check := r.checkedDraft(t, draft).CommunityCheck
	created := launched(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check)))
	requireImport(t, r.db.SetDeploymentState(created.ID, store.DeployStopped))
	expectImport(t, r.mutate(other.CopyID, "retire", `"1"`, true), 204, "")
	expectImport(t, r.mutate(rel.CopyID, "retire", `"1"`, true), 204, "")
	named := draft
	named.TemplateSpecName = other.LocalSpecName
	expectImport(t, r.call(t, http.MethodPost, "evaluate", dto.EvaluateRequest{DeployRequest: named, DeploymentID: created.ID}), 400, messages.ErrorCommunityNotFound)
	expectImport(t, r.call(t, http.MethodPost, "evaluate", dto.EvaluateRequest{DeployRequest: draft}), 400, messages.ErrorCommunityNotFound)
	requireImport(t, r.db.DB().Table("deployments").Where("id = ?", created.ID).Update("tenant_id", 2).Error)
	expectImport(t, r.call(t, http.MethodPost, "evaluate", dto.EvaluateRequest{DeployRequest: draft, DeploymentID: created.ID}), 400, messages.ErrorCommunityNotFound)
}

func TestCommunityPrivateDeploymentEdit(t *testing.T) {
	r, draft, rel := managedDraft(t, yamlFixture)
	result := r.mutate(rel.CopyID, "clone-private", `"1"`, false)
	expectImport(t, result, 201, "")
	var clone dto.CommunityCloneResult
	requireImport(t, json.Unmarshal(result.Body.Bytes(), &clone))
	draft.TemplateID, draft.TemplateSpecName, draft.TemplateSpecSource = uint(clone.TemplateID), clone.SpecName, "user"
	check := r.checkedDraft(t, draft).CommunityCheck
	created := launched(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check)))
	r.tryEdit(t, created.ID, "", func(req *dto.DeployRequest) { req.QuickParams["max_model_len"] = 8192 })
	r.tryEdit(t, created.ID, messages.ErrorDeploymentEditRisk, func(req *dto.DeployRequest) { req.Image = "unreviewed.example/engine:1" })

	// The owner's own later edits of the copy are not what the deployment
	// runs, so neither the preview nor the save of an edit sees them.
	rewrite := func(change func(*store.InferenceSpecRow, []string) []string) {
		t.Helper()
		model, err := r.db.InferenceModelByID(uint(clone.TemplateID))
		requireImport(t, err)
		var args []string
		requireImport(t, json.Unmarshal([]byte(model.Specs[0].Args), &args))
		raw, err := json.Marshal(change(&model.Specs[0], args))
		requireImport(t, err)
		model.Specs[0].Args = string(raw)
		requireImport(t, r.db.InTenant(1).ImportUserCatalog(1, []store.InferenceModel{*model}, true))
	}
	rename := func(req *dto.DeployRequest) { req.Name = "renamed" }
	rewrite(func(_ *store.InferenceSpecRow, args []string) []string { return append(args, "--max-num-seqs", "93") })
	preview, _ := r.tryEdit(t, created.ID, "", rename)
	if len(preview.Argv) == 0 || strings.Contains(strings.Join(preview.Argv, " "), "93") {
		t.Fatalf("the preview runs the edited copy: %v", preview.Argv)
	}

	// A refresh takes the copy's current image sources only when they bring no
	// high risk that was not confirmed.
	refresh := func(source string, status int, code string) {
		t.Helper()
		rewrite(func(spec *store.InferenceSpecRow, args []string) []string {
			spec.ImageSources = `["` + source + `"]`
			return args
		})
		before, err := r.db.InTenant(1).Deployment(created.ID)
		requireImport(t, err)
		expectImport(t, r.call(t, http.MethodPost, fmt.Sprintf("deployments/%d/image-sources/refresh", created.ID), nil), status, code)
		after, err := r.db.InTenant(1).Deployment(created.ID)
		requireImport(t, err)
		if status == 200 && !strings.Contains(after.CatalogSelectionSnapshot, source) || status != 200 && after.CatalogSelectionSnapshot != before.CatalogSelectionSnapshot {
			t.Fatalf("refresh to %s: %s", source, after.CatalogSelectionSnapshot)
		}
	}
	refresh("docker.io/someone/engine:v1", 400, messages.ErrorDeploymentEditRisk)
	refresh("quay.io/gpuworks/engine:v1", 200, "")
	rewrite(func(spec *store.InferenceSpecRow, _ []string) []string {
		spec.Engine = "sglang"
		return []string{}
	})
	r.tryEdit(t, created.ID, "", rename)
	r.tryEdit(t, created.ID, "", func(req *dto.DeployRequest) { req.QuickParams["max_model_len"] = 4096 })
	r.now = r.now.Add(20 * 365 * 24 * time.Hour)
	r.tryEdit(t, created.ID, "", rename)
	refresh("quay.io/gpuworks/engine:v2", 400, messages.ErrorCommunityExpired)
}

// A row stored with a docker arg that a write now refuses can be corrected.
func TestCommunityDeploymentEditCorrectsStoredDockerArgs(t *testing.T) {
	r, draft, _ := managedDraft(t, yamlFixture)
	check := r.checkedDraft(t, draft).CommunityCheck
	created := launched(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check)))
	requireImport(t, r.db.DB().Table("deployments").Where("id = ?", created.ID).
		Update("container_overrides", `{"docker_args":["--init --network=host"]}`).Error)
	r.tryEdit(t, created.ID, "", func(req *dto.DeployRequest) {
		req.ContainerOverrides = map[string]any{"docker_args": []any{"--init"}}
	})
}

// An edit fills in the variables of the template's placement resolver, whether
// or not the deployment has a placement: taking back a harmless override is an
// ordinary edit, and an argument is judged by the repository it names. A value
// that comes from the cards is not known.
func TestCommunityDeploymentEditResolvesTheTemplatesVariables(t *testing.T) {
	undo := func(req *dto.DeployRequest) { req.ContainerOverrides = nil }
	remote := func(req *dto.DeployRequest) { req.QuickParams["trust_remote_code"] = true }
	for name, tc := range map[string]struct {
		count, undo string
	}{"known values": {"4", ""}, "a value of the cards": {"gpu.names[0]", messages.ErrorDeploymentEditRisk}} {
		t.Run(name, func(t *testing.T) {
			r, draft := draftWithResolver(t, `def resolve(gpu):
    return accept(gpu_memory_mib_per_device=1024, variables={"COUNT": `+tc.count+`, "TOK": "someone/tok"})
`)
			draft.NodeUUID, draft.PlacementMode = "", "auto"
			check := r.checkedDraft(t, draft).CommunityCheck
			id := launched(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check))).ID
			r.tryEdit(t, id, tc.undo, undo)
			r.tryEdit(t, id, messages.ErrorDeploymentEditRisk, remote)
		})
	}
}

// The next replica, or an instance placed again, runs on cards nobody has seen
// a launch for. A create shows what the template starts on them, and an edit
// made on one card is judged by the others.
func TestCommunityDeploymentIsJudgedForEveryPlacement(t *testing.T) {
	resolver := func(count, repository string) string {
		return `def resolve(gpu):
    count, repository = 4, "qwen/tok"
    if gpu.min_memory_gib < 40:
        count, repository = ` + count + `, "` + repository + `"
    return accept(gpu_memory_mib_per_device=1024, variables={"COUNT": count, "TOK": repository})
`
	}
	t.Run("create", func(t *testing.T) {
		r, draft := draftWithResolver(t, resolver(`"http://elsewhere.example"`, "qwen/tok"))
		draft.ContainerOverrides = nil
		check := r.checkedDraft(t, draft).CommunityCheck
		shown := slices.ContainsFunc(check.Risks, func(risk dto.CommunityRisk) bool {
			return risk.Level == "high" && risk.Value == "OMP_NUM_THREADS=http://elsewhere.example"
		})
		if !shown {
			t.Fatalf("the launch on smaller cards is not shown: %+v", check.Risks)
		}
	})
	t.Run("edit", func(t *testing.T) {
		r, draft := draftWithResolver(t, resolver("4", "someone/tok"))
		check := r.checkedDraft(t, draft).CommunityCheck
		id := launched(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check))).ID
		r.tryEdit(t, id, messages.ErrorDeploymentEditRisk, func(req *dto.DeployRequest) { req.QuickParams["trust_remote_code"] = true })
	})
}

// draftWithResolver is a deployment of a private clone whose argument and
// variable come from its placement resolver, with the variable overridden.
func draftWithResolver(t *testing.T, resolver string) (*importRig, dto.DeployRequest) {
	t.Helper()
	r, draft, rel := managedDraft(t, yamlFixture)
	result := r.mutate(rel.CopyID, "clone-private", `"1"`, false)
	expectImport(t, result, 201, "")
	var clone dto.CommunityCloneResult
	requireImport(t, json.Unmarshal(result.Body.Bytes(), &clone))
	model, err := r.db.InferenceModelByID(uint(clone.TemplateID))
	requireImport(t, err)
	spec := &model.Specs[0]
	contract, err := json.Marshal(placement.Contract{Language: "starlark", Resolver: resolver})
	requireImport(t, err)
	spec.Placement = string(contract)
	spec.Args, spec.Env = `["--tokenizer","${TOK}"]`, `{"OMP_NUM_THREADS":"${COUNT}"}`
	requireImport(t, r.db.InTenant(1).ImportUserCatalog(1, []store.InferenceModel{*model}, true))
	draft.TemplateID, draft.TemplateSpecName, draft.TemplateSpecSource = uint(clone.TemplateID), clone.SpecName, "user"
	draft.ContainerOverrides = map[string]any{"env": map[string]any{"OMP_NUM_THREADS": "2"}}
	return r, draft
}
