package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/templateexport"
)

const (
	packageFixture = "signed/P1-R12.gpuworks-catalog.tar.gz"
	yamlFixture    = "signed/P2-R20.yaml"
	catalogRoute   = "/api/v1/inference-templates"
)

func (r *importRig) catalog(method, path string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, catalogRoute+path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("Content-Type", "application/json")
	return r.send(req)
}

func (r *importRig) mutate(copy, key, revision string, remove bool) *httptest.ResponseRecorder {
	method, path := "POST", "/api/v1/community/copies/"+copy
	if remove {
		method = "DELETE"
	} else {
		path += "/clone"
	}
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("Idempotency-Key", key)
	req.Header.Set("If-Match", revision)
	return r.send(req)
}

func (r *importRig) install(t *testing.T, raw []byte, key string) *store.CommunityRelease {
	t.Helper()
	p, tag := r.preview(t, raw)
	result := importResponse(t, r.send(r.request(t, raw, confirmData(t, p, "import_only"), key, tag)))
	rel, err := r.db.CommunityArtifact(t.Context(), p.Hub, p.PlanID, result.ReleaseID)
	requireImport(t, err)
	if rel == nil {
		t.Fatal("no release after import")
	}
	return rel
}

func TestCommunityGenericImportAndExport(t *testing.T) {
	r := newImportRig(t)
	signed := importFixture(t, yamlFixture)
	_, plain, _ := bytes.Cut(signed, []byte("\n"))
	for _, endpoint := range []string{"/official", "/import", "/evaluate", "/import?overwrite=true", "/evaluate?overwrite=true"} {
		for _, fixture := range []string{yamlFixture, packageFixture} {
			expectImport(t, r.catalog("POST", endpoint, importFixture(t, fixture)), 409, messages.ErrorCommunityReview)
		}
		for _, bad := range [][]byte{importFixture(t, "signed/P1-tampered.gpuworks-catalog.tar.gz"), bytes.Replace(signed, []byte("32768"), []byte("16384"), 1), append([]byte("  # flitai-release-v99: broken\n"), plain...)} {
			if w := r.catalog("POST", endpoint, bad); w.Code != 422 {
				t.Fatalf("downgrade %s: %d %s", endpoint, w.Code, w.Body)
			}
		}
	}
	r.counts(t, 0, 0, 0)
	expectImport(t, r.catalog("POST", "/import", plain), 200, "")
	const query = "?model_id=qwen%2Fqwen3-8b"
	for _, fixture := range []string{packageFixture, yamlFixture} {
		raw := importFixture(t, fixture)
		rel := r.install(t, raw, fixture)
		target := query + "&spec_source=community&spec_name=" + url.QueryEscape(rel.LocalSpecName)
		w := r.catalog("GET", "/export"+target, nil)
		if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), raw) || !strings.Contains(w.Header().Get("Content-Disposition"), rel.OriginalSpecName) {
			t.Fatalf("signed export changed: %d, %d bytes, %s", w.Code, w.Body.Len(), w.Header())
		}
		if rel.PackageDigest != "" {
			expectImport(t, r.catalog("GET", "/export/"+rel.PackageDigest, nil), 409, messages.ErrorCommunityManaged)
		}
		expectImport(t, r.catalog("GET", "/export"+query, nil), 409, messages.ErrorCommunityManaged)
		expectImport(t, r.catalog("GET", "/yaml"+query, nil), 409, messages.ErrorCommunityManaged)
		expectImport(t, r.catalog("DELETE", "/spec"+query+"&spec="+rel.LocalSpecName, nil), 409, messages.ErrorCommunityManaged)
		expectImport(t, r.catalog("POST", "/clone", []byte(`{"source_model_id":"qwen/qwen3-8b"}`)), 409, messages.ErrorCommunityManaged)
		forged := bytes.Replace(plain, []byte("h20-bf16-vllm"), []byte(rel.LocalSpecName), 1)
		expectImport(t, r.catalog("POST", "/import?overwrite=true", forged), 409, messages.ErrorCommunityManaged)
	}
	w := r.catalog("GET", "/yaml"+query+"&spec_source=user", nil)
	if w.Code != 200 || bytes.Contains(w.Body.Bytes(), []byte("gwc-")) {
		t.Fatalf("private export: %d", w.Code)
	}
}

func TestCommunityCloneUsesSelectedRelease(t *testing.T) {
	r := newImportRig(t)
	p1 := r.install(t, importFixture(t, packageFixture), "first")
	p2 := r.install(t, importFixture(t, yamlFixture), "second")
	if p1.TemplateID != p2.TemplateID {
		t.Fatal("expected shared model")
	}
	result := r.mutate(p2.CopyID, "clone-32k", `"1"`, false)
	expectImport(t, result, 201, "")
	var copy dto.CommunityCloneResult
	requireImport(t, json.Unmarshal(result.Body.Bytes(), &copy))
	m, err := r.db.InferenceModelByID(uint(copy.TemplateID))
	requireImport(t, err)
	if m.ContextLength != 32768 || m.PackageDigest != "" || m.Specs[0].PackageDigest != "" {
		t.Fatalf("clone picked the other publisher's 8K or assets: %d", m.ContextLength)
	}
	_, body, _ := bytes.Cut(importFixture(t, yamlFixture), []byte("\n"))
	private := bytes.Replace(body, []byte("qwen/qwen3-8b"), []byte("user/other"), 1)
	bad := bytes.Replace(body, []byte(p2.OriginalSpecName), []byte(p2.LocalSpecName), 1)
	_, suffix, _ := bytes.Cut(bad, []byte("models:\n"))
	payload := append(append(private, '\n'), suffix...)
	expectImport(t, r.catalog("POST", "/import?overwrite=true", payload), 409, messages.ErrorCommunityManaged)
	if _, err = r.db.InferenceModelByModelID("user/other"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("partially applied conflicting batch", err)
	}
	expectImport(t, r.mutate(p1.CopyID, "remove-8k", `"1"`, true), 204, "")
	if _, err := r.files.ReadReceived(p1.ReceivedFileSHA, dto.CommunityMaxArtifactBytes); err == nil {
		t.Fatal("unused original retained")
	}
	if _, err := r.files.ReadAsset(p1.PackageDigest, "qwen/qwen3-8b", "assets/sampling.json"); err == nil {
		t.Fatal("unused assets retained")
	}
	if _, err := r.files.ReadReceived(p2.ReceivedFileSHA, dto.CommunityMaxArtifactBytes); err != nil {
		t.Fatal("other publisher's original removed", err)
	}
}

func TestCommunityCloneEditAndRetire(t *testing.T) {
	r := newImportRig(t)
	ctx := t.Context()
	raw := importFixture(t, packageFixture)
	rel := r.install(t, raw, "accept")
	for _, tag := range []string{"", "1", `W/"1"`, `"01"`, `"2"`} {
		expectImport(t, r.mutate(rel.CopyID, "clone", tag, false), 412, messages.ErrorCommunityRevision)
	}
	clone := r.mutate(rel.CopyID, "clone", `"1"`, false)
	expectImport(t, clone, 201, "")
	again := r.mutate(rel.CopyID, "clone", `"1"`, false)
	if again.Code != 201 || again.Body.String() != clone.Body.String() {
		t.Fatal("clone retry made another copy")
	}
	expectImport(t, r.mutate(rel.CopyID, "clone", `"2"`, false), 409, messages.ErrorCommunityIdempotency)
	var result dto.CommunityCloneResult
	requireImport(t, json.Unmarshal(clone.Body.Bytes(), &result))
	m, err := r.db.InferenceModelByID(uint(result.TemplateID))
	requireImport(t, err)
	if m.Source != "user" || len(m.Specs) != 1 || m.Specs[0].Source != "user" || m.Specs[0].Name != rel.OriginalSpecName || m.Specs[0].PackageDigest == rel.PackageDigest {
		t.Fatal("clone lost private identity")
	}
	file, err := r.files.ReadAsset(m.Specs[0].PackageDigest, m.ModelID, "assets/sampling.json")
	requireImport(t, err)
	if len(file) != 44 {
		t.Fatal("missing cloned asset")
	}
	for _, scope := range []struct {
		tenant store.TenantID
		owner  uint
	}{{1, 2}, {2, 1}} {
		other := r.db.InTenant(scope.tenant)
		if _, err := other.VisibleInferenceModel(scope.owner, m.ModelID); !errors.Is(err, store.ErrNotFound) {
			t.Fatal("another owner read the copy", err)
		}
		if err := other.DeleteUserTemplate(scope.owner, m.ModelID); !errors.Is(err, store.ErrNotFound) {
			t.Fatal("another owner deleted the copy", err)
		}
		if err := other.CanReadCatalogPackage(scope.owner, m.PackageDigest); !errors.Is(err, store.ErrNotFound) {
			t.Fatal("another owner read private assets", err)
		}
	}
	tenant := r.db.InTenant(1)
	origin, err := tenant.PrivateOrigin(1, m.Specs[0].ID)
	requireImport(t, err)
	query := "?model_id=" + url.QueryEscape(m.ModelID)
	yaml := r.catalog("GET", "/yaml"+query+"&spec_source=user", nil)
	expectImport(t, yaml, 200, "")
	changed := bytes.ReplaceAll(yaml.Body.Bytes(), []byte("8192"), []byte("4096"))
	expectImport(t, r.catalog("POST", "/import?overwrite=true", changed), 200, "")
	edited, err := tenant.PrivateOrigin(1, m.Specs[0].ID)
	requireImport(t, err)
	if origin.LocalReleaseID != rel.ID || edited.LocalReleaseID != rel.ID || origin.ConfigSHA == edited.ConfigSHA {
		t.Fatal("edit lost origin or did not update fingerprint")
	}
	input, err := json.Marshal(map[string]string{"source_model_id": m.ModelID, "model_id": "private/second"})
	requireImport(t, err)
	expectImport(t, r.catalog("POST", "/clone", input), 201, "")
	child, err := tenant.VisibleInferenceModel(1, "private/second")
	requireImport(t, err)
	inherited, err := tenant.PrivateOrigin(1, child.Specs[0].ID)
	requireImport(t, err)
	if inherited.LocalReleaseID != rel.ID || inherited.ParentID == nil || *inherited.ParentID != origin.PrivateID {
		t.Fatal("broken origin chain")
	}
	expectImport(t, r.mutate(rel.CopyID, "remove", `"1"`, true), 204, "")
	expectImport(t, r.mutate(rel.CopyID, "remove", `"1"`, true), 204, "")
	if copies, err := r.db.CommunityCopies(ctx); err != nil || len(copies) != 0 {
		t.Fatal("retired copy visible", err)
	}
	original, err := r.files.ReadReceived(rel.ReceivedFileSHA, dto.CommunityMaxArtifactBytes)
	if err != nil || !bytes.Equal(raw, original) {
		t.Fatal("lost pinned release", err)
	}
	expectImport(t, r.catalog("DELETE", query, nil), 200, "")
	expectImport(t, r.catalog("DELETE", "?model_id=private%2Fsecond", nil), 200, "")
	if _, err = r.files.ReadReceived(rel.ReceivedFileSHA, dto.CommunityMaxArtifactBytes); err == nil {
		t.Fatal("original survived last reference")
	}
}

func TestCommunityRetireHistoricalDeployment(t *testing.T) {
	r := unstartedImportRig(t)
	next := issueUpgrade(t, r)
	r.start(t)
	rel := r.install(t, importFixture(t, packageFixture), "old")
	latest := r.install(t, next, "upgrade")
	model, err := r.db.UpsertModel(&store.Model{Source: "huggingface", SourceID: "Qwen/Qwen3-8B", Revision: "b968826d9c"})
	requireImport(t, err)
	_, err = r.db.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: 1, State: "present", Path: "/data/qwen"})
	requireImport(t, err)
	dep, err := createDeployment(r.db, &store.Deployment{TenantID: 2, OwnerAccountID: 7, Name: "hidden-deployment", State: store.DeployActive, ModelID: model.ID, TemplateID: rel.TemplateID, TemplateSpecSource: "community", TemplateSpecName: rel.LocalSpecName})
	requireImport(t, err)
	pin := store.DeploymentOrigin{TenantID: 2, DeploymentID: dep.ID, OwnerAccountID: 7, CopyID: rel.CopyID, LocalReleaseID: rel.ID, EffectiveConfigSHA: "old", EffectiveParams: []byte("{}"), ArtifactRefs: []byte("[]")}
	requireImport(t, r.db.DB().Create(&pin).Error)
	remove := func() *httptest.ResponseRecorder { return r.mutate(rel.CopyID, "remove", `"2"`, true) }
	w := remove()
	expectImport(t, w, 409, messages.ErrorCommunityInUse)
	if strings.Contains(w.Body.String(), dep.Name) || strings.Contains(w.Body.String(), `"deployment_ids":[1`) {
		t.Fatal("cross-tenant details leaked")
	}
	_, err = r.db.CreateInstance(&store.Instance{UUID: "still-draining", DeploymentID: dep.ID, NodeID: 1})
	requireImport(t, err)
	requireImport(t, r.db.SetDeploymentState(dep.ID, store.DeployStopped))
	expectImport(t, remove(), 409, messages.ErrorCommunityInUse)
	requireImport(t, r.db.DeleteInstance("still-draining"))
	expectImport(t, remove(), 204, "")
	if _, err = r.files.ReadReceived(latest.ReceivedFileSHA, dto.CommunityMaxArtifactBytes); err == nil {
		t.Fatal("unused original still present")
	}
	if _, err = r.files.ReadAsset(rel.PackageDigest, "qwen/qwen3-8b", "assets/sampling.json"); err != nil {
		t.Fatal("pinned package deleted", err)
	}
	var n int64
	requireImport(t, r.db.DB().Model(&store.Model{}).Where("id = ?", model.ID).Count(&n).Error)
	if n != 1 {
		t.Fatal("shared weights deleted")
	}
	requireImport(t, r.db.DB().Model(&store.ModelFile{}).Where("model_id = ?", model.ID).Count(&n).Error)
	if n != 1 {
		t.Fatal("shared weight file reference removed")
	}
	if again := r.install(t, next, "after-retire"); again.CopyID != rel.CopyID {
		t.Fatal("retired copy cannot be reactivated")
	}
}

type executedTemplate struct{ result dto.CatalogTemplateExport }

func (e *executedTemplate) Export(_ context.Context, _ uint, _ []string, _, _ bool) (dto.CatalogTemplateExport, error) {
	return e.result, nil
}

func TestCommunitySaveDeploymentChain(t *testing.T) {
	r := newImportRig(t)
	signed := importFixture(t, yamlFixture)
	rel := r.install(t, signed, "p2")
	catalog, err := inferencecatalog.ParseYAML(signed)
	requireImport(t, err)
	model := catalog.Models[0]
	spec := model.Specs[0]
	executed, err := templateexport.Build(templateexport.Input{
		DeploymentID: 1, DeploymentName: "first", Engine: spec.Engine, Image: spec.Image,
		Template: &model, TemplateSpec: &spec, TemplateArgs: []string{"--trust-remote-code"},
		Quick:    deploy.LaunchConfig{MaxModelLen: 16384, GPUMemUtil: 0.90},
		GPUCount: 1, GPUs: []templateexport.GPUFact{{Name: "NVIDIA H20", Vendor: "nvidia", MemoryMiB: 97871, ComputeCap: "9.0"}},
	})
	requireImport(t, err)
	if !executed.Saveable || !strings.Contains(executed.YAML, "16384") || strings.Contains(executed.YAML, "flitai-release") {
		t.Fatal("wrong executed export")
	}
	exporter := &executedTemplate{executed.Response()}
	r.handler = api.Router(api.Deps{Store: r.db, AuthSigner: r.signer, CatalogPackages: r.files, CatalogTemplates: exporter})
	dep, err := createDeployment(r.db, &store.Deployment{ID: 1, Name: "first", State: store.DeployActive, TemplateID: rel.TemplateID, TemplateSpecSource: "community", TemplateSpecName: rel.LocalSpecName})
	requireImport(t, err)
	pin := store.DeploymentOrigin{TenantID: 1, DeploymentID: dep.ID, OwnerAccountID: 1, CopyID: rel.CopyID, LocalReleaseID: rel.ID, EffectiveConfigSHA: "old", EffectiveParams: []byte("{}"), ArtifactRefs: []byte("[]")}
	requireImport(t, r.db.DB().Create(&pin).Error)
	path := "/import?from_deployment=1"
	expectImport(t, r.catalog("POST", path, []byte(executed.YAML)), 409, messages.ErrorCommunityChanged)
	save := func(path string) (*store.InferenceModel, *store.PrivateOrigin) {
		t.Helper()
		id := strings.TrimPrefix(path, "/import?from_deployment=")
		preview := httptest.NewRequest("POST", "/api/v1/deployments/"+id+"/catalog-template", nil)
		preview.Header.Set("Authorization", "Bearer "+r.token)
		answer := r.send(preview)
		expectImport(t, answer, 200, "")
		var out dto.CatalogTemplateExport
		requireImport(t, json.Unmarshal(answer.Body.Bytes(), &out))
		if !out.Managed || out.SaveToken == "" || out.SaveDigest != "" {
			t.Fatal("expected scoped save receipt")
		}
		submit := func(body string) *httptest.ResponseRecorder {
			req := httptest.NewRequest("POST", catalogRoute+path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+r.token)
			req.Header.Set("X-Template-Save-Token", out.SaveToken)
			return r.send(req)
		}
		expectImport(t, submit(out.YAML+"\n"), 409, messages.ErrorCommunityChanged)
		w := submit(out.YAML)
		expectImport(t, w, 200, "")
		var result dto.InferenceTemplateImportResult
		requireImport(t, json.Unmarshal(w.Body.Bytes(), &result))
		tenant := r.db.InTenant(1)
		m, err := tenant.VisibleInferenceModel(1, result.ModelID)
		requireImport(t, err)
		yaml := r.catalog("GET", "/yaml?model_id="+url.QueryEscape(m.ModelID), nil)
		if !strings.Contains(yaml.Body.String(), "16384") {
			t.Fatal("save ignored live launch arguments")
		}
		origin, err := tenant.PrivateOrigin(1, m.Specs[0].ID)
		requireImport(t, err)
		return m, origin
	}
	child, first := save(path)
	_, err = createDeployment(r.db, &store.Deployment{Name: "second", State: store.DeployActive, TemplateID: child.ID, TemplateSpecSource: "user", TemplateSpecName: child.Specs[0].Name})
	requireImport(t, err)
	_, second := save("/import?from_deployment=2")
	if first.LocalReleaseID != rel.ID || second.LocalReleaseID != rel.ID || second.ParentID == nil || *second.ParentID != first.PrivateID {
		t.Fatal("second save lost its market origin")
	}
}
