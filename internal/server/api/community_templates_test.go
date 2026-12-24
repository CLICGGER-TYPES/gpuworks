package api

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/marketplace"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func communityFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "marketplace", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func communityRig(t *testing.T) *tokenRig {
	t.Helper()
	rig := newTokenRig(t, func(d *Deps) {
		dir := t.TempDir()
		for _, name := range []string{"trust.json", "keys.json", "revocations.json"} {
			data := communityFixture(t, name)
			if name == "trust.json" {
				var cfg map[string]json.RawMessage
				if err := json.Unmarshal(data, &cfg); err != nil || string(cfg["test_only"]) != "true" {
					t.Fatal("expected a test-only trust fixture")
				}
				delete(cfg, "test_only")
				var err error
				if data, err = json.Marshal(cfg); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		now := func() time.Time { return time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC) }
		cfg := marketplace.OfflineConfig{Directory: dir, Now: now}
		service, err := marketplace.OpenOffline(t.Context(), d.Store, deployment.CommunityInventory{Store: d.Store}, cfg)
		if err != nil || service == nil {
			t.Fatalf("opening offline marketplace: %v", err)
		}
		d.Outside.Marketplace = service
	})
	t.Cleanup(func() { rig.st.Close() })
	return rig
}

func previewRequest(rig *tokenRig, token, contentType string, data []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/community/imports/preview", bytes.NewReader(data))
	req.Header.Set("Content-Type", contentType)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	rig.h.ServeHTTP(rec, req)
	return rec
}

func uploadCommunity(rig *tokenRig, token, field string, files ...[]byte) *httptest.ResponseRecorder {
	rig.t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	for _, raw := range files {
		part, err := w.CreateFormFile(field, "untrusted.name")
		if err != nil {
			rig.t.Fatal(err)
		}
		if _, err = part.Write(raw); err != nil {
			rig.t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		rig.t.Fatal(err)
	}
	return previewRequest(rig, token, w.FormDataContentType(), body.Bytes())
}

func checkCommunityStatus(t *testing.T, rec *httptest.ResponseRecorder, want int, code string) {
	t.Helper()
	var result struct {
		Code string `json:"code"`
	}
	if rec.Code != want || (code != "" && (json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Code != code)) {
		t.Fatalf("expected %d %s, got %d %s", want, code, rec.Code, result.Code)
	}
}

func TestCommunityReadPermissionsAndDisabledMarket(t *testing.T) {
	rig := communityRig(t)
	member := sessionFor(t, rig, "user")
	for _, token := range []string{member, rig.session} {
		me := rig.do(token, "GET", "/api/v1/auth/me", "")
		checkCommunityStatus(t, me, 200, "")
		if bytes.Contains(me.Body.Bytes(), []byte(`"template_market_online"`)) {
			t.Fatal("offline session advertised a market connection")
		}
		checkCommunityStatus(t, rig.do(token, "GET", "/api/v1/community/copies", ""), 200, "")
		checkCommunityStatus(t, rig.do(token, "GET", "/api/v1/community/plans?hub=flitai", ""), 403, messages.ErrorCommunityOffline)
		checkCommunityStatus(t, rig.do(token, "GET", "/api/v1/community/plans/P2?hub=flitai&release_id=R20", ""), 403, messages.ErrorCommunityOffline)
	}
	checkCommunityStatus(t, rig.do("", "GET", "/api/v1/community/plans?hub=flitai&plan_id=P2&release_id=R20", ""), 401, ErrorAuthenticationRequired)
}

func TestCommunityLinkAccess(t *testing.T) {
	const path = "/api/v1/community/imports/resolve-link"
	const body = `{"link":"https://market.example/import/P2/R20"}`
	rr := newRestrictionRig(t)
	for _, tc := range []struct {
		token  string
		status int
		code   string
	}{
		{"", 401, ErrorAuthenticationRequired},
		{rr.member, 403, messages.ErrorCommunityOffline},
		{rr.session, 403, messages.ErrorCommunityOffline},
	} {
		w := rr.do(tc.token, "POST", path, body)
		checkCommunityStatus(t, w, tc.status, tc.code)
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Error("policy failure allowed caching")
		}
	}
	checkCommunityStatus(t, rr.do(rr.member, "GET", path, ""), 405, "")
	checkCommunityStatus(t, rr.do(rr.member, "POST", path+"/other", body), 404, "")
	rr.restrict()
	rec := rr.do(rr.member, "POST", path, body)
	checkCommunityStatus(t, rec, 403, ErrorActionNotAllowed)
	_, params := refusalOf(t, rec)
	if len(params) != 1 || params["action"] != "templates.read" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("link resolution requires template read access and must not be cached")
	}
}

func TestCommunityCatalogQuery(t *testing.T) {
	q, paged, err := parseCatalogQuery("hub=flitai&q=qwen")
	if err != nil || paged || q.Q != "qwen" || q.Hub != "flitai" {
		t.Fatal("changed legacy list contract")
	}
	q, paged, err = parseCatalogQuery("model_key=qwen%2F8b")
	if err != nil || !paged || q.ModelKey != "qwen/8b" {
		t.Fatal("missing exact model filter")
	}
	q, paged, err = parseCatalogQuery("limit=1&source=community&gpu=H20&engine=vllm&compatible_only=true&cursor=x&index_revision=42")
	if err != nil || !paged || !q.CompatibleOnly || q.Limit != 1 || q.IndexRevision != 42 || q.Source != "community" || q.GPU != "H20" || q.Engine != "vllm" {
		t.Fatal("lost filters")
	}
	for _, raw := range []string{"model_key=", "model_key=../x", "model_key=a&model_key=b", "limit=0", "limit=101", "cursor=x", "cursor=&index_revision=1", "index_revision=1", "limit=bad", "index_revision=-1&cursor=x", "compatible_only=1", "q=x&q=y", "source=all", "hub=f&hub=g", "gpu=%ff%", "endpoint=https://example.com", "release_id=x", "nodes=1"} {
		if _, _, err := parseCatalogQuery(raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestCommunityCatalogErrors(t *testing.T) {
	for code, status := range map[string]int{
		ErrorListPageInvalid:                  400,
		ErrorListFilterInvalid:                400,
		messages.ErrorCommunityLinkInvalid:    400,
		messages.ErrorCommunityOffline:        403,
		messages.ErrorCommunityNotFound:       404,
		messages.ErrorCommunityCatalogChanged: 409,
		messages.ErrorCommunityChanged:        409,
		messages.ErrorCommunityRevoked:        410,
		messages.ErrorCommunityDelisted:       410,
		messages.ErrorCommunityUntrusted:      422,
		messages.ErrorCommunityExpired:        422,
		messages.ErrorTooManyRequests:         429,
		messages.ErrorCommunityUnavailable:    500,
	} {
		rec := httptest.NewRecorder()
		communityError(rec, messages.NewProductError(code, "catalog error", nil))
		checkCommunityStatus(t, rec, status, code)
	}
}

// Docker args no import may state are a wrong request with their own code, not
// a failure of the marketplace, wherever a market template is written.
func TestCommunityWritesNameARefusedDockerArg(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/", nil)
	for args, code := range map[string]string{"--init tool": deploy.ErrorDockerArgNotAnOption, "--hostname": deploy.ErrorDockerArgValueMissing} {
		refusal := inferencecatalog.ValidateWrittenDockerArgs(inferencecatalog.FlatCatalog{Models: []inferencecatalog.InferenceModel{{
			ModelID: "acme/x", Specs: []inferencecatalog.InferenceSpec{{Name: "a", DockerArgs: []string{args}}},
		}}})
		for name, write := range map[string]func(http.ResponseWriter){
			"import": func(w http.ResponseWriter) { communityError(w, refusal) },
			"clone":  func(w http.ResponseWriter) { (&apiHandlers{}).writeCopyError(w, request, refusal) },
			"save":   func(w http.ResponseWriter) { writeCatalogTemplateError(w, refusal) },
		} {
			t.Run(name+" "+code, func(t *testing.T) {
				rec := httptest.NewRecorder()
				write(rec)
				checkCommunityStatus(t, rec, http.StatusBadRequest, code)
			})
		}
	}
}

func TestCommunityFailureSemantics(t *testing.T) {
	refusal := messages.Retryable(messages.ErrorClusterDatabaseBusy, 2*time.Second, nil, "busy")
	send := func(method, path string, err error) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { communityError(w, err) })
		answerScope(openLedger(method, path, handler)).ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		return rec
	}
	rec := send("GET", "/api/v1/community/copies", refusal)
	checkCommunityStatus(t, rec, 503, messages.ErrorClusterDatabaseBusy)
	if rec.Header().Get("Retry-After") != "2" {
		t.Fatal("lost refusal backoff")
	}
	for code, err := range map[string]error{
		messages.ErrorClusterWriteOutcomeUnknown: refusal,
		messages.ErrorCommunityUnavailable:       messages.NewProductError(messages.ErrorCommunityUnavailable, "unavailable", nil),
	} {
		rec = send("POST", "/api/v1/community/imports", err)
		checkCommunityStatus(t, rec, 500, code)
		if rec.Header().Get("Retry-After") != "" || rec.Header().Get("X-Gpuworks-Refusal") != "" {
			t.Fatal("a possible write was advertised as retryable")
		}
	}
}

func TestCommunityOfflinePreviewHTTP(t *testing.T) {
	rig := communityRig(t)
	member := sessionFor(t, rig, "user")
	raw := communityFixture(t, "signed/P1-R12.gpuworks-catalog.tar.gz")
	checkCommunityStatus(t, uploadCommunity(rig, "", "file", raw), 401, "")
	checkCommunityStatus(t, uploadCommunity(rig, member, "file", raw), 403, "ADMINISTRATOR_REQUIRED")
	rec := uploadCommunity(rig, rig.session, "file", raw)
	checkCommunityStatus(t, rec, 200, "")
	var review dto.CommunityPreview
	if err := json.Unmarshal(rec.Body.Bytes(), &review); err != nil {
		t.Fatal(err)
	}
	if !review.CanImport || review.CanDeploy || review.Hub != "flitai" || review.Format != "tar.gz" ||
		len(review.Files) != 3 || review.Files[1].Path != "models/qwen/qwen3-8b/assets/sampling.json" ||
		review.Files[1].Size != 44 || review.Files[1].SHA256 == "" || len(review.Risks) != 1 || review.Risks[0].Code != "bundled_files" ||
		review.PreviewToken == "" || review.LastVerifiedAt == nil || review.ExpiresAt.Sub(*review.LastVerifiedAt) != 5*time.Minute ||
		!bytes.Contains(rec.Body.Bytes(), []byte(`"expected_local_release_id":null`)) || rec.Header().Get("ETag") != "" ||
		rec.Header().Get("Cache-Control") != "no-store" || slices.Contains(review.Blockers, messages.ErrorCommunityDeploy) {
		t.Fatal("unexpected first preview, provenance, or permission decision")
	}
	rec = uploadCommunity(rig, rig.mint("read"), "file", communityFixture(t, "signed/P2-R20.yaml"))
	checkCommunityStatus(t, rec, 200, "")
	var restricted dto.CommunityPreview
	if err := json.Unmarshal(rec.Body.Bytes(), &restricted); err != nil || !restricted.CanImport || restricted.CanDeploy ||
		!slices.Contains(restricted.Blockers, messages.ErrorCommunityDeploy) || len(restricted.Risks) != 3 ||
		restricted.Risks[1].FieldPath != "spec.pre_start_script" || restricted.Risks[1].Value != "#!/bin/sh\necho 'H20 preflight fixture'\n" {
		t.Fatal("lost the read token's deployment restriction or the signed risk text")
	}
	rec = rig.do(member, "GET", "/api/v1/community/copies", "")
	checkCommunityStatus(t, rec, 200, "")
	var copies dto.List[dto.CommunityCopy]
	if err := json.Unmarshal(rec.Body.Bytes(), &copies); err != nil || copies.Items == nil || copies.Total != 0 {
		t.Fatal("a preview created a copy")
	}

	// Install an earlier release through the store fixture only.
	old, _, err := rig.st.StoreCommunitySpec(store.VerifiedCommunitySpec{
		HubID: review.Hub, PlanID: review.PlanID, PublisherID: review.PublisherID, PublisherKind: "individual",
		ReleaseID: "older", Version: "v0", ManifestSHA: "original", Manifest: []byte("old"), ReceivedFileSHA: "first",
		Model: store.InferenceModel{ModelID: review.ModelKey, Specs: []store.InferenceSpecRow{{
			Name: review.SpecName, Engine: "vllm", Quantization: "bf16", WeightSources: "[]", GPUs: "{}", Image: "example:old",
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec = uploadCommunity(rig, rig.session, "file", raw)
	checkCommunityStatus(t, rec, 200, "")
	var upgrade dto.CommunityPreview
	if err := json.Unmarshal(rec.Body.Bytes(), &upgrade); err != nil || rec.Header().Get("ETag") != `"1"` ||
		upgrade.ExpectedLocalReleaseID == nil || *upgrade.ExpectedLocalReleaseID != "older" || len(upgrade.Diff) == 0 {
		t.Fatal("missing upgrade precondition or diff")
	}
	rec = rig.do(member, "GET", "/api/v1/community/copies", "")
	checkCommunityStatus(t, rec, 200, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &copies); err != nil || copies.Total != 1 || len(copies.Items) != 1 ||
		copies.Items[0].CopyID != old.CopyID || copies.Items[0].Revision != 1 || copies.Items[0].SpecName != review.SpecName ||
		copies.Items[0].TemplateID != old.TemplateID || copies.Items[0].LocalSpecName != old.LocalSpecName ||
		copies.Items[0].ReleaseID != "older" {
		t.Fatal("preview changed the installed version or exposed the internal spec name")
	}
}

func TestCommunityPreviewRejectsInvalidUploads(t *testing.T) {
	rig := communityRig(t)
	token := rig.session
	raw := communityFixture(t, "signed/P2-R20.yaml")
	checkCommunityStatus(t, uploadCommunity(rig, token, "file", raw, raw), 400, messages.ErrorCommunityUpload)
	checkCommunityStatus(t, uploadCommunity(rig, token, "metadata", raw), 400, messages.ErrorCommunityUpload)
	checkCommunityStatus(t, uploadCommunity(rig, token, "file", nil), 400, messages.ErrorCommunityUpload)
	checkCommunityStatus(t, uploadCommunity(rig, token, "file", make([]byte, dto.CommunityMaxArtifactBytes+1)), 413, messages.ErrorCommunityTooLarge)
	checkCommunityStatus(t, uploadCommunity(rig, token, "file", communityFixture(t, "signed/P1-tampered.gpuworks-catalog.tar.gz")), 422, "")
	checkCommunityStatus(t, previewRequest(rig, token, "application/yaml", raw), 415, messages.ErrorCommunityUpload)
	for _, payload := range []string{`{"url":"https://example.invalid"}`, `{"plan_id":"p","release_id":"r"}`, `{"hub":"flitai","plan_id":"p","release_id":"r","release_id":"z"}`, `{"hub":"flitai","plan_id":"p","release_id":"r","accepted_risk_ids":[]}`} {
		checkCommunityStatus(t, previewRequest(rig, token, "application/json", []byte(payload)), 400, "")
	}
	checkCommunityStatus(t, previewRequest(rig, token, "application/json", []byte(`{}`)), 400, messages.ErrorCommunityRequest)
	checkCommunityStatus(t, previewRequest(rig, sessionFor(t, rig, "user"), "application/json", []byte(`{"hub":"flitai","plan_id":"p","release_id":"r"}`)), 403, "")
	checkCommunityStatus(t, previewRequest(rig, token, "application/json", []byte(`{"hub":"flitai","plan_id":"p","release_id":"r"}`)), 403, messages.ErrorCommunityOffline)
	checkCommunityStatus(t, rig.do(token, "GET", "/api/v1/community/plans", ""), 403, messages.ErrorCommunityOffline)
	checkCommunityStatus(t, rig.do(token, "POST", "/api/v1/community/imports", "{}"), 415, messages.ErrorCommunityUpload)
}
