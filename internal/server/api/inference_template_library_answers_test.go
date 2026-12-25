package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// libraryAnswer is what a route of the template library answers to one
// request: its status and, for a refusal, the whole body.
type libraryAnswer struct {
	status int
	body   map[string]any
}

func refusedWith(status int, code, text string, params map[string]any) libraryAnswer {
	body := map[string]any{"code": code, "error": text}
	if params != nil {
		body["params"] = params
	}
	return libraryAnswer{status: status, body: body}
}

func askLibrary(t *testing.T, route http.HandlerFunc, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	route(recorder, httptest.NewRequest(method, target, strings.NewReader(body)))
	return recorder
}

func wantLibraryAnswer(t *testing.T, got *httptest.ResponseRecorder, want libraryAnswer) {
	t.Helper()
	encoded, err := json.Marshal(want.body)
	if err != nil {
		t.Fatal(err)
	}
	if got.Code != want.status || strings.TrimSpace(got.Body.String()) != string(encoded) {
		t.Fatalf("answered %d %s, want %d %s", got.Code, got.Body.String(), want.status, encoded)
	}
}

// strayPackage stores a package no row refers to: what the library's next
// successful write prunes.
func strayPackage(t *testing.T, f yamlFixture) string {
	t.Helper()
	const id = "acme/stray"
	tree, err := inferencecatalog.BuildPackageFS("2026-09-01T00:00:00Z", inferencecatalog.FlatCatalog{Models: []inferencecatalog.InferenceModel{{
		ModelID: id, Source: "user", Specs: []inferencecatalog.InferenceSpec{{
			Name: "default", Engine: "vllm", Image: "example/vllm:test",
			Weights: inferencecatalog.Weights{Quantization: "bf16", Sources: []inferencecatalog.WeightSource{{Provider: "huggingface", RepoID: id}}},
			GPUs:    inferencecatalog.GPUSelector{Vendor: "nvidia"},
		}},
	}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	digest, created, err := f.packages.Put(tree)
	if err != nil || !created {
		t.Fatalf("stray package: created=%t err=%v", created, err)
	}
	return digest
}

func wantStored(t *testing.T, f yamlFixture, digest string, stored bool) {
	t.Helper()
	if _, err := f.packages.Load(digest); (err == nil) != stored {
		t.Fatalf("package %s: stored=%t, want %t (%v)", digest, err == nil, stored, err)
	}
}

func hideInferenceModels(t *testing.T, f yamlFixture) {
	t.Helper()
	if err := f.database.DB().Migrator().RenameTable(&store.InferenceModel{}, "unavailable_models"); err != nil {
		t.Fatal(err)
	}
}

func TestTemplateDeleteAnswersEachRefusalWhole(t *testing.T) {
	f := newFullTemplateFixture(t)
	stray := strayPackage(t, f)
	notFound := messages.GenericErrorCode(http.StatusNotFound)
	templateRequired := refusedWith(400, "INFERENCE_TEMPLATE_MODEL_REQUIRED", "model_id is required", nil)
	specRequired := refusedWith(400, "INFERENCE_SPEC_TARGET_REQUIRED", "model_id and spec are required", nil)

	// A request that names nothing is refused without waiting for the lock.
	f.handler.catalogWrite.Lock()
	for _, target := range []string{"/t", "/t?model_id=%20"} {
		wantLibraryAnswer(t, askLibrary(t, f.handler.deleteInferenceTemplate, http.MethodDelete, target, ""), templateRequired)
	}
	for _, target := range []string{"/s", "/s?model_id=acme/full", "/s?model_id=acme/full&spec=%20", "/s?model_id=%20&spec=scripted"} {
		wantLibraryAnswer(t, askLibrary(t, f.handler.deleteInferenceTemplateSpec, http.MethodDelete, target, ""), specRequired)
	}
	f.handler.catalogWrite.Unlock()

	for _, tc := range []struct {
		name  string
		route http.HandlerFunc
		query string
		want  libraryAnswer
	}{
		{"no such template", f.handler.deleteInferenceTemplate, "?model_id=acme/none", refusedWith(404, notFound, store.ErrNotFound.Error(), nil)},
		{"no such template of the spec", f.handler.deleteInferenceTemplateSpec, "?model_id=acme/none&spec=scripted", refusedWith(404, notFound, store.ErrNotFound.Error(), nil)},
		{"no such spec", f.handler.deleteInferenceTemplateSpec, "?model_id=acme/full&spec=none", refusedWith(404, notFound, store.ErrInferenceSpecNotFound.Error(), nil)},
		{"mounted by another template", f.handler.deleteInferenceTemplate, "?model_id=" + fullDraftID, refusedWith(409, "INFERENCE_TEMPLATE_COMPONENT_REFERENCE",
			store.ErrInferenceModelReferenced.Error()+": acme/full spec optimized-h100 mounts "+fullDraftID, map[string]any{"owner": "acme/full", "spec": "optimized-h100"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantLibraryAnswer(t, askLibrary(t, tc.route, http.MethodDelete, "/t"+tc.query, ""), tc.want)
			wantStored(t, f, stray, true)
		})
	}

	hideInferenceModels(t, f)
	for _, ask := range []*httptest.ResponseRecorder{
		askLibrary(t, f.handler.deleteInferenceTemplate, http.MethodDelete, "/t?model_id=acme/full", ""),
		askLibrary(t, f.handler.deleteInferenceTemplateSpec, http.MethodDelete, "/s?model_id=acme/full&spec=scripted", ""),
	} {
		if ask.Code != 500 || !strings.Contains(ask.Body.String(), messages.GenericErrorCode(500)) || !strings.Contains(ask.Body.String(), "no such table") {
			t.Fatalf("unreadable catalog: %d %s", ask.Code, ask.Body)
		}
	}
	wantStored(t, f, stray, true)
}

// Deleting prunes what nothing refers to any more, and answers the same when
// that cleanup fails.
func TestTemplateDeletePrunesAfterTheWrite(t *testing.T) {
	f := newFullTemplateFixture(t)
	row, err := f.database.InferenceModelByModelID(fullTemplateID)
	if err != nil {
		t.Fatal(err)
	}
	stray := strayPackage(t, f)
	if err := f.database.DB().Exec(`CREATE TRIGGER reject_gc BEFORE UPDATE ON catalog_gc_barriers BEGIN SELECT RAISE(ABORT, 'barrier unavailable'); END`).Error; err != nil {
		t.Fatal(err)
	}
	specDeleted := libraryAnswer{200, map[string]any{"deleted": true, "model_deleted": false}}
	wantLibraryAnswer(t, askLibrary(t, f.handler.deleteInferenceTemplateSpec, http.MethodDelete, "/s?model_id=%20acme/full%20&spec=%20scripted%20", ""), specDeleted)
	wantStored(t, f, stray, true)
	if err := f.database.DB().Exec("DROP TRIGGER reject_gc").Error; err != nil {
		t.Fatal(err)
	}
	wantLibraryAnswer(t, askLibrary(t, f.handler.deleteInferenceTemplateSpec, http.MethodDelete, "/s?model_id=acme/full&spec=own-interface", ""), specDeleted)
	wantStored(t, f, stray, false)
	wantStored(t, f, row.PackageDigest, true)
	wantLibraryAnswer(t, askLibrary(t, f.handler.deleteInferenceTemplate, http.MethodDelete, "/t?model_id=%20acme/full%20", ""),
		libraryAnswer{200, map[string]any{"deleted": true, "model_deleted": true}})
}

// Exporting and cloning choose specs by the same rule, once the template is
// found and before anything else about the request is judged.
func TestTemplateSpecSelectionAnswers(t *testing.T) {
	f := newFullTemplateFixture(t)
	shared := func() []store.InferenceModel {
		return []store.InferenceModel{flatAPIFixture("acme/shared", "general")}
	}
	if err := f.database.ReconcileInferenceCatalog(shared()); err != nil {
		t.Fatal(err)
	}
	if err := f.database.ImportUserInferenceCatalog(shared(), false); err != nil {
		t.Fatal(err)
	}
	const code = "TEMPLATE_EXPORT_SELECTION_REQUIRED"
	notFound := messages.GenericErrorCode(http.StatusNotFound)
	together := refusedWith(400, code, "choose a spec and its source together", nil)
	noSpec := refusedWith(404, notFound, store.ErrInferenceSpecNotFound.Error(), nil)
	for _, tc := range []struct {
		name, model, source, spec string
		want                      libraryAnswer
	}{
		{"a missing template is told first", "acme/none", "elsewhere", "", refusedWith(404, notFound, store.ErrNotFound.Error(), nil)},
		{"a source alone", "acme/full", "user", "", together},
		{"a name alone", "acme/full", "", "scripted", together},
		{"an unknown source", "acme/full", "elsewhere", "scripted", together},
		{"no such spec", "acme/full", "user", "none", noSpec},
		{"the other source's spec", "acme/full", "upstream", "scripted", noSpec},
		{"two specs of one name", "acme/shared", "", "", refusedWith(409, code, "select one spec when built-in and user specs share a name", nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exported := askLibrary(t, f.handler.exportTemplate, http.MethodGet, "/e?model_id="+tc.model+"&spec_source="+tc.source+"&spec_name="+tc.spec, "")
			wantLibraryAnswer(t, exported, tc.want)
			if exported.Header().Get("Content-Disposition") != "" {
				t.Fatal("a refused export names a file")
			}
			clone, err := json.Marshal(map[string]string{"source_model_id": tc.model, "spec_source": tc.source, "spec_name": tc.spec, "model_id": "not a model id"})
			if err != nil {
				t.Fatal(err)
			}
			wantLibraryAnswer(t, askLibrary(t, f.handler.cloneInferenceTemplate, http.MethodPost, "/c", string(clone)), tc.want)
		})
	}
}

func TestTemplateExportAnswers(t *testing.T) {
	f := newFullTemplateFixture(t)
	stray := strayPackage(t, f)
	f.handler.catalogWrite.Lock()
	for _, target := range []string{"/e", "/e?model_id=%20&spec_source=user"} {
		wantLibraryAnswer(t, askLibrary(t, f.handler.exportTemplate, http.MethodGet, target, ""),
			refusedWith(400, "INFERENCE_TEMPLATE_MODEL_REQUIRED", "model_id is required", nil))
	}
	f.handler.catalogWrite.Unlock()

	for target, filename := range map[string]string{
		"/e?model_id=%20acme/full%20":                               "acme-full",
		"/e?model_id=acme/full&spec_source=user&spec_name=scripted": "acme-full-user-scripted",
		"/e?model_id=ACME/full&spec_source=user&spec_name=scripted": "ACME-full-user-scripted",
	} {
		rec := askLibrary(t, f.handler.exportTemplate, http.MethodGet, target, "")
		if rec.Code != 200 {
			t.Fatalf("export %s: %d %s", target, rec.Code, rec.Body)
		}
		for header, want := range map[string]string{
			"Content-Type":        "application/gzip",
			"Content-Disposition": "attachment; filename=" + filename + ".gpuworks-catalog.tar.gz",
			"Cache-Control":       "private, no-store",
			"Content-Length":      strconv.Itoa(rec.Body.Len()),
		} {
			if got := rec.Header().Get(header); got != want {
				t.Errorf("export %s: %s = %q, want %q", target, header, got, want)
			}
		}
	}
	wantStored(t, f, stray, true) // reading prunes nothing

	invalid := func(name, contains string) {
		t.Helper()
		rec := askLibrary(t, f.handler.exportTemplate, http.MethodGet, "/e?model_id=acme/full", "")
		var body struct {
			Code   string            `json:"code"`
			Error  string            `json:"error"`
			Params map[string]string `json:"params"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if rec.Code != 400 || body.Code != "CATALOG_INVALID" || len(body.Params) != 1 || body.Params["detail"] != body.Error || !strings.Contains(body.Error, contains) {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	// The archive is validated after its inputs are collected: here the
	// template it mounts is gone.
	db := f.database.DB()
	if err := db.Where("model_id = ?", fullDraftID).Delete(&store.InferenceModel{}).Error; err != nil {
		t.Fatal(err)
	}
	invalid("missing component", "missing original model "+fullDraftID)
	row, err := f.database.InferenceModelByModelID(fullTemplateID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.packages.Remove(row.PackageDigest); err != nil {
		t.Fatal(err)
	}
	invalid("missing file", "read source template acme/full documentation")

	hideInferenceModels(t, f)
	rec := askLibrary(t, f.handler.exportTemplate, http.MethodGet, "/e?model_id=acme/full", "")
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), messages.GenericErrorCode(500)) || !strings.Contains(rec.Body.String(), "no such table") {
		t.Fatalf("unreadable catalog: %d %s", rec.Code, rec.Body)
	}
}
