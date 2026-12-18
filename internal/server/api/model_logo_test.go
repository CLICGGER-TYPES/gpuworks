package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestModelLogoCacheAndEndpoint(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "api_model_logo_test"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	logoServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png; charset=binary")
		_, _ = w.Write([]byte("png-bytes"))
	}))
	defer logoServer.Close()
	logoDir := t.TempDir()
	h := &apiHandlers{d: Deps{Outside: OutsideSources{AllowPrivateHosts: []string{"127.0.0.1"}}, Store: st, ModelLogos: ModelLogoHooks{Dir: logoDir}}}
	name := h.cacheModelLogo(context.Background(), logoServer.URL+"/avatar.png")
	if name == "" {
		t.Fatal("cacheModelLogo returned an empty path")
	}
	if _, err := os.Stat(filepath.Join(logoDir, name)); err != nil {
		t.Fatal(err)
	}
	model, err := st.UpsertModel(&store.Model{Source: "modelscope", SourceID: "Qwen/Qwen3", Revision: "main", Name: "Qwen3", LogoPath: name})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/models/logo", nil)
	req = req.WithContext(chiRouteContext(req.Context(), map[string]string{"id": fmt.Sprint(model.ID)}))
	rec := httptest.NewRecorder()
	h.getModelLogo(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || rec.Body.String() != "png-bytes" {
		t.Fatalf("status=%d content-type=%q body=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	if model.ID == 0 || strings.Contains(name, "/") {
		t.Fatalf("unexpected cached logo name=%q model=%+v", name, model)
	}
}

func TestModelLogoCacheSniffsModelScopeOctetStream(t *testing.T) {
	logoServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x00"))
	}))
	defer logoServer.Close()
	logoDir := t.TempDir()
	h := &apiHandlers{d: Deps{Outside: OutsideSources{AllowPrivateHosts: []string{"127.0.0.1"}}, ModelLogos: ModelLogoHooks{Dir: logoDir}}}
	name := h.cacheModelLogo(context.Background(), logoServer.URL+"/avatar.png")
	if name == "" || filepath.Ext(name) != ".png" {
		t.Fatalf("cacheModelLogo = %q", name)
	}
}

func TestRefreshModelMetadataUpdatesLogoAndMetadata(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "api_model_logo_refresh_test"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	logoServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("fresh-logo"))
	}))
	defer logoServer.Close()
	proxy := newTunnelingProxy(t, logoServer.URL, nil)
	defer proxy.Close()
	useManagementProxy(t, st, proxy.URL)

	logoDir := t.TempDir()
	h := &apiHandlers{d: Deps{Outside: OutsideSources{AllowPrivateHosts: []string{"127.0.0.1"}}, Store: st, ModelLogos: ModelLogoHooks{Dir: logoDir}, FetchModelMeta: func(context.Context, string, string, string, string, []string) (*modelmeta.Meta, error) {
		return &modelmeta.Meta{README: "# refreshed", Precision: "bfloat16", LogoURL: viaProxy(logoServer.URL) + "/avatar"}, nil
	}}}
	model, err := st.UpsertModel(&store.Model{Source: "modelscope", SourceID: "Qwen/Qwen3", Revision: "main", Name: "Qwen3"})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/models/1/metadata/refresh", nil)
	req = req.WithContext(chiRouteContext(req.Context(), map[string]string{"id": fmt.Sprint(model.ID)}))
	rec := httptest.NewRecorder()
	h.refreshModelMetadata(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	updated, err := st.GetModel(model.ID)
	if err != nil || updated.README != "# refreshed" || updated.Precision != "bfloat16" || updated.LogoPath == "" {
		t.Fatalf("updated model=%+v err=%v", updated, err)
	}
	if body, err := os.ReadFile(filepath.Join(logoDir, updated.LogoPath)); err != nil || string(body) != "fresh-logo" {
		t.Fatalf("cached logo=%q err=%v", body, err)
	}
}

func TestModelLogoEndpointRejectsPathTraversal(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "api_model_logo_traversal_test"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	model, err := st.UpsertModel(&store.Model{Source: "local", SourceID: "bad", Revision: "local", Name: "bad", LogoPath: "../secret"})
	if err != nil {
		t.Fatal(err)
	}
	h := &apiHandlers{d: Deps{Outside: OutsideSources{AllowPrivateHosts: []string{"127.0.0.1"}}, Store: st, ModelLogos: ModelLogoHooks{Dir: t.TempDir()}}}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/models/logo", nil)
	req = req.WithContext(chiRouteContext(req.Context(), map[string]string{"id": fmt.Sprint(model.ID)}))
	rec := httptest.NewRecorder()
	h.getModelLogo(rec, req)
	if rec.Code != http.StatusNotFound || model.ID == 0 {
		t.Fatalf("status=%d", rec.Code)
	}
}

// A logo path, once a model references it, never gets other bytes: the name is
// the content's digest, so a source that now serves a different image yields a
// new file and leaves the referenced one alone. Every member treats a
// referenced path as immutable published material (ADR 0095).
func TestModelLogoCacheNamesBytesByContent(t *testing.T) {
	served := "first avatar"
	logoServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte(served))
	}))
	defer logoServer.Close()
	logoDir := t.TempDir()
	h := &apiHandlers{d: Deps{Outside: OutsideSources{AllowPrivateHosts: []string{"127.0.0.1"}}, ModelLogos: ModelLogoHooks{Dir: logoDir}}}
	digest := func(body string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(body))) }
	first := h.cacheModelLogo(context.Background(), logoServer.URL+"/avatar")
	if first != digest("first avatar")+".jpg" {
		t.Fatalf("fetched logo name = %q, want the content digest", first)
	}
	served = "changed avatar"
	second := h.cacheModelLogo(context.Background(), logoServer.URL+"/avatar")
	if second != digest("changed avatar")+".jpg" {
		t.Fatalf("refetched logo name = %q, want the new content digest", second)
	}
	if got, err := os.ReadFile(filepath.Join(logoDir, first)); err != nil || string(got) != "first avatar" {
		t.Fatalf("referenced logo bytes changed: %q %v", got, err)
	}
	before, err := os.Lstat(filepath.Join(logoDir, second))
	if err != nil {
		t.Fatal(err)
	}
	if again := h.cacheModelLogo(context.Background(), logoServer.URL+"/avatar"); again != second {
		t.Fatalf("same bytes got another name: %q", again)
	}
	after, err := os.Lstat(filepath.Join(logoDir, second))
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("same bytes replaced the published file: %v", err)
	}
	png := "\x89PNG\r\n\x1a\n\x00\x00\x00\x00"
	uploaded := h.cacheUploadedModelLogo(context.Background(), "data:image/png;base64,"+base64.StdEncoding.EncodeToString([]byte(png)))
	if uploaded != digest(png)+".png" {
		t.Fatalf("uploaded logo name = %q", uploaded)
	}
	entries, err := os.ReadDir(logoDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if want := []string{first, second, uploaded}; !slices.Equal(slices.Sorted(slices.Values(names)), slices.Sorted(slices.Values(want))) {
		t.Fatalf("logo directory = %q, want only %q (no temporary files)", names, want)
	}
}

// A file already at a content-addressed name with other bytes is not the
// logo; it is replaced as a whole, never appended to or trusted.
func TestModelLogoCacheReplacesWrongBytesAtItsName(t *testing.T) {
	logoDir := t.TempDir()
	h := &apiHandlers{d: Deps{ModelLogos: ModelLogoHooks{Dir: logoDir}}}
	png := "\x89PNG\r\n\x1a\n\x00\x00\x00\x01"
	name := fmt.Sprintf("%x.png", sha256.Sum256([]byte(png)))
	if err := os.WriteFile(filepath.Join(logoDir, name), []byte("torn"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := h.cacheUploadedModelLogo(context.Background(), "data:image/png;base64,"+base64.StdEncoding.EncodeToString([]byte(png))); got != name {
		t.Fatalf("uploaded logo name = %q", got)
	}
	if got, err := os.ReadFile(filepath.Join(logoDir, name)); err != nil || string(got) != png {
		t.Fatalf("logo bytes = %q %v", got, err)
	}
}

// A writer that crashed between creating its temporary file and removing it
// leaves a .logo-* file behind. Startup removes such files and nothing else.
func TestRemoveStrayModelLogoTemporariesKeepsLogos(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{".logo-123456": "torn", "logo.png": "logo", ".logo-keep.png": "a name a writer never makes"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, ".logo-789"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := RemoveStrayModelLogoTemporaries(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, ".logo-123456")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stray temporary logo file survived: %v", err)
	}
	for _, kept := range []string{"logo.png", ".logo-keep.png", ".logo-789"} {
		if _, err := os.Lstat(filepath.Join(dir, kept)); err != nil {
			t.Fatalf("%s was removed: %v", kept, err)
		}
	}
	if err := RemoveStrayModelLogoTemporaries(filepath.Join(dir, "absent")); err != nil {
		t.Fatalf("a missing logo directory failed the cleanup: %v", err)
	}
}

// GWKS-1173, ADR 0148 decision 4: model logo writers (remote metadata fetch
// and browser data-URL upload) register the file through ModelLogos.Keep before
// committing Model.LogoPath. A failing Keep leaves Model.LogoPath uncommitted,
// and a succeeding Keep preserves the plain filename reference format.
func TestModelLogoKeepRunsBeforeCommitAndFailureSkipsReference(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "api_model_logo_keep_test"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	logoBody := []byte("\x89PNG\r\n\x1a\nkept-logo-bytes")
	logoDigest := fmt.Sprintf("%x", sha256.Sum256(logoBody))
	logoServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(logoBody)
	}))
	defer logoServer.Close()
	proxy := newTunnelingProxy(t, logoServer.URL, nil)
	defer proxy.Close()
	useManagementProxy(t, st, proxy.URL)

	t.Run("remote metadata refresh", func(t *testing.T) {
		logoDir := t.TempDir()
		model, err := st.UpsertModel(&store.Model{Source: "modelscope", SourceID: "acme/logo-remote", Revision: "main", Name: "logo-remote"})
		if err != nil {
			t.Fatal(err)
		}
		var keepErr error
		var kept []string
		h := &apiHandlers{d: Deps{
			Outside: OutsideSources{AllowPrivateHosts: []string{"127.0.0.1"}},
			Store:   st,
			ModelLogos: ModelLogoHooks{
				Dir: logoDir,
				Keep: func(_ context.Context, digest, path string, size int64) error {
					// Must run before LogoPath is committed to the DB.
					cur, err := st.GetModel(model.ID)
					if err != nil {
						t.Fatalf("get model during Keep: %v", err)
					}
					if cur.LogoPath != "" {
						t.Fatalf("LogoPath already committed before Keep: %q", cur.LogoPath)
					}
					if digest != logoDigest || size != int64(len(logoBody)) || filepath.Base(path) != logoDigest+".png" {
						t.Fatalf("Keep args = (%q, %q, %d)", digest, path, size)
					}
					if _, err := os.Stat(path); err != nil {
						t.Fatalf("Keep path missing: %v", err)
					}
					kept = append(kept, digest)
					return keepErr
				},
			},
			FetchModelMeta: func(context.Context, string, string, string, string, []string) (*modelmeta.Meta, error) {
				return &modelmeta.Meta{README: "# refreshed", LogoURL: viaProxy(logoServer.URL) + "/avatar.png"}, nil
			},
		}}

		// Failing Keep must not commit LogoPath.
		keepErr = errors.New("canonical copy write failed")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/models/refresh", nil)
		req = req.WithContext(chiRouteContext(req.Context(), map[string]string{"id": fmt.Sprint(model.ID)}))
		rec := httptest.NewRecorder()
		h.refreshModelMetadata(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		afterFail, err := st.GetModel(model.ID)
		if err != nil || afterFail.LogoPath != "" {
			t.Fatalf("failing Keep committed LogoPath=%q err=%v", afterFail.LogoPath, err)
		}

		// Succeeding Keep commits the plain filename reference.
		keepErr = nil
		req = httptest.NewRequest(http.MethodPost, "/api/v1/models/refresh", nil)
		req = req.WithContext(chiRouteContext(req.Context(), map[string]string{"id": fmt.Sprint(model.ID)}))
		rec = httptest.NewRecorder()
		h.refreshModelMetadata(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		afterOK, err := st.GetModel(model.ID)
		if err != nil || afterOK.LogoPath != logoDigest+".png" {
			t.Fatalf("succeeding Keep committed LogoPath=%q err=%v, want %q", afterOK.LogoPath, err, logoDigest+".png")
		}
		if len(kept) != 2 {
			t.Fatalf("Keep calls = %d, want 2", len(kept))
		}
	})

	t.Run("browser uploaded data URL", func(t *testing.T) {
		logoDir := t.TempDir()
		model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "acme/logo-upload", Revision: "main", Name: "logo-upload"})
		if err != nil {
			t.Fatal(err)
		}
		var keepErr error
		var keepCalls int
		h := &apiHandlers{d: Deps{
			Store: st,
			ModelLogos: ModelLogoHooks{
				Dir: logoDir,
				Keep: func(_ context.Context, digest, path string, size int64) error {
					cur, err := st.GetModel(model.ID)
					if err != nil {
						t.Fatalf("get model during Keep: %v", err)
					}
					if cur.LogoPath != "" {
						t.Fatalf("LogoPath already committed before Keep: %q", cur.LogoPath)
					}
					if digest != logoDigest || size != int64(len(logoBody)) || filepath.Base(path) != logoDigest+".png" {
						t.Fatalf("Keep args = (%q, %q, %d)", digest, path, size)
					}
					keepCalls++
					return keepErr
				},
			},
		}}
		dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(logoBody)
		bodyJSON := fmt.Sprintf(`{"browser_metadata":true,"readme":"# browser","logo_data":%q}`, dataURL)

		keepErr = errors.New("replica index write failed")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/models/refresh", strings.NewReader(bodyJSON))
		req = req.WithContext(chiRouteContext(req.Context(), map[string]string{"id": fmt.Sprint(model.ID)}))
		rec := httptest.NewRecorder()
		h.refreshModelMetadata(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		afterFail, err := st.GetModel(model.ID)
		if err != nil || afterFail.LogoPath != "" {
			t.Fatalf("failing Keep committed LogoPath=%q err=%v", afterFail.LogoPath, err)
		}

		keepErr = nil
		req = httptest.NewRequest(http.MethodPost, "/api/v1/models/refresh", strings.NewReader(bodyJSON))
		req = req.WithContext(chiRouteContext(req.Context(), map[string]string{"id": fmt.Sprint(model.ID)}))
		rec = httptest.NewRecorder()
		h.refreshModelMetadata(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		afterOK, err := st.GetModel(model.ID)
		if err != nil || afterOK.LogoPath != logoDigest+".png" {
			t.Fatalf("succeeding Keep committed LogoPath=%q err=%v, want %q", afterOK.LogoPath, err, logoDigest+".png")
		}
		if keepCalls != 2 {
			t.Fatalf("Keep calls = %d, want 2", keepCalls)
		}
	})
}
