package api

import (
	"context"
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

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

const (
	logoMissing = `{"code":"NOT_FOUND","error":"not found"}`
	logoPNG     = "\x89PNG\r\n\x1a\n\x00\x00\x00\x02"
	logoLimit   = 2 << 20
)

func logoStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func logoModel(t *testing.T, st *store.Store, source, sourceID, logo string) *store.Model {
	t.Helper()
	model, err := st.UpsertModel(&store.Model{Source: source, SourceID: sourceID, Revision: "main", Name: sourceID, LogoPath: logo})
	if err != nil {
		t.Fatal(err)
	}
	return model
}

func logoFilesIn(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func wantLogoAnswer(t *testing.T, rec *httptest.ResponseRecorder, status int, answer string) {
	t.Helper()
	if rec.Code != status || strings.TrimSpace(rec.Body.String()) != answer {
		t.Fatalf("logo = %d %s, want %d %s", rec.Code, rec.Body, status, answer)
	}
}

// Whatever keeps a logo from being served is one 404, and only a file that is
// missing under a content-addressed name is asked for elsewhere.
func TestModelLogoAnswersNotFound(t *testing.T) {
	st := logoStore(t)
	digest := strings.Repeat("c", 64)
	dir := t.TempDir()
	write := func(name string, size int) string {
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	notDirectory := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDirectory, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		name, dir, logo string
		fetches         int
	}{
		{"the model has no logo", dir, "", 0},
		{"a name with a directory", dir, "sub/" + digest + ".png", 0},
		{"the directory itself", dir, ".", 0},
		{"the parent directory", dir, "..", 0},
		{"missing under a name without a digest", dir, "plain.png", 0},
		{"missing under an image type never written", dir, digest + ".svg", 0},
		{"a directory that cannot be opened", notDirectory, digest + ".png", 0},
		{"a fetch that leaves no file", dir, digest + ".png", 1},
		{"a file over the limit", dir, write("large.png", logoLimit+1), 0},
		{"a file of another type", dir, write("logo.svg", 4), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := logoModel(t, st, "modelscope", fmt.Sprintf("acme/missing-%d", i), tc.logo)
			fetches := 0
			h := &apiHandlers{d: Deps{Store: st, ModelLogos: ModelLogoHooks{Dir: tc.dir, Fetch: func(context.Context, string, string) error {
				fetches++
				return nil
			}}}}
			wantLogoAnswer(t, pdOpsRequest(h.getModelLogo, http.MethodGet, model.ID, ""), http.StatusNotFound, logoMissing)
			if fetches != tc.fetches {
				t.Fatalf("fetches = %d, want %d", fetches, tc.fetches)
			}
		})
	}
	t.Run("a missing file with nowhere to fetch it", func(t *testing.T) {
		model := logoModel(t, st, "modelscope", "acme/no-fetch", digest+".png")
		h := &apiHandlers{d: Deps{Store: st, ModelLogos: ModelLogoHooks{Dir: dir}}}
		wantLogoAnswer(t, pdOpsRequest(h.getModelLogo, http.MethodGet, model.ID, ""), http.StatusNotFound, logoMissing)
	})
	t.Run("no such model", func(t *testing.T) {
		h := &apiHandlers{d: Deps{Store: st, ModelLogos: ModelLogoHooks{Dir: dir}}}
		wantLogoAnswer(t, pdOpsRequest(h.getModelLogo, http.MethodGet, 9999, ""), http.StatusNotFound, logoMissing)
	})
}

// A server without a logo directory answers before it reads the model, and a
// model that cannot be read is answered as one that is not there.
func TestModelLogoAnswersWhenTheModelIsNotRead(t *testing.T) {
	st := logoStore(t)
	model := logoModel(t, st, "modelscope", "acme/unread", "logo.png")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "logo.png"), []byte(logoPNG), 0o600); err != nil {
		t.Fatal(err)
	}
	reads := 0
	const callback = "test:logo_model_reads"
	if err := st.DB().Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "models" {
			reads++
			_ = tx.AddError(errors.New("injected read failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DB().Callback().Query().Remove(callback) })
	for _, tc := range []struct {
		dir   string
		reads int
	}{{" ", 0}, {dir, 1}} {
		reads = 0
		h := &apiHandlers{d: Deps{Store: st, ModelLogos: ModelLogoHooks{Dir: tc.dir}}}
		wantLogoAnswer(t, pdOpsRequest(h.getModelLogo, http.MethodGet, model.ID, ""), http.StatusNotFound, logoMissing)
		if reads != tc.reads {
			t.Fatalf("directory %q: model reads = %d, want %d", tc.dir, reads, tc.reads)
		}
	}
}

// A fetch that fails with an error of its own is a server failure that names
// it, not a 404.
func TestModelLogoAnswersAFailedFetch(t *testing.T) {
	st := logoStore(t)
	digest := strings.Repeat("d", 64)
	model := logoModel(t, st, "modelscope", "acme/failed-fetch", digest+".webp")
	dir := t.TempDir()
	var asked []string
	h := &apiHandlers{d: Deps{Store: st, ModelLogos: ModelLogoHooks{Dir: dir, Fetch: func(_ context.Context, digest, path string) error {
		asked = append(asked, digest, path)
		return errors.New("peer read failed")
	}}}}
	wantLogoAnswer(t, pdOpsRequest(h.getModelLogo, http.MethodGet, model.ID, ""), http.StatusInternalServerError, `{"code":"INTERNAL_ERROR","error":"peer read failed"}`)
	if want := []string{digest, filepath.Join(dir, digest+".webp")}; !slices.Equal(asked, want) {
		t.Fatalf("fetched %q, want %q", asked, want)
	}
}

// The file's name decides the content type, and a file of the size limit is
// still served.
func TestModelLogoAnswersTheTypeOfItsName(t *testing.T) {
	st := logoStore(t)
	dir := t.TempDir()
	for i, tc := range []struct{ name, contentType string }{
		{"a.png", "image/png"}, {"b.jpg", "image/jpeg"}, {"c.webp", "image/webp"}, {"d.gif", "image/gif"}, {"E.PNG", "image/png"},
	} {
		body := strings.Repeat("x", logoLimit)
		if err := os.WriteFile(filepath.Join(dir, tc.name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		model := logoModel(t, st, "modelscope", fmt.Sprintf("acme/typed-%d", i), tc.name)
		h := &apiHandlers{d: Deps{Store: st, ModelLogos: ModelLogoHooks{Dir: dir}}}
		rec := pdOpsRequest(h.getModelLogo, http.MethodGet, model.ID, "")
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != tc.contentType || rec.Body.String() != body {
			t.Fatalf("%s = %d %q, %d bytes", tc.name, rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
		}
	}
}

// An upload that is no logo is left out: the refresh succeeds, the model
// keeps the logo it had, and nothing is written or indexed.
func TestRefreshModelMetadataTakesAnUploadedLogo(t *testing.T) {
	st := logoStore(t)
	encode := base64.StdEncoding.EncodeToString
	padded := func(size int) []byte {
		return append([]byte(logoPNG), make([]byte, size-len(logoPNG))...)
	}
	for i, tc := range []struct{ name, data, ext string }{
		{"png", "data:image/png;base64," + encode([]byte(logoPNG)), ".png"},
		{"jpeg", "data:image/jpeg;base64," + encode([]byte("\xff\xd8\xff\xe0jpeg")), ".jpg"},
		{"webp", "data:image/webp;base64," + encode([]byte("RIFF\x10\x00\x00\x00WEBPVP8 ")), ".webp"},
		{"gif", "data:image/gif;base64," + encode([]byte("GIF89a-logo")), ".gif"},
		{"the bytes decide, not the declared type", "data:text/plain;BASE64," + encode([]byte(logoPNG)), ".png"},
		{"at the limit", "data:image/png;base64," + encode(padded(logoLimit)), ".png"},
		{"over the limit", "data:image/png;base64," + encode(padded(logoLimit+1)), ""},
		{"far over the limit", "data:image/png;base64," + strings.Repeat("A", 3<<20+4), ""},
		{"no data URL", encode([]byte(logoPNG)), ""},
		{"not base64", "data:image/png," + logoMissing, ""},
		{"broken base64", "data:image/png;base64,%%%", ""},
		{"no bytes", "data:image/png;base64,", ""},
		{"another type", "data:image/png;base64," + encode([]byte("<svg></svg>")), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			model := logoModel(t, st, "huggingface", fmt.Sprintf("acme/upload-%d", i), "before.png")
			keeps := 0
			h := &apiHandlers{d: Deps{Store: st, ModelLogos: ModelLogoHooks{Dir: dir, Keep: func(context.Context, string, string, int64) error {
				keeps++
				return nil
			}}}}
			rec := pdOpsRequest(h.refreshModelMetadata, http.MethodPost, model.ID, fmt.Sprintf(`{"browser_metadata":true,"readme":"# browser","logo_data":%q}`, tc.data))
			if rec.Code != http.StatusOK {
				t.Fatalf("refresh = %d %s", rec.Code, rec.Body)
			}
			wantStoredLogo(t, st, model.ID, dir, tc.ext, keeps)
		})
	}
}

// wantStoredLogo checks a refresh of a model whose logo was before.png: with
// an extension, one readable file of that type is in dir, was indexed once
// and is the model's logo; without one, nothing changed.
func wantStoredLogo(t *testing.T, st *store.Store, id uint, dir, ext string, keeps int) {
	t.Helper()
	model, err := st.GetModel(id)
	if err != nil {
		t.Fatal(err)
	}
	files := logoFilesIn(t, dir)
	if ext == "" {
		if model.LogoPath != "before.png" || len(files) != 0 || keeps != 0 {
			t.Fatalf("a refused logo left model logo %q, files %q, %d keeps", model.LogoPath, files, keeps)
		}
		return
	}
	if len(files) != 1 || model.LogoPath != files[0] || filepath.Ext(files[0]) != ext || keeps != 1 {
		t.Fatalf("model logo %q, files %q, %d keeps, want one %s", model.LogoPath, files, keeps, ext)
	}
	info, err := os.Stat(filepath.Join(dir, files[0]))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("logo mode = %v, want 0644", info.Mode().Perm())
	}
}

// A logo the source does not serve as an image within the limits is left out
// the same way. The type is the one the source declares, and is told from the
// bytes only when it declares none.
func TestRefreshModelMetadataFetchesTheSourceLogo(t *testing.T) {
	st := logoStore(t)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := func(contentType, body string) {
			w.Header()["Content-Type"] = nil
			if contentType != "" {
				w.Header().Set("Content-Type", contentType)
			}
			_, _ = w.Write([]byte(body))
		}
		var hops int
		if _, err := fmt.Sscanf(r.URL.Path, "/hops/%d", &hops); err == nil && hops > 0 {
			http.Redirect(w, r, fmt.Sprintf("/hops/%d", hops-1), http.StatusFound)
			return
		}
		switch r.URL.Path {
		case "/hops/0", "/png":
			answer("image/png", logoPNG)
		case "/parameters":
			answer("IMAGE/JPEG; charset=binary", "declared a jpeg")
		case "/undeclared":
			answer("", "GIF89a-logo")
		case "/below-limit":
			answer("image/png", strings.Repeat("x", logoLimit-1))
		case "/at-limit":
			answer("image/png", strings.Repeat("x", logoLimit))
		case "/svg":
			answer("image/svg+xml", logoPNG)
		case "/undeclared-text":
			answer("application/octet-stream", "plain text")
		case "/empty":
			answer("image/png", "")
		case "/ftp":
			http.Redirect(w, r, "ftp://"+r.Host+"/png", http.StatusFound)
		default:
			w.Header().Set("Content-Type", "image/png")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(logoPNG))
		}
	}))
	defer source.Close()
	for i, tc := range []struct{ name, url, ext string }{
		{"declared", source.URL + "/png", ".png"},
		{"spaces around the address", "  " + source.URL + "/png ", ".png"},
		{"declared with parameters", source.URL + "/parameters", ".jpg"},
		{"told from the bytes", source.URL + "/undeclared", ".gif"},
		{"below the limit", source.URL + "/below-limit", ".png"},
		{"nine redirects", source.URL + "/hops/9", ".png"},
		{"ten redirects", source.URL + "/hops/10", ""},
		{"a redirect to another scheme", source.URL + "/ftp", ""},
		{"at the limit", source.URL + "/at-limit", ""},
		{"another declared type", source.URL + "/svg", ""},
		{"no image", source.URL + "/undeclared-text", ""},
		{"no bytes", source.URL + "/empty", ""},
		{"an error status", source.URL + "/broken", ""},
		{"no address", "", ""},
		{"another scheme", "ftp://127.0.0.1/png", ""},
		{"no scheme", strings.TrimPrefix(source.URL, "http:") + "/png", ""},
		{"no host", "http:///png", ""},
		{"no URL", "http://%zz/png", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			model := logoModel(t, st, "modelscope", fmt.Sprintf("acme/source-%d", i), "before.png")
			keeps := 0
			h := &apiHandlers{d: Deps{
				Outside: OutsideSources{AllowPrivateHosts: []string{"127.0.0.1"}},
				Store:   st,
				ModelLogos: ModelLogoHooks{Dir: dir, Keep: func(context.Context, string, string, int64) error {
					keeps++
					return nil
				}},
				FetchModelMeta: func(context.Context, string, string, string, string, []string) (*modelmeta.Meta, error) {
					return &modelmeta.Meta{README: "# source", LogoURL: tc.url}, nil
				},
			}}
			rec := pdOpsRequest(h.refreshModelMetadata, http.MethodPost, model.ID, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("refresh = %d %s", rec.Code, rec.Body)
			}
			wantStoredLogo(t, st, model.ID, dir, tc.ext, keeps)
		})
	}
}

// Registering a model indexes its logo before the model exists. A logo that
// cannot be stored or indexed is left out, and the registration stands.
func TestCreateModelRegistersWithoutALogoItCannotKeep(t *testing.T) {
	data := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte(logoPNG))
	for _, tc := range []struct {
		name    string
		keepErr error
		missing bool // the logo directory does not exist
		keeps   int
		logo    bool
	}{
		{"kept", nil, false, 1, true},
		{"not indexed", errors.New("replica index write failed"), false, 1, false},
		{"not written", nil, true, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := logoStore(t)
			dir := t.TempDir()
			if tc.missing {
				dir = filepath.Join(dir, "absent")
			}
			keeps := 0
			h := &apiHandlers{d: Deps{Store: st, ModelLogos: ModelLogoHooks{Dir: dir, Keep: func(_ context.Context, _, path string, _ int64) error {
				keeps++
				if models, err := st.ListModels(); err != nil || len(models) != 0 {
					t.Errorf("models when the logo is indexed = %+v, %v", models, err)
				}
				if body, err := os.ReadFile(path); err != nil || string(body) != logoPNG {
					t.Errorf("logo when it is indexed = %q, %v", body, err)
				}
				return tc.keepErr
			}}}}
			body := fmt.Sprintf(`{"source":"huggingface","source_id":"acme/created","revision":"main","readme":"# browser","logo_data":%q,"browser_metadata":true}`, data)
			rec := httptest.NewRecorder()
			h.createModel(rec, httptest.NewRequest(http.MethodPost, "/api/v1/models", strings.NewReader(body)))
			if rec.Code != http.StatusCreated {
				t.Fatalf("create = %d %s", rec.Code, rec.Body)
			}
			models, err := st.ListModels()
			if err != nil || len(models) != 1 || (models[0].LogoPath != "") != tc.logo || keeps != tc.keeps {
				t.Fatalf("models = %+v, %v after %d keeps", models, err, keeps)
			}
		})
	}
}
