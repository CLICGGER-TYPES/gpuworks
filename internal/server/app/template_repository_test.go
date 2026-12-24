package app

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/marketplace"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func templateCatalogArchive(t *testing.T, tamper bool) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	add := func(path string, raw []byte) {
		w, err := z.Create(path)
		requireImport(t, err)
		_, err = w.Write(raw)
		requireImport(t, err)
	}
	for _, name := range []string{"keys.json", "revocations.json", "index.json"} {
		add(name, importFixture(t, name))
	}
	var set struct {
		Vectors []struct {
			Artifact, Detail, Format string
			Release                  string `json:"release_id"`
		}
	}
	requireImport(t, json.Unmarshal(importFixture(t, "signed/vectors.json"), &set))
	for _, v := range set.Vectors {
		prefix := "releases/" + v.Release + "/"
		add(prefix+"manifest.json", importFixture(t, "signed/"+v.Detail))
		raw := importFixture(t, "signed/"+v.Artifact)
		if tamper && v.Release == onlineRelease {
			raw[0] ^= 1
		}
		add(prefix+"template."+v.Format, raw)
	}
	requireImport(t, z.Close())
	return b.Bytes()
}

func TestTemplateRepositoryOfflineHTTP(t *testing.T) {
	ctx := t.Context()
	r := &onlineImportRig{importRig: unstartedImportRig(t)}
	dir := filepath.Join(r.root, "offline")
	cfg := marketplace.OfflineConfig{Directory: dir, Now: func() time.Time { return r.now }, Imports: marketplace.NewLocalImports(r.db, r.files, nil)}
	start := func() (*marketplace.Repository, error) {
		s, err := marketplace.OpenRepository(ctx, r.db, deployment.CommunityInventory{Store: r.db}, cfg, nil)
		if s != nil {
			r.handler = api.Router(api.Deps{Store: r.db, AuthSigner: r.signer, CatalogPackages: r.files, Outside: api.OutsideSources{Marketplace: s}})
		}
		return s, err
	}
	s, err := start()
	requireImport(t, err)
	const path = "/api/v1/server/template-repository"
	get := func(path string) []byte {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+r.token)
		w := r.send(req)
		expectImport(t, w, 200, "")
		return w.Body.Bytes()
	}
	var current dto.TemplateRepository
	requireImport(t, json.Unmarshal(get(path), &current))
	if current.Mode != "flitai" || current.Enabled || current.Revision == "" || current.HubID != "flitai" {
		t.Fatalf("default: %+v", current)
	}
	trust, err := os.ReadFile(filepath.Join(r.trust, "trust.json"))
	requireImport(t, err)
	in := dto.TemplateRepositoryUpdate{Revision: current.Revision, Mode: "offline", HubID: "flitai", Trust: string(trust)}
	upload := func(zip []byte, duplicate bool) *httptest.ResponseRecorder {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		data, err := json.Marshal(in)
		requireImport(t, err)
		requireImport(t, form.WriteField("config", string(data)))
		if duplicate {
			requireImport(t, form.WriteField("config", string(data)))
		}
		part, err := form.CreateFormFile("catalog", "../../catalog.zip")
		requireImport(t, err)
		_, err = part.Write(zip)
		requireImport(t, err)
		requireImport(t, form.Close())
		req := httptest.NewRequest("PUT", path, &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+r.token)
		return r.send(req)
	}
	good := templateCatalogArchive(t, false)
	bad := templateCatalogArchive(t, true)
	expectImport(t, upload(good, true), 400, messages.ErrorCommunityRequest)
	if w := upload(bad, false); w.Code < 400 || w.Code >= 500 {
		t.Fatalf("tampered archive: %d %s", w.Code, w.Body)
	}
	rows, err := r.db.CommunityStreams(ctx, "flitai")
	requireImport(t, err)
	if len(rows) != 0 || s.Settings().Revision != current.Revision {
		t.Fatal("partial import leaked after invalid artifact")
	}
	w := upload(good, false)
	if w.Code != 200 {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	requireImport(t, json.Unmarshal(w.Body.Bytes(), &current))
	if current.Mode != "offline" || current.Enabled || current.OfflineCount != 4 || !s.LocalCatalog() || bytes.Contains(w.Body.Bytes(), []byte("public_key")) {
		t.Fatalf("offline: %+v", current)
	}
	if w = upload(good, false); w.Code != 409 {
		t.Fatalf("stale write: %d %s", w.Code, w.Body)
	}
	in.Revision = current.Revision
	in.Trust = ""
	in.HubID = ""
	if w = upload(bad, false); w.Code < 400 || s.Settings().Revision != current.Revision {
		t.Fatal("invalid replacement displaced prior archive")
	}
	me := get("/api/v1/auth/me")
	if !bytes.Contains(me, []byte(`"template_market_local":true`)) || bytes.Contains(me, []byte(`"template_market_online":true`)) {
		t.Fatalf("missing local catalog flag: %s", me)
	}
	r.selectCatalogRelease(t)
	req := httptest.NewRequest("POST", "/api/v1/community/imports/resolve-link", bytes.NewBufferString(`{"link":"https://example.org/import/P2/latest"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+r.token)
	expectImport(t, r.send(req), 403, messages.ErrorCommunityOffline)
	s, err = start()
	requireImport(t, err)
	if s.OnlineEnabled() || !s.LocalCatalog() {
		t.Fatal("restart changed repository")
	}
	r.selectCatalogRelease(t)
	review := r.post([]byte(onlineSelection), "", "")
	expectImport(t, review, 200, "")
	var preview dto.CommunityPreview
	requireImport(t, json.Unmarshal(review.Body.Bytes(), &preview))
	res := importResponse(t, r.post(confirmData(t, preview, "import_only"), "airgap", review.Header().Get("ETag")))
	if res.ReleaseID != onlineRelease || res.CopyID == "" {
		t.Fatal("offline template was not installed")
	}
	var copies dto.List[dto.CommunityCopy]
	requireImport(t, json.Unmarshal(get("/api/v1/community/copies"), &copies))
	if len(copies.Items) != 1 || copies.Items[0].CopyID != res.CopyID {
		t.Fatal("missing installed original")
	}
	if bytes.Contains(get("/api/v1/settings"), []byte("template_repository")) {
		t.Fatal("raw repository exposed via generic settings")
	}
	// A different publisher must not invalidate the local deployment proof.
	saved, err := s.SetRepository(ctx, dto.TemplateRepositoryUpdate{Revision: current.Revision, Mode: "private", HubID: "other", Endpoint: "https://other.internal"}, nil)
	requireImport(t, err)
	if s.LocalCatalog() || s.OnlineEnabled() {
		t.Fatal("inactive archive remained selectable")
	}
	local, err := r.db.InTenant(1).DeploymentTemplate(ctx, 1, copies.Items[0].TemplateID, store.CommunitySpecSource, copies.Items[0].LocalSpecName, "")
	requireImport(t, err)
	_, err = s.VerifyDeployment(ctx, deployment.ReviewRequest{Caller: deployment.Caller{Account: 1, Tenant: 1}, Template: local})
	requireImport(t, err)
	// The installed copy must be readable against its original hub, even after switching repositories.
	var original dto.List[dto.CommunityCopy]
	requireImport(t, json.Unmarshal(get("/api/v1/community/copies?copy_id="+res.CopyID), &original))
	if len(original.Items) != 1 || original.Items[0].CommunityPlan != copies.Items[0].CommunityPlan || len(original.Items[0].Files) == 0 {
		t.Fatal("installed original changed after switching repositories")
	}
	raw := importFixture(t, yamlFixture)
	expectImport(t, r.send(r.request(t, raw, nil, "", "")), 422, messages.ErrorCommunityUntrusted)
	stale := copies.Items[0]
	stale.Revision++
	if err := s.ReadOriginal(ctx, &stale, raw); err == nil || len(stale.Files) != 0 {
		t.Fatal("stale revision exposed an original")
	}
	if err := s.ReadOriginal(ctx, &copies.Items[0], importFixture(t, packageFixture)); err == nil || len(copies.Items[0].Files) != 0 {
		t.Fatal("a different signed original was accepted")
	}
	in.Revision = saved.Revision
	in.HubID = "flitai"
	_, err = s.SetRepository(ctx, in, nil)
	requireImport(t, err)
	if !s.LocalCatalog() {
		t.Fatal("previous offline archive was not reusable")
	}
	r.now = r.now.Add(366 * 24 * time.Hour)
	in.Revision = s.Settings().Revision
	expectImport(t, upload(good, false), 422, messages.ErrorCommunityExpired)
	r.now = r.now.Add(-366 * 24 * time.Hour)
	files, err := filepath.Glob(filepath.Join(dir, "catalog-*.zip"))
	requireImport(t, err)
	if len(files) != 1 {
		t.Fatalf("archive count %d", len(files))
	}
	requireImport(t, os.WriteFile(files[0], bad, 0600))
	s, err = start()
	if err == nil || s == nil || s.OnlineEnabled() || s.LocalCatalog() || s.Settings().Mode != "offline" {
		t.Fatal("corrupt local archive did not fail closed")
	}
}
