package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func managedDraft(t *testing.T, fixture string) (*importRig, dto.DeployRequest, *store.CommunityRelease) {
	t.Helper()
	return prepareManagedDraft(t, newImportRig(t), fixture)
}

func prepareManagedDraft(t *testing.T, r *importRig, fixture string) (*importRig, dto.DeployRequest, *store.CommunityRelease) {
	t.Helper()
	release := r.install(t, importFixture(t, fixture), "install")
	model, err := r.db.InferenceModelByID(release.TemplateID)
	requireImport(t, err)
	spec := model.Specs[0]
	node, err := r.db.RegisterNode("h20", "local-token", "node")
	requireImport(t, err)
	ok := true
	requireImport(t, r.db.UpdateNodeStatus(node.UUID, proto.NodeStatus{
		Sys:        proto.SysInfo{Hostname: "h20", Arch: "amd64", GPUVendor: "nvidia", Framework: "cuda", FrameworkVersion: "12.4"},
		GPUProbeOK: &ok, GPUs: []proto.GPUInfo{{UUID: "gpu-0", Name: "NVIDIA H20", Vendor: "nvidia", ArchID: "sm_90", ComputeCapability: "9.0", MemoryTotalBytes: 96 << 30, Healthy: true}},
	}))
	requireImport(t, r.db.SetNodeState(node.UUID, store.NodeStateOnline))
	img, err := r.db.UpsertImage(&store.Image{ImageRef: spec.Image, Source: "custom", Framework: "cuda", Arch: "amd64", Engine: "vllm", Enabled: true})
	requireImport(t, err)
	_, err = r.db.UpsertImageNode(&store.ImageNode{NodeID: node.ID, ImageVersionID: img.ID, State: store.ImageStatePresent, ImageDigestID: "runtime-v1"})
	requireImport(t, err)
	// Make the template ID and model ID distinct. A same-sized, different
	// repository is also present on the node.
	repo, revision := "tensor-notes/Qwen3-8B-32k-patch", ""
	if fixture != yamlFixture {
		repo, revision = "Qwen/Qwen3-8B", "b968826d9c46dd6066d109eabc6255188de91218"
	}
	var weights *store.Model
	for _, id := range []string{"other/wrong", repo} {
		weights, err = r.db.UpsertModel(&store.Model{Name: "qwen", Source: "huggingface", SourceID: id, Revision: revision, WeightBytes: spec.WeightBytes})
		requireImport(t, err)
		_, err = r.db.UpsertModelFile(&store.ModelFile{ModelID: weights.ID, NodeID: node.ID, State: proto.MFPresent, Path: "/data/" + id, Revision: revision, SizeBytes: spec.WeightBytes})
		requireImport(t, err)
	}
	if release.TemplateID == weights.ID {
		t.Fatal("fixture IDs must differ")
	}
	return r, dto.DeployRequest{TemplateID: release.TemplateID, TemplateSpecSource: store.CommunitySpecSource, TemplateSpecName: release.LocalSpecName, NodeUUID: node.UUID, Name: "g08", ModelID: weights.ID, QuickParams: map[string]any{"max_model_len": 16384}}, release
}

func (r *importRig) deploymentPost(t *testing.T, path string, draft dto.DeployRequest, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	return r.deploymentWithKey(t, path, draft, "launch-test", headers...)
}

func (r *importRig) deploymentWithKey(t *testing.T, path string, draft dto.DeployRequest, idempotencyKey string, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(draft)
	requireImport(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/"+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+r.token)
	if len(headers) > 0 && idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	for i, value := range headers {
		key := "X-Community-Check"
		if i == 1 {
			key = "X-Accepted-Risks"
		}
		req.Header.Add(key, value)
	}
	return r.send(req)
}

func (r *importRig) checkedDraft(t *testing.T, req dto.DeployRequest) dto.EvaluateResponse {
	t.Helper()
	w := r.deploymentPost(t, "evaluate", req)
	expectImport(t, w, 200, "")
	var out dto.EvaluateResponse
	requireImport(t, json.Unmarshal(w.Body.Bytes(), &out))
	if !out.OK || out.CommunityCheck == nil || out.CommunityCheck.Token == "" {
		t.Fatalf("managed evaluation failed: errors=%+v warnings=%+v plan=%+v", out.Errors, out.Warnings, out.Plan)
	}
	return out
}

func highIDs(check *dto.CommunityCheck) string {
	var ids []string
	for _, risk := range check.Risks {
		if risk.Level == "high" {
			ids = append(ids, risk.ID)
		}
	}
	slices.Sort(ids)
	return strings.Join(ids, ",")
}

func TestCommunityDeploymentEvaluation(t *testing.T) {
	r, draft, rel := managedDraft(t, yamlFixture)
	w := r.catalog("GET", fmt.Sprintf("/weight-models?template_id=%d&spec_source=community&spec_name=%s", rel.TemplateID, rel.LocalSpecName), nil)
	expectImport(t, w, 200, "")
	var choices dto.TemplateWeightModels
	requireImport(t, json.Unmarshal(w.Body.Bytes(), &choices))
	if len(choices.Models) != 1 || choices.Models[0].ID != draft.ModelID {
		t.Fatal("offered wrong weights")
	}
	out := r.checkedDraft(t, draft)
	check := out.CommunityCheck
	args := strings.Join(out.Argv, " ")
	if check.ReleaseID != rel.ReleaseID || check.Source != "community" || !strings.HasPrefix(check.EffectiveConfigSHA, "sha256:") || !strings.Contains(args, "16384") || !strings.Contains(args, "0.9") || strings.Contains(args, "32768") {
		t.Fatalf("incorrect effective launch %s", args)
	}
	ids := highIDs(check)
	t.Logf("G08 sample plan=%s release=%s source=%s template_id=%d model_id=%d effective_config_sha=%s high=%s", check.PlanID, check.ReleaseID, check.Source, draft.TemplateID, draft.ModelID, check.EffectiveConfigSHA, ids)
	if len(strings.Split(ids, ",")) != 3 {
		t.Fatalf("expected three high risks, got %+v", check.Risks)
	}
	again := r.checkedDraft(t, draft).CommunityCheck
	if check.Token == again.Token || check.EffectiveConfigSHA != again.EffectiveConfigSHA {
		t.Fatal("unstable digest or repeated token")
	}
	create := func(req dto.DeployRequest, headers ...string) *httptest.ResponseRecorder {
		return r.deploymentPost(t, "deployments", req, headers...)
	}
	expectImport(t, create(draft), 400, messages.ErrorCommunityPreview)
	expectImport(t, create(draft, check.Token), 400, messages.ErrorCommunityPreview)
	expectImport(t, create(draft, check.Token, ids, check.Token), 400, messages.ErrorCommunityPreview)
	expectImport(t, create(draft, check.Token, ""), 400, messages.ErrorCommunityRisks)
	expectImport(t, create(draft, check.Token, ids+","+ids), 400, messages.ErrorCommunityRisks)
	expectImport(t, r.deploymentWithKey(t, "deployments", draft, "", check.Token, ids), 400, messages.ErrorCommunityKey)
	changed := draft
	changed.QuickParams = map[string]any{"max_model_len": 8192}
	if r.checkedDraft(t, changed).CommunityCheck.EffectiveConfigSHA == check.EffectiveConfigSHA {
		t.Fatal("override missing from digest")
	}
	expectImport(t, create(changed, check.Token, ids), 400, messages.ErrorCommunityPreview)
	r.now = r.now.Add(5 * time.Minute)
	expectImport(t, create(draft, check.Token, ids), 400, messages.ErrorCommunityPreview)
	for _, table := range []string{"deployments", "deployment_origins", "instances"} {
		var count int64
		requireImport(t, r.db.DB().Table(table).Count(&count).Error)
		if count != 0 {
			t.Fatal("unexpected write to " + table)
		}
	}
}

func (r *importRig) noDeploymentCheck(t *testing.T, draft dto.DeployRequest) {
	t.Helper()
	w := r.deploymentPost(t, "evaluate", draft)
	if w.Code != 200 && w.Code != 400 {
		t.Fatalf("unexpected evaluation status %d", w.Code)
	}
	var out dto.EvaluateResponse
	requireImport(t, json.Unmarshal(w.Body.Bytes(), &out))
	if out.OK || out.CommunityCheck != nil {
		t.Fatal("invalid draft authorized")
	}
}

func TestCommunityDeploymentExactSelection(t *testing.T) {
	r, draft, release := managedDraft(t, yamlFixture)
	peer := r.install(t, importFixture(t, packageFixture), "peer")
	if release.TemplateID != peer.TemplateID || peer.OriginalSpecName != release.OriginalSpecName {
		t.Fatal("need same-name siblings")
	}
	check := r.checkedDraft(t, draft).CommunityCheck
	if check.PlanID != "P2" {
		t.Fatal("resolved other publisher")
	}
	for name, modify := range map[string]func(*dto.DeployRequest){
		"missing source":  func(d *dto.DeployRequest) { d.TemplateSpecSource = "" },
		"spoofed source":  func(d *dto.DeployRequest) { d.TemplateSpecSource = "user" },
		"original name":   func(d *dto.DeployRequest) { d.TemplateSpecName = release.OriginalSpecName },
		"other release":   func(d *dto.DeployRequest) { d.TemplateSpecName = peer.LocalSpecName },
		"missing name":    func(d *dto.DeployRequest) { d.TemplateSpecName = "" },
		"implicit":        func(d *dto.DeployRequest) { d.TemplateSpecName = ""; d.TemplateSpecSource = "" },
		"missing parent":  func(d *dto.DeployRequest) { d.TemplateID = 0 },
		"missing weights": func(d *dto.DeployRequest) { d.ModelID = 0 },
		"wrong weights":   func(d *dto.DeployRequest) { d.ModelID = release.TemplateID },
		"wrong parent":    func(d *dto.DeployRequest) { d.TemplateID = d.ModelID },
	} {
		t.Run(name, func(t *testing.T) {
			changed := draft
			modify(&changed)
			r.noDeploymentCheck(t, changed)
			if w := r.deploymentPost(t, "deployments", changed); w.Code != 400 {
				t.Fatalf("unconfirmed create status %d", w.Code)
			}
			w := r.deploymentPost(t, "deployments", changed, check.Token, highIDs(check))
			if w.Code != 400 {
				t.Fatalf("unexpected create status %d", w.Code)
			}
		})
	}
	// A pointer change that keeps the exact same bytes must still invalidate
	// the old ticket. A retired row may not be selected even by its local name.
	requireImport(t, r.db.DB().Model(&store.CommunityCopy{}).Where("copy_id = ?", release.CopyID).Update("revision", 2).Error)
	expectImport(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check)), 400, messages.ErrorCommunityPreview)
	requireImport(t, r.db.DB().Model(&store.CommunityCopy{}).Where("copy_id = ?", release.CopyID).Update("current_local_release_id", nil).Error)
	r.noDeploymentCheck(t, draft)
	w := r.catalog("GET", fmt.Sprintf("/weight-models?template_id=%d&spec_source=community&spec_name=%s", release.TemplateID, release.LocalSpecName), nil)
	if w.Code != 404 {
		t.Fatal("retired weights exposed")
	}
	w = r.catalog("GET", fmt.Sprintf("/weight-source-probe?template_id=%d&spec_source=community&spec_name=%s&provider=huggingface&repo_id=tensor-notes%%2FQwen3-8B-32k-patch", release.TemplateID, release.LocalSpecName), nil)
	if w.Code != 404 {
		t.Fatal("retired provider probed")
	}
}

func TestCommunityDeploymentResources(t *testing.T) {
	r, draft, rel := managedDraft(t, yamlFixture)
	check := r.checkedDraft(t, draft).CommunityCheck
	stale := func() {
		t.Helper()
		expectImport(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check)), 400, messages.ErrorCommunityPreview)
		check = r.checkedDraft(t, draft).CommunityCheck
	}
	requireImport(t, r.db.DB().Model(&store.ImageNode{}).Where("state = ?", store.ImageStatePresent).Update("image_digest_id", "runtime-v2").Error)
	stale()
	requireImport(t, r.db.DB().Model(&store.ModelFile{}).Where("model_id = ?", draft.ModelID).Update("revision", "new-copy").Error)
	stale()
	requireImport(t, r.db.DB().Model(&store.GPU{}).Where("uuid = ?", "gpu-0").Update("memory_total", 100<<30).Error)
	stale()
	requireImport(t, r.db.DB().Model(&store.GPU{}).Where("uuid = ?", "gpu-0").Update("memory_total", 80<<30).Error)
	r.noDeploymentCheck(t, draft)
	requireImport(t, r.db.DB().Model(&store.GPU{}).Where("uuid = ?", "gpu-0").Update("memory_total", 96<<30).Error)
	requireImport(t, r.db.SetNodeState("h20", store.NodeStateOffline))
	r.noDeploymentCheck(t, draft)
	requireImport(t, r.db.SetNodeState("h20", store.NodeStateOnline))
	check = r.checkedDraft(t, draft).CommunityCheck
	requireImport(t, r.db.DB().Model(&store.ImageNode{}).Where("state = ?", store.ImageStatePresent).Update("state", "absent").Error)
	r.noDeploymentCheck(t, draft)
	expectImport(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check)), 400, messages.ErrorCommunityBlocked)
	r.launchCounts(t, 0)
	requireImport(t, r.db.DB().Model(&store.ImageNode{}).Where("state = ?", "absent").Update("state", store.ImageStatePresent).Error)
	check = r.checkedDraft(t, draft).CommunityCheck
	requireImport(t, r.db.DB().Model(&store.ModelFile{}).Where("model_id = ?", draft.ModelID).Update("state", "missing").Error)
	r.noDeploymentCheck(t, draft)
	expectImport(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check)), 400, messages.ErrorCommunityBlocked)
	r.launchCounts(t, 0)
	requireImport(t, r.db.DB().Model(&store.ModelFile{}).Where("model_id = ?", draft.ModelID).Update("state", proto.MFPresent).Error)
	r.checkedDraft(t, draft)
	requireImport(t, r.db.DB().Model(&store.InferenceSpecRow{}).Where("name = ?", rel.LocalSpecName).Update("args", "[]").Error)
	expectImport(t, r.deploymentPost(t, "evaluate", draft), 400, messages.ErrorCommunityInvalid)
}

func TestCommunityDeploymentOfficialAndPackage(t *testing.T) {
	for _, fixture := range []string{packageFixture, "signed/qwen.yaml"} {
		t.Run(fixture, func(t *testing.T) {
			r, draft, rel := managedDraft(t, fixture)
			draft.QuickParams = nil
			out := r.checkedDraft(t, draft)
			check := out.CommunityCheck
			codes := []string{}
			for _, risk := range check.Risks {
				if risk.Level == "high" {
					codes = append(codes, risk.Code)
				}
			}
			want := map[string]string{packageFixture: "bundled_files"}[fixture]
			if check.ReleaseID != rel.ReleaseID || strings.Join(codes, ",") != want {
				t.Fatalf("incorrect source or risks: %s, %v", check.ReleaseID, codes)
			}
			if fixture == packageFixture && !strings.Contains(strings.Join(out.Argv, " "), "8192") {
				t.Fatal("P1 default lost")
			}
			if fixture != packageFixture && check.Source != "official" {
				t.Fatal("official source lost")
			}
			draft.NodeUUID, draft.PlacementMode = "", "auto"
			if auto := r.checkedDraft(t, draft); auto.SelectedNode == nil || auto.SelectedNode.UUID != "h20" {
				t.Fatal("automatic placement did not evaluate actual GPU")
			} else {
				expectImport(t, r.deploymentPost(t, "deployments", draft, auto.CommunityCheck.Token, highIDs(auto.CommunityCheck)), 201, "")
			}
		})
	}
}

func TestCommunityDeploymentPrivateScope(t *testing.T) {
	r, draft, rel := managedDraft(t, yamlFixture)
	result := r.mutate(rel.CopyID, "clone-private", `"1"`, false)
	expectImport(t, result, 201, "")
	var clone dto.CommunityCloneResult
	requireImport(t, json.Unmarshal(result.Body.Bytes(), &clone))
	draft.TemplateID, draft.TemplateSpecName, draft.TemplateSpecSource = uint(clone.TemplateID), clone.SpecName, "user"
	check := r.checkedDraft(t, draft).CommunityCheck
	if check.ReleaseID != rel.ReleaseID {
		t.Fatal("private lineage lost")
	}
	created := launched(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check)))
	origin, err := r.db.InTenant(1).DeploymentOrigin(1, created.ID)
	requireImport(t, err)
	if origin.PrivateID == nil || *origin.PrivateID == 0 || origin.LocalReleaseID != rel.ID {
		t.Fatal("private launch did not pin its original release and editable spec")
	}
	for _, scope := range []struct {
		tenant  store.TenantID
		account uint
	}{{2, 1}, {1, 2}} {
		if _, err := r.db.InTenant(scope.tenant).DeploymentTemplate(t.Context(), scope.account, draft.TemplateID, "user", draft.TemplateSpecName, ""); err != store.ErrNotFound {
			t.Fatalf("private selection disclosed: %v", err)
		}
	}
	draft.TemplateSpecName, draft.TemplateSpecSource = "", ""
	r.noDeploymentCheck(t, draft)
	expectImport(t, r.deploymentPost(t, "deployments", draft), 400, messages.ErrorCommunityNotFound)
}

func TestCommunityDeploymentEffectiveRisksAndWeightChoice(t *testing.T) {
	r, draft, _ := managedDraft(t, yamlFixture)
	original := r.checkedDraft(t, draft).CommunityCheck
	node, err := r.db.NodeWithGPUs("h20")
	requireImport(t, err)
	// The selected release stays identical. A launch-only override changes
	// the risks, while the signed spec and its default image remain intact.
	changed := draft
	changed.Image = "vllm/vllm-openai:v0.11.0"
	image, err := r.db.UpsertImage(&store.Image{ImageRef: changed.Image, Source: "custom", Framework: "cuda", Arch: "amd64", Engine: "vllm", Enabled: true})
	requireImport(t, err)
	_, err = r.db.UpsertImageNode(&store.ImageNode{NodeID: node.ID, ImageVersionID: image.ID, State: store.ImageStatePresent})
	requireImport(t, err)
	reviewed := r.checkedDraft(t, changed).CommunityCheck
	if len(strings.Split(highIDs(reviewed), ",")) != 2 || reviewed.EffectiveConfigSHA == original.EffectiveConfigSHA {
		t.Fatal("image override did not update effective risks and digest")
	}
	expectImport(t, r.deploymentPost(t, "deployments", changed, original.Token, highIDs(reviewed)), 400, messages.ErrorCommunityPreview)
	expectImport(t, r.deploymentPost(t, "deployments", changed, reviewed.Token, highIDs(original)), 400, messages.ErrorCommunityRisks)
	if highIDs(r.checkedDraft(t, draft).CommunityCheck) != highIDs(original) {
		t.Fatal("draft mutated the local copy")
	}

	other, err := r.db.UpsertModel(&store.Model{Source: "huggingface", SourceID: "tensor-notes/Qwen3-8B-32k-patch", Revision: "another", Name: "qwen", WeightBytes: 16397461266})
	requireImport(t, err)
	changed = draft
	changed.ModelID = other.ID
	r.noDeploymentCheck(t, changed)
	_, err = r.db.UpsertModelFile(&store.ModelFile{ModelID: other.ID, NodeID: node.ID, State: proto.MFPresent, Path: "/data/other-revision", Revision: other.Revision, SizeBytes: other.WeightBytes})
	requireImport(t, err)
	if r.checkedDraft(t, changed).CommunityCheck.EffectiveConfigSHA == original.EffectiveConfigSHA {
		t.Fatal("another weight reused effective digest")
	}
	expectImport(t, r.deploymentPost(t, "deployments", changed, original.Token, highIDs(original)), 400, messages.ErrorCommunityPreview)
}

func TestCommunityDeploymentDeniesUnknownAuthority(t *testing.T) {
	r, draft, rel := managedDraft(t, "signed/qwen.yaml")
	review := r.checkedDraft(t, draft).CommunityCheck
	requireImport(t, r.db.DB().Model(&store.CommunityRelease{}).Where("id = ?", rel.ID).Update("official_proof", []byte("unknown")).Error)
	expectImport(t, r.deploymentPost(t, "evaluate", draft), 400, messages.ErrorCommunityInvalid)
	expectImport(t, r.deploymentPost(t, "deployments", draft, review.Token, ""), 400, messages.ErrorCommunityInvalid)
	req := httptest.NewRequest("POST", "/api/v1/evaluate", strings.NewReader("{}"))
	if w := r.send(req); w.Code != 401 {
		t.Fatalf("anonymous evaluation status %d", w.Code)
	}
}
