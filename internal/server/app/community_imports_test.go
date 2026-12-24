package app

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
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
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/marketplace"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type importRig struct {
	db          *store.Store
	files       *packages.Store
	root, trust string
	handler     http.Handler
	token       string
	signer      *auth.TokenSigner
	now         time.Time
}

func requireImport(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func importFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "marketplace", "testdata", name))
	requireImport(t, err)
	return data
}

func newImportRig(t *testing.T) *importRig {
	t.Helper()
	rig := unstartedImportRig(t)
	rig.start(t)
	return rig
}

func unstartedImportRig(t *testing.T) *importRig {
	t.Helper()
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "db.sqlite"), bus.New())
	requireImport(t, err)
	t.Cleanup(func() { _ = db.Close() })
	files, err := packages.New(filepath.Join(root, "catalog-packages"))
	requireImport(t, err)
	signer, err := auth.NewTokenSigner("signed-import-test-only", time.Hour)
	requireImport(t, err)
	_, _, _, err = db.EnsureAdmin("admin", "gpuworks-test-password-2026")
	requireImport(t, err)
	user, ok := db.VerifyUser("admin", "gpuworks-test-password-2026")
	if !ok {
		t.Fatal("admin not found")
	}
	_, session, err := db.CreateManagementSession(user, time.Hour, 24*time.Hour)
	requireImport(t, err)
	token, err := signer.Sign(auth.Claims{Username: user.Username, Role: user.Role, UserID: user.ID, SessionID: session.TokenHash})
	requireImport(t, err)
	dir := filepath.Join(root, "marketplace")
	requireImport(t, os.Mkdir(dir, 0700))
	var trust map[string]json.RawMessage
	requireImport(t, json.Unmarshal(importFixture(t, "trust.json"), &trust))
	if string(trust["test_only"]) != "true" {
		t.Fatal("expected fixture root")
	}
	delete(trust, "test_only")
	b, err := json.Marshal(trust)
	requireImport(t, err)
	requireImport(t, os.WriteFile(filepath.Join(dir, "trust.json"), b, 0600))
	for _, name := range []string{"keys.json", "revocations.json"} {
		requireImport(t, os.WriteFile(filepath.Join(dir, name), importFixture(t, name), 0600))
	}
	return &importRig{root: root, trust: dir, db: db, files: files, token: token, signer: signer, now: time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)}
}

func (r *importRig) start(t *testing.T) {
	t.Helper()
	cfg := marketplace.OfflineConfig{Directory: r.trust, Now: func() time.Time { return r.now }, Imports: marketplace.NewLocalImports(r.db, r.files, nil)}
	s, err := marketplace.OpenOffline(t.Context(), r.db, deployment.CommunityInventory{Store: r.db}, cfg)
	requireImport(t, err)
	r.handler = api.Router(api.Deps{Store: r.db, AuthSigner: r.signer, CatalogPackages: r.files, Outside: api.OutsideSources{Marketplace: s}})
}

func (r *importRig) request(t *testing.T, raw, metadata []byte, key, etag string) *http.Request {
	t.Helper()
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	path := "/api/v1/community/imports"
	if metadata == nil {
		path += "/preview"
	} else {
		requireImport(t, w.WriteField("metadata", string(metadata)))
	}
	part, err := w.CreateFormFile("file", "untrusted-name.yaml")
	requireImport(t, err)
	_, err = part.Write(raw)
	requireImport(t, err)
	requireImport(t, w.Close())
	req := httptest.NewRequest(http.MethodPost, path, &b)
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+r.token)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if etag != "" {
		req.Header.Set("If-Match", etag)
	}
	return req
}

func (r *importRig) send(req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.handler.ServeHTTP(w, req)
	return w
}

func expectImport(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var got struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != status || code != got.Code {
		t.Fatalf("want %d %s, got %d %s", status, code, w.Code, got.Code)
	}
}

func (r *importRig) preview(t *testing.T, raw []byte) (dto.CommunityPreview, string) {
	t.Helper()
	w := r.send(r.request(t, raw, nil, "", ""))
	expectImport(t, w, 200, "")
	var p dto.CommunityPreview
	requireImport(t, json.Unmarshal(w.Body.Bytes(), &p))
	return p, w.Header().Get("ETag")
}

func confirmData(t *testing.T, p dto.CommunityPreview, intent string) []byte {
	t.Helper()
	in := dto.CommunityImport{PreviewToken: p.PreviewToken, ExpectedLocalReleaseID: p.ExpectedLocalReleaseID, AcceptedRiskIDs: []string{}, Intent: intent}
	for _, risk := range p.Risks {
		if risk.Level == "high" {
			in.AcceptedRiskIDs = append(in.AcceptedRiskIDs, risk.ID)
		}
	}
	b, err := json.Marshal(in)
	requireImport(t, err)
	return b
}

func importResponse(t *testing.T, w *httptest.ResponseRecorder) dto.CommunityImportResult {
	t.Helper()
	expectImport(t, w, 200, "")
	var result dto.CommunityImportResult
	requireImport(t, json.Unmarshal(w.Body.Bytes(), &result))
	if result.CopyID == "" || result.ReleaseID == "" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("missing import result or cache control")
	}
	return result
}

func (r *importRig) counts(t *testing.T, copies, releases, operations int64) {
	t.Helper()
	r.checkRows(t, copies, releases, operations, releases)
}
func (r *importRig) checkRows(t *testing.T, copies, releases, operations, digests int64) {
	t.Helper()
	for table, want := range map[string]int64{"community_copies": copies, "community_releases": releases, "inference_specs": releases,
		"community_release_digests": digests, "community_operations": operations, "models": 0, "model_files": 0, "deployments": 0, "instances": 0, "image_versions": 0} {
		var n int64
		requireImport(t, r.db.DB().Table(table).Count(&n).Error)
		if n != want {
			t.Fatalf("%s count=%d, want %d", table, n, want)
		}
	}
}

// Exercise the same signed submission both on first install and on upgrade.
func (r *importRig) concurrentImport(t *testing.T, raw, meta []byte, key, tag, releaseID string) dto.CommunityImportResult {
	t.Helper()
	const clients = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make([]*httptest.ResponseRecorder, clients)
	for i := range results {
		req := r.request(t, raw, meta, key, tag)
		wg.Go(func() { <-start; results[i] = r.send(req) })
	}
	close(start)
	wg.Wait()
	first := importResponse(t, results[0])
	for _, rec := range results {
		if got := importResponse(t, rec); got != first || got.Reused || got.Next != "copies" || got.ReleaseID != releaseID {
			t.Fatal("retry changed result")
		}
	}
	return first
}

func TestCommunityImportConcurrentRetryAndRepack(t *testing.T) {
	r := newImportRig(t)
	raw := importFixture(t, "signed/P1-R12.gpuworks-catalog.tar.gz")
	p, tag := r.preview(t, raw)
	if tag != "" || p.ExpectedLocalReleaseID != nil {
		t.Fatal("unexpected initial copy")
	}
	meta := confirmData(t, p, "import_only")
	first := r.concurrentImport(t, raw, meta, "first", tag, p.ReleaseID)
	r.counts(t, 1, 1, 1)
	expectImport(t, r.send(r.request(t, raw, meta, "other", tag)), 409, messages.ErrorCommunityConsumed)
	expectImport(t, r.send(r.request(t, raw, confirmData(t, p, "configure"), "first", tag)), 409, messages.ErrorCommunityIdempotency)
	repacked := slices.Clone(raw)
	repacked[4] ^= 1
	expectImport(t, r.send(r.request(t, repacked, meta, "first", tag)), 409, messages.ErrorCommunityIdempotency)
	next, etag := r.preview(t, raw)
	again := confirmData(t, next, "import_only")
	if etag != `"1"` || next.ExpectedLocalReleaseID == nil || *next.ExpectedLocalReleaseID != p.ReleaseID {
		t.Fatal("wrong copy head")
	}
	expectImport(t, r.send(r.request(t, repacked, again, "new", etag)), 403, messages.ErrorCommunityPreview)
	for _, bad := range []string{"", "*", "1", `W/"1"`, `"2"`} {
		expectImport(t, r.send(r.request(t, raw, again, "new", bad)), 412, messages.ErrorCommunityRevision)
	}
	r.start(t)
	expectImport(t, r.send(r.request(t, raw, again, "new", etag)), 403, messages.ErrorCommunityPreview)
	if got := importResponse(t, r.send(r.request(t, raw, meta, "first", tag))); got != first {
		t.Fatal("restart lost original result")
	}
	review, etag := r.preview(t, repacked)
	result := importResponse(t, r.send(r.request(t, repacked, confirmData(t, review, "import_only"), "new", etag)))
	if !result.Reused || result.CopyID != first.CopyID {
		t.Fatal("repack replaced existing release")
	}
	r.counts(t, 1, 1, 2)
	row, err := r.db.CommunityArtifact(t.Context(), p.Hub, p.PlanID, p.ReleaseID)
	requireImport(t, err)
	if row == nil || row.ReceivedFileSHA != p.FileSHA || row.ManifestSHA != p.ManifestSHA || row.PackageDigest == "" {
		t.Fatal("missing retained package")
	}
	original, err := r.files.ReadReceived(row.ReceivedFileSHA, dto.CommunityMaxArtifactBytes)
	requireImport(t, err)
	if !bytes.Equal(raw, original) {
		t.Fatal("stored bytes changed")
	}
	asset, err := r.files.ReadAsset(row.PackageDigest, p.ModelKey, "assets/sampling.json")
	requireImport(t, err)
	if len(asset) != 44 {
		t.Fatal("missing attachment")
	}
	if _, err = r.files.ReadReceived(review.FileSHA, dto.CommunityMaxArtifactBytes); !os.IsNotExist(err) {
		t.Fatal("repacked file leaked")
	}
	t.Log("8 concurrent confirmations, one stored release, 44-byte attachment, restart and reuse verified")
}
