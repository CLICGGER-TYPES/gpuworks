package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestOfficialCatalogUploadAnswers(t *testing.T) {
	f := newFullTemplateFixture(t)
	stray := strayPackage(t, f)
	ask := func(body string, want libraryAnswer) {
		t.Helper()
		wantLibraryAnswer(t, askLibrary(t, f.handler.uploadOfficialInferenceCatalog, http.MethodPost, "/o", body), want)
	}
	unreadable := func(text string) libraryAnswer {
		return refusedWith(400, "OFFICIAL_CATALOG_NEEDS_NEWER_SERVER", "this inference template catalog requires the latest server: "+text, map[string]any{"error": text})
	}

	// What cannot be read at all is refused without waiting for the lock.
	f.handler.catalogWrite.Lock()
	f.handler.d.CatalogPackages = nil
	for _, body := range []string{"", "\x1f", "models: []\n"} {
		ask(body, refusedWith(400, "OFFICIAL_CATALOG_PACKAGE_REQUIRED", "an official inference template catalog must be a .tar.gz catalog package", nil))
	}
	ask("\x1f\x8b", unreadable("catalog package storage is unavailable"))
	f.handler.d.CatalogPackages = f.packages
	ask("\x1f\x8bnot a gzip stream", unreadable("open inference catalog package gzip: gzip: invalid header"))
	f.handler.catalogWrite.Unlock()

	// A package that reads but is not written is the server's failure, and is
	// taken back.
	archive, digest := portableTemplate(t, "acme/official")
	execCatalogSQL(t, f, blockSpecInserts)
	rec := askLibrary(t, f.handler.uploadOfficialInferenceCatalog, http.MethodPost, "/o", archive)
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), `"code":"`+messages.GenericErrorCode(500)+`"`) || !strings.Contains(rec.Body.String(), "spec insert blocked") {
		t.Fatalf("failed write: %d %s", rec.Code, rec.Body)
	}
	wantStored(t, f, digest, false)
	wantStored(t, f, stray, true)
	wantNoTemplate(t, f, "acme/official")
	execCatalogSQL(t, f, "DROP TRIGGER block_spec")

	ask(archive, libraryAnswer{200, map[string]any{"models": 1, "package_digest": digest, "version": "2026-09-02." + digest[:8]}})
	wantStored(t, f, digest, true)
	wantStored(t, f, stray, false)
	// Its models and specs are upstream's, whatever source the package states.
	row, err := f.database.InferenceModelByModelID("acme/official")
	if err != nil {
		t.Fatal(err)
	}
	if row.Source != "upstream" || row.PackageDigest != digest || len(row.Specs) != 1 || row.Specs[0].Source != "upstream" || row.Specs[0].PackageDigest != digest {
		t.Fatalf("stored %+v", row)
	}
	if user, err := f.database.InferenceModelByModelID(fullTemplateID); err != nil || user.Source != "user" || len(user.Specs) != 3 {
		t.Fatalf("the user's template changed: %+v %v", user, err)
	}
}

func TestOnlineTemplateImportAnswers(t *testing.T) {
	f := newFullTemplateFixture(t)
	const id = "acme/online"
	archive, digest := portableTemplate(t, id)
	source := newTestChannel(t)
	source.publishTemplateCatalog([]byte(archive), digest, inferencecatalog.PackageSchemaVersion)
	f.handler.d.Outside = source.sources()
	router := chi.NewRouter()
	f.handler.onlineTemplateRoutes(router)
	ask := func(overwrite bool) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"model_id":%q,"spec_name":"default","package_digest":%q,"overwrite":%t}`, id, digest, overwrite)
		return askLibrary(t, router.ServeHTTP, http.MethodPost, "/inference-templates/channels/nightly", body)
	}

	// The user's own spec of that name is not the channel's.
	wantLibraryAnswer(t, askLibrary(t, f.handler.importInferenceTemplates, http.MethodPost, "/i", archive),
		libraryAnswer{200, map[string]any{"models": 1, "package_digest": digest}})
	wantLibraryAnswer(t, ask(false), refusedWith(409, "ONLINE_TEMPLATE_CONFLICT", "a user spec with this name already exists", nil))
	row, err := f.database.InferenceModelByModelID(id)
	if err != nil || len(row.Specs) != 1 || row.Specs[0].CatalogChannel != "" {
		t.Fatalf("a refused import wrote %+v: %v", row, err)
	}
	wantStored(t, f, digest, true)

	version := "2026-09-02." + digest[:8]
	rec := ask(true)
	want := fmt.Sprintf(`{"channel":"nightly","template_id":%d,"spec_name":"default","version":%q}`, row.ID, version)
	if rec.Code != 200 || rec.Body.String() != want+"\n" {
		t.Fatalf("answered %d %s, want %s", rec.Code, rec.Body, want)
	}
	row, err = f.database.InferenceModelByModelID(id)
	if err != nil || len(row.Specs) != 1 || row.Specs[0].Source != "user" || row.Specs[0].CatalogChannel != "nightly" || row.Specs[0].CatalogVersion != version || row.Specs[0].PackageDigest != digest {
		t.Fatalf("stored %+v: %v", row, err)
	}
}
