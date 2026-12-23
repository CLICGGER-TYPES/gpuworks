package app

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/marketplace"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/outbound"
)

const onlineRelease = "rel-a500002decd207daf473b300a661a990"
const onlineSHA = "sha256:e056f7123d560a5507d7d24a4014e7ea46386b4cc41ffa15ae75367b6358a7ec"
const onlineSelection = `{"hub":"flitai","plan_id":"P2","release_id":"` + onlineRelease + `"}`

type onlineImportRig struct {
	*importRig
	server                             *httptest.Server
	docs                               map[string][]byte
	file                               []byte
	mu                                 sync.Mutex
	calls, grants, downloads, receipts int
	paths                              []string
	nonce, fault                       string
	report                             bool
}

func onlineRig(t *testing.T, report bool) *onlineImportRig {
	t.Helper()
	r := &onlineImportRig{importRig: unstartedImportRig(t), docs: map[string][]byte{}, file: importFixture(t, "signed/P2-R20.yaml"), report: report}
	for _, name := range []string{"keys", "revocations", "index"} {
		r.docs["/api/v1/catalog/"+name+".json"] = importFixture(t, name+".json")
	}
	r.docs["/api/v1/releases/"+onlineRelease+"/manifest.json"] = importFixture(t, "signed/P2-R20.detail.json")
	r.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { r.respond(t, w, req) }))
	t.Cleanup(r.server.Close)
	r.connect(t)
	return r
}

func (r *onlineImportRig) connect(t *testing.T) {
	t.Helper()
	r.connectWithOrigin(t, "")
}

func (r *onlineImportRig) connectWithOrigin(t *testing.T, origin string) {
	t.Helper()
	cfg := marketplace.OfflineConfig{Directory: r.trust, Now: func() time.Time { return r.now }, Imports: marketplace.NewLocalImports(r.db, r.files, nil)}
	config := map[string]any{"enabled": true, "hub_id": "flitai", "endpoint": r.server.URL, "import_receipts": r.report}
	if origin != "" {
		config["market_origin"] = origin
	}
	data, err := json.Marshal(config)
	requireImport(t, err)
	requireImport(t, os.WriteFile(filepath.Join(r.trust, "online.json"), data, 0600))
	p, err := marketplace.OpenConfigured(t.Context(), r.db, deployment.CommunityInventory{Store: r.db}, cfg, r.marketTransport(t))
	requireImport(t, err)
	r.handler = api.Router(api.Deps{Store: r.db, AuthSigner: r.signer, CatalogPackages: r.files, Outside: api.OutsideSources{Marketplace: p}})
}

func (r *onlineImportRig) marketTransport(t *testing.T) *outbound.SafeTransport {
	t.Helper()
	tr := outbound.TransportWithRoute(func() (outbound.Route, error) { return outbound.Route{Direct: true}, nil }, func() []string { return []string{"127.0.0.1"} })
	roots := x509.NewCertPool()
	roots.AddCert(r.server.Certificate())
	tr.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	t.Cleanup(tr.CloseIdleConnections)
	return tr
}

func (r *onlineImportRig) respond(t *testing.T, w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	document := req.Method == "GET" && req.URL.Path == "/api/v1/plans/P2/files"
	if !document {
		r.calls++
		r.paths = append(r.paths, req.RequestURI)
	}
	for _, k := range []string{"Cookie", "Authorization", "Origin", "Referer", "Forwarded", "X-Forwarded-Host", "Idempotency-Key", "X-Forwarded-For", "If-Match"} {
		if req.Header.Get(k) != "" {
			t.Errorf("unexpected %s sent to Hub", k)
		}
	}
	nonce, token := req.Header.Get("X-Import-Nonce"), req.Header.Get("X-Download-Grant")
	if b, ok := r.docs[req.RequestURI]; ok && req.Method == "GET" && nonce == "" && token == "" {
		if req.RequestURI == "/api/v1/catalog/keys.json" && r.fault == "unavailable" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.fault == "after-transfer" && r.downloads > 0 && req.RequestURI == "/api/v1/catalog/revocations.json" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if req.RequestURI == "/api/v1/releases/"+onlineRelease+"/manifest.json" {
			switch {
			case r.fault == "replaced-before" || r.fault == "replaced-after" && r.downloads > 0:
				w.WriteHeader(http.StatusConflict)
				return
			case r.fault == "withdrawn-after" && r.downloads > 0:
				w.WriteHeader(http.StatusGone)
				return
			case r.fault == "substituted-after" && r.downloads > 0:
				_, _ = w.Write(importFixture(t, "signed/P1-R12.detail.json"))
				return
			}
		}
		_, _ = w.Write(b)
		return
	}
	if document {
		// This Hub does not serve the readable model document.
		w.WriteHeader(http.StatusNotFound)
		return
	}
	const grant = "opaque-test-token-000001"
	const receipt = "opaque-test-receipt-0001"
	switch req.Method + " " + req.RequestURI {
	case "GET /api/v1/releases/old/manifest.json":
		w.WriteHeader(http.StatusConflict)
	case "GET /api/v1/plans/P2/display?release_id=" + onlineRelease:
		w.WriteHeader(http.StatusServiceUnavailable)
	case "POST /api/v1/plans/P2/grants":
		r.grants++
		var body map[string]any
		err := json.NewDecoder(req.Body).Decode(&body)
		risks, _ := body["accepted_risk_ids"].([]any)
		if err != nil || len(body) != 4 || body["action"] != "import" || body["file_sha"] != onlineSHA || body["release_id"] != onlineRelease || len(risks) != 3 || len(nonce) != 43 || nonce == r.nonce || token != "" {
			t.Error("invalid import grant request")
		}
		r.nonce = nonce
		if r.fault == "stopped" {
			w.WriteHeader(410)
			return
		}
		if r.fault == "changed" {
			w.WriteHeader(409)
			return
		}
		if r.fault == "redirect" {
			http.Redirect(w, req, "/unexpected", 307)
			return
		}
		w.WriteHeader(201)
		fmt.Fprintf(w, `{"grant":%q,"expires_at":"2026-12-18T01:05:00Z","filename":"P2.yaml","size":%d}`, grant, len(r.file))
	case "GET /api/v1/plans/P2/download?release_id=" + onlineRelease:
		r.downloads++
		if nonce != r.nonce || token != grant || (req.Header.Get("X-Request-Import-Receipt") == "true") != r.report {
			t.Error("invalid download headers")
		}
		w.Header().Set("Content-Type", "application/yaml")
		w.Header().Set("X-File-SHA256", onlineSHA)
		w.Header().Set("X-Import-Receipt", receipt)
		w.Header().Set("Content-Length", fmt.Sprint(len(r.file)))
		data := bytes.Clone(r.file)
		switch r.fault {
		case "short":
			data = data[:len(data)-1]
		case "long":
			data = append(data, 0)
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		case "digest":
			data[0] ^= 1
		}
		_, _ = w.Write(data)
	case "POST /api/v1/plans/P2/import-receipts":
		r.receipts++
		var body map[string]string
		if json.NewDecoder(req.Body).Decode(&body) != nil || len(body) != 2 || body["receipt"] != receipt || body["release_id"] != onlineRelease || nonce != "" || token != "" {
			t.Error("unexpected receipt fields")
		}
		w.WriteHeader(503) // Optional reporting cannot invalidate a committed copy.
	default:
		t.Error("unexpected outbound request")
		w.WriteHeader(400)
	}
}

func (r *onlineImportRig) check(t *testing.T, grants, downloads, receipts int) int {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.grants != grants || r.downloads != downloads || r.receipts != receipts {
		t.Fatalf("grants/downloads/receipts = %d/%d/%d, want %d/%d/%d", r.grants, r.downloads, r.receipts, grants, downloads, receipts)
	}
	return r.calls
}

func (r *onlineImportRig) post(data []byte, key, tag string) *httptest.ResponseRecorder {
	path := "/api/v1/community/imports"
	if key == "" {
		path += "/preview"
	}
	req := httptest.NewRequest("POST", path, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+r.token)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if tag != "" {
		req.Header.Set("If-Match", tag)
	}
	return r.send(req)
}

func (r *onlineImportRig) read(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/community/plans"+path, nil)
	req.Header.Set("Authorization", "Bearer "+r.token)
	w := r.send(req)
	expectImport(t, w, 200, "")
	return w
}

// Explicitly select the catalog path for tests that need a current index.
func (r *onlineImportRig) selectCatalogRelease(t *testing.T) {
	t.Helper()
	var page dto.CommunityCatalogPage
	requireImport(t, json.Unmarshal(r.read(t, "?limit=20").Body.Bytes(), &page))
	for _, item := range page.Items {
		if item.PlanID == "P2" && item.ReleaseID == onlineRelease && item.FileSHA == onlineSHA && page.IndexRevision > 0 && !page.SyncFailed && !page.Expired {
			return
		}
	}
	t.Fatal("missing current catalog release")
}

func TestCommunityExactReleaseLimits(t *testing.T) {
	r := onlineRig(t, false)
	r.mu.Lock()
	r.fault = "unavailable"
	r.mu.Unlock()
	get := func(release string) *httptest.ResponseRecorder {
		path := "/api/v1/community/plans/P2?hub=flitai&release_id=" + release
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+r.token)
		return r.send(req)
	}
	for range 12 {
		expectImport(t, get(onlineRelease), 500, messages.ErrorCommunityUnavailable)
	}
	expectImport(t, get(onlineRelease), 429, messages.ErrorTooManyRequests)
	expectImport(t, get("different"), 429, messages.ErrorTooManyRequests)
	expectImport(t, r.post([]byte(onlineSelection), "", ""), 429, messages.ErrorTooManyRequests)
	if r.check(t, 0, 0, 0) != 12 {
		t.Fatal("limited requests contacted the Hub")
	}
	r.checkRows(t, 0, 0, 0, 0)
}

func TestCommunityExactReleaseWithOfflineBinding(t *testing.T) {
	r := onlineRig(t, false)
	p, tag := r.preview(t, r.file)
	saved := importResponse(t, r.send(r.request(t, r.file, confirmData(t, p, "import_only"), "file", tag)))
	// The durable binding survives even without an index. A wrong plan must
	// fail locally, while the right one still verifies live availability.
	const query = "?hub=flitai&release_id=" + onlineRelease
	req := httptest.NewRequest(http.MethodGet, "/api/v1/community/plans/P1"+query, nil)
	req.Header.Set("Authorization", "Bearer "+r.token)
	expectImport(t, r.send(req), 409, messages.ErrorCommunityChanged)
	if r.check(t, 0, 0, 0) != 0 {
		t.Fatal("wrong plan reached the Hub")
	}
	var d dto.CommunityReleaseDetail
	requireImport(t, json.Unmarshal(r.read(t, "/P2"+query).Body.Bytes(), &d))
	if d.ResolutionSource != "release" || d.InstallState != "imported" || d.Local == nil || d.Local.CopyID != saved.CopyID || len(d.Diff) != 0 {
		t.Fatal("lost the previous offline import")
	}
	review, etag := r.releasePreview(t)
	if etag != fmt.Sprintf(`"%d"`, d.Local.Revision) || review.ExpectedLocalReleaseID == nil ||
		*review.ExpectedLocalReleaseID != onlineRelease || len(review.Diff) != 0 {
		t.Fatal("release preview omitted the local copy precondition")
	}
	r.check(t, 0, 0, 0)
	r.checkRows(t, 1, 1, 1, 1)
	data := confirmData(t, review, "import_only")
	expectImport(t, r.post(data, "reuse", ""), 412, messages.ErrorCommunityRevision)
	again := importResponse(t, r.post(data, "reuse", etag))
	if !again.Reused || again.CopyID != saved.CopyID || again.ReleaseID != saved.ReleaseID {
		t.Fatal("direct confirmation did not reuse offline original")
	}
	r.check(t, 0, 0, 0)
	r.counts(t, 1, 1, 2)
}

func TestCommunityExactReleaseBeforeCatalogSync(t *testing.T) {
	r := onlineRig(t, false)
	const path = "/P2?hub=flitai&release_id=" + onlineRelease
	denied := r.send(httptest.NewRequest(http.MethodGet, "/api/v1/community/plans"+path, nil))
	if denied.Code != 401 || r.check(t, 0, 0, 0) != 0 {
		t.Fatal("unauthenticated request reached Hub")
	}
	w := r.read(t, path)
	var d dto.CommunityReleaseDetail
	requireImport(t, json.Unmarshal(w.Body.Bytes(), &d))
	if w.Header().Get("Cache-Control") != "no-store" || d.ResolutionSource != "release" || d.ReleaseID != onlineRelease ||
		d.FileSHA != onlineSHA || d.LastVerifiedAt.IsZero() || len(d.Risks) == 0 || bytes.Contains(w.Body.Bytes(), []byte("index_revision")) ||
		bytes.Contains(w.Body.Bytes(), []byte("preview_token")) || r.check(t, 0, 0, 0) != 4 {
		t.Fatal("missing direct release or unexpected catalog/authorization request")
	}
	r.checkRows(t, 0, 0, 0, 0)
	r.selectCatalogRelease(t)
	var indexed dto.CommunityPlanDetail
	requireImport(t, json.Unmarshal(r.read(t, path).Body.Bytes(), &indexed))
	if indexed.ResolutionSource != "catalog" || indexed.IndexRevision < 1 || indexed.CommunityPlan != d.CommunityPlan {
		t.Fatal("catalog catch-up changed the requested release")
	}
	r.check(t, 0, 0, 0)
	r.checkRows(t, 0, 0, 0, 4)
}

func (r *onlineImportRig) releasePreview(t *testing.T) (dto.CommunityPreview, string) {
	t.Helper()
	before := r.check(t, 0, 0, 0)
	w := r.post([]byte(onlineSelection), "", "")
	expectImport(t, w, http.StatusOK, "")
	var review dto.CommunityPreview
	requireImport(t, json.Unmarshal(w.Body.Bytes(), &review))
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Community-Resolution") != "release" ||
		review.PreviewToken == "" || review.ReleaseID != onlineRelease || review.FileSHA != onlineSHA ||
		!review.CanImport || review.CanDeploy || review.RevocationsStale || review.LastVerifiedAt == nil ||
		!review.LastVerifiedAt.Equal(r.now) || !review.ExpiresAt.Equal(r.now.Add(5*time.Minute)) ||
		!slices.Contains(review.Blockers, "REQUIREMENT_UNKNOWN") || len(review.Risks) == 0 ||
		bytes.Contains(w.Body.Bytes(), []byte("index_revision")) || bytes.Contains(w.Body.Bytes(), []byte("resolution_source")) ||
		r.check(t, 0, 0, 0)-before != 3 {
		t.Fatal("direct preview did not use exactly the three signed documents")
	}
	return review, w.Header().Get("ETag")
}

func TestCommunityExactReleasePreview(t *testing.T) {
	r := onlineRig(t, true)
	data := []byte(onlineSelection)
	unauth := httptest.NewRequest(http.MethodPost, "/api/v1/community/imports/preview", bytes.NewReader(data))
	unauth.Header.Set("Content-Type", "application/json")
	if r.send(unauth).Code != 401 {
		t.Fatal("missing authentication")
	}
	for _, field := range []string{"resolution_source", "endpoint", "preview_token"} {
		body := bytes.Replace(data, []byte("}"), []byte(`,"`+field+`":"release"}`), 1)
		if r.post(body, "", "").Code != 400 {
			t.Fatalf("accepted %s", field)
		}
	}
	if r.check(t, 0, 0, 0) != 0 {
		t.Fatal("invalid request contacted Hub")
	}
	first, tag := r.releasePreview(t)
	if tag != "" || first.ExpectedLocalReleaseID != nil {
		t.Fatal("invented a copy revision")
	}
	r.now = r.now.Add(time.Minute)
	second, _ := r.releasePreview(t)
	if first.PreviewToken == second.PreviewToken {
		t.Fatal("reused a preview")
	}
	r.checkRows(t, 0, 0, 0, 0)
	// A catalog catch-up cannot grant a direct ticket deployment authority.
	for _, synced := range []bool{false, true} {
		digests := int64(0)
		if synced {
			r.selectCatalogRelease(t)
			digests = 4
		}
		before := r.check(t, 0, 0, 0)
		expectImport(t, r.post(confirmData(t, second, "configure"), "release-review", tag), 422, messages.ErrorCommunityBlocked)
		if r.check(t, 0, 0, 0)-before != 3 {
			t.Fatal("switched the direct ticket to the catalog path")
		}
		r.checkRows(t, 0, 0, 0, digests)
	}
	heads, err := r.db.CommunityStreams(t.Context(), "flitai")
	requireImport(t, err)
	r.now = r.now.Add(time.Minute)
	before := r.check(t, 0, 0, 0)
	result := importResponse(t, r.post(confirmData(t, second, "import_only"), "release-review", tag))
	if result.Reused || result.Next != "copies" || result.ReleaseID != onlineRelease {
		t.Fatal("did not save the release reviewed before catalog sync")
	}
	r.checkDirectTransfer(t, before, true)
	r.checkRows(t, 1, 1, 1, 4)
	r.checkHeads(t, heads)
}

func (r *onlineImportRig) review(t *testing.T) (dto.CommunityPreview, string) {
	t.Helper()
	r.selectCatalogRelease(t)
	w := r.post([]byte(onlineSelection), "", "")
	expectImport(t, w, 200, "")
	if w.Header().Get("X-Community-Resolution") != "catalog" {
		t.Fatal("wrong preview resolution")
	}
	var p dto.CommunityPreview
	requireImport(t, json.Unmarshal(w.Body.Bytes(), &p))
	return p, w.Header().Get("ETag")
}

func TestCommunityOnlineConfirm(t *testing.T) {
	r := onlineRig(t, true)
	p, tag := r.review(t)
	data := confirmData(t, p, "import_only")
	before := r.check(t, 0, 0, 0)
	for _, invalid := range [][]byte{
		bytes.Replace(data, []byte(`"expected_local_release_id":null,`), nil, 1),
		bytes.Replace(data, []byte(`"intent":`), []byte(`"intent":"import_only","intent":`), 1),
		bytes.Replace(data, []byte(`"intent":`), []byte(`"endpoint":"https://example.invalid/","intent":`), 1),
	} {
		if w := r.post(invalid, "first", tag); w.Code != 400 {
			t.Fatalf("ambiguous metadata returned %d", w.Code)
		}
	}
	bad := p
	bad.PreviewToken = "!" + p.PreviewToken
	expectImport(t, r.post(confirmData(t, bad, "import_only"), "first", tag), 403, messages.ErrorCommunityPreview)
	if r.check(t, 0, 0, 0) != before {
		t.Fatal("unauthenticated ticket reached hub")
	}
	bad = p
	bad.Risks = nil
	expectImport(t, r.post(confirmData(t, bad, "import_only"), "first", tag), 422, messages.ErrorCommunityRisks)
	expectImport(t, r.post(confirmData(t, p, "configure"), "first", tag), 422, messages.ErrorCommunityBlocked)
	r.check(t, 0, 0, 0)
	// Browsing records all four signed index identities, without installing any.
	r.checkRows(t, 0, 0, 0, 4)

	results := make(chan *httptest.ResponseRecorder, 3)
	for range cap(results) {
		go func() { results <- r.post(data, "first", tag) }()
	}
	first := importResponse(t, <-results)
	for i := 1; i < cap(results); i++ {
		if got := importResponse(t, <-results); got != first {
			t.Fatal("duplicate changed result")
		}
	}
	r.checkRows(t, 1, 1, 1, 4)
	savedCalls := r.check(t, 1, 1, 1)
	expectImport(t, r.post(data, "new", tag), 409, messages.ErrorCommunityConsumed)
	expectImport(t, r.post(confirmData(t, p, "configure"), "first", tag), 409, messages.ErrorCommunityIdempotency)
	r.now = r.now.Add(15 * time.Minute)
	r.connect(t)
	if got := importResponse(t, r.post(data, "first", tag)); got != first || savedCalls != r.check(t, 1, 1, 1) {
		t.Fatal("durable retry contacted Hub or changed result")
	}

	again, version := r.review(t)
	other := confirmData(t, again, "import_only")
	expectImport(t, r.post(other, "second", ""), 412, messages.ErrorCommunityRevision)
	if got := importResponse(t, r.post(other, "second", version)); !got.Reused || got.CopyID != first.CopyID {
		t.Fatal("installed release not reused")
	}
	r.checkRows(t, 1, 1, 2, 4)
	r.check(t, 1, 1, 1)
	unused, etag := r.review(t)
	savedCalls = r.check(t, 1, 1, 1)
	r.now = r.now.Add(6 * time.Minute)
	expectImport(t, r.post(confirmData(t, unused, "import_only"), "expired", etag), 403, messages.ErrorCommunityPreview)
	if savedCalls != r.check(t, 1, 1, 1) {
		t.Fatal("expired ticket reached hub")
	}
}

func TestCommunityImportFileIsolation(t *testing.T) {
	r := onlineRig(t, true)
	before := r.check(t, 0, 0, 0)
	invalid := rewriteSignedYAML(t, r.file, func(envelope map[string]json.RawMessage) {
		var signature string
		requireImport(t, json.Unmarshal(envelope["signature"], &signature))
		sig, err := base64.RawURLEncoding.DecodeString(signature)
		requireImport(t, err)
		if len(sig) == 0 {
			t.Fatal("missing release signature")
		}
		sig[0] ^= 1
		envelope["signature"], err = json.Marshal(base64.RawURLEncoding.EncodeToString(sig))
		requireImport(t, err)
	})
	for code, data := range map[string][]byte{
		messages.ErrorCommunityInvalid:   importFixture(t, "signed/P1-tampered.gpuworks-catalog.tar.gz"),
		messages.ErrorCommunityUntrusted: invalid,
	} {
		expectImport(t, r.send(r.request(t, data, nil, "", "")), 422, code)
	}
	r.counts(t, 0, 0, 0)
	r.install(t, importFixture(t, packageFixture), "package")
	r.counts(t, 1, 1, 1)
	if before != r.check(t, 0, 0, 0) {
		t.Fatal("offline verification or import contacted the Hub")
	}
}

func TestCommunityImportAcrossSources(t *testing.T) {
	for _, first := range []string{"online", "file"} {
		t.Run(first+"-first", func(t *testing.T) {
			r := onlineRig(t, true)
			r.checkRows(t, 0, 0, 0, 0)
			// Keep the Hub reachable while uploading. Even a metadata refresh
			// or a receipt on the file path would be an unwanted outbound call.
			transfers := 0
			file := func() dto.CommunityImportResult {
				t.Helper()
				before := r.check(t, transfers, transfers, transfers)
				p, tag := r.preview(t, r.file)
				out := importResponse(t, r.send(r.request(t, r.file, confirmData(t, p, "import_only"), "file", tag)))
				if before != r.check(t, transfers, transfers, transfers) {
					t.Fatal("file import contacted the Hub")
				}
				return out
			}
			online := func() dto.CommunityImportResult {
				t.Helper()
				p, tag := r.review(t)
				return importResponse(t, r.post(confirmData(t, p, "import_only"), "online", tag))
			}
			save, repeat := file, online
			digests := int64(1)
			if first == "online" {
				save, repeat = online, file
				digests, transfers = 4, 1
			}
			saved := save()
			r.checkRows(t, 1, 1, 1, digests)
			r.check(t, transfers, transfers, transfers)
			again := repeat()
			if saved.Reused || !again.Reused || again.CopyID != saved.CopyID || saved.ReleaseID != onlineRelease || again.ReleaseID != saved.ReleaseID {
				t.Fatal("same signed release was not reused")
			}
			r.checkRows(t, 1, 1, 2, 4)
			r.check(t, transfers, transfers, transfers)
			copies, err := r.db.CommunityCopies(t.Context())
			requireImport(t, err)
			if len(copies) != 1 || copies[0].Revision != 1 || copies[0].CopyID != saved.CopyID || copies[0].ReceivedFileSHA != onlineSHA {
				t.Fatal("reuse changed the copy head")
			}
			raw, err := r.files.ReadReceived(onlineSHA, dto.CommunityMaxArtifactBytes)
			requireImport(t, err)
			if !bytes.Equal(raw, r.file) {
				t.Fatal("stored bytes changed across sources")
			}
			t.Logf("copies=0/1/1 releases=0/1/1 operations=0/1/2 transfers=%d file_hub_calls=0", transfers)
		})
	}
}

func TestCommunityOnlineRejectsUnknownHubAndStaleLink(t *testing.T) {
	r := onlineRig(t, false)
	path := []byte(`{"hub":"flitai","plan_id":"P2","release_id":"` + onlineRelease + `"}`)
	before := r.check(t, 0, 0, 0)
	expectImport(t, r.post(bytes.Replace(path, []byte("flitai"), []byte("other"), 1), "", ""), 422, messages.ErrorCommunityUntrusted)
	if before != r.check(t, 0, 0, 0) {
		t.Fatal("unknown hub triggered an outbound call")
	}
	expectImport(t, r.post(bytes.Replace(path, []byte(onlineRelease), []byte("old"), 1), "", ""), 409, messages.ErrorCommunityChanged)
	r.checkRows(t, 0, 0, 0, 0)
	r.selectCatalogRelease(t)
	expectImport(t, r.post(bytes.Replace(path, []byte(onlineRelease), []byte("old"), 1), "", ""), 409, messages.ErrorCommunityChanged)
	r.check(t, 0, 0, 0)
	r.checkRows(t, 0, 0, 0, 4)
}

func TestCommunityOnlineFinalTrustCheck(t *testing.T) {
	r := onlineRig(t, true)
	p, tag := r.review(t)
	data := confirmData(t, p, "import_only")
	r.mu.Lock()
	r.fault = "after-transfer"
	r.mu.Unlock()
	expectImport(t, r.post(data, "recheck", tag), 500, messages.ErrorCommunityUnavailable)
	r.check(t, 1, 1, 0)
	r.checkRows(t, 0, 0, 0, 4)
	r.mu.Lock()
	r.fault = ""
	r.mu.Unlock()
	importResponse(t, r.post(data, "recheck", tag))
	r.check(t, 2, 2, 1)
	r.checkRows(t, 1, 1, 1, 4)
}

func TestCommunityOnlineDeliveryFailure(t *testing.T) {
	r := onlineRig(t, false)
	p, tag := r.review(t)
	data := confirmData(t, p, "import_only")
	for i, c := range []struct {
		fault     string
		status    int
		code      string
		downloads int
	}{
		{"stopped", 410, messages.ErrorCommunityDelisted, 0}, {"changed", 409, messages.ErrorCommunityChanged, 0},
		{"redirect", 500, messages.ErrorCommunityUnavailable, 0}, {"digest", 422, messages.ErrorCommunityUntrusted, 1},
		{"long", 422, messages.ErrorCommunityUntrusted, 2}, {"short", 500, messages.ErrorCommunityUnavailable, 3},
	} {
		r.mu.Lock()
		r.fault = c.fault
		r.mu.Unlock()
		expectImport(t, r.post(data, "retry", tag), c.status, c.code)
		r.check(t, i+1, c.downloads, 0)
		r.checkRows(t, 0, 0, 0, 4)
	}
	r.mu.Lock()
	r.fault = ""
	r.mu.Unlock()
	importResponse(t, r.post(data, "retry", tag))
	r.check(t, 7, 4, 0)
	r.checkRows(t, 1, 1, 1, 4)
}
