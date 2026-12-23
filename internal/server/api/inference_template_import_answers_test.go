package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	catalogFilesNeedPackage = "catalog assets and documentation require a .gpuworks-catalog.tar.gz package, or overwrite of an existing packaged model"
	blockSpecInserts        = "CREATE TRIGGER block_spec BEFORE INSERT ON inference_specs BEGIN SELECT RAISE(ABORT, 'spec insert blocked'); END"
)

// templateYAML is a document with one model of one spec; modelLines and
// specLines are added to them, indented and each ending in a newline.
func templateYAML(modelID, spec, modelLines, specLines string) string {
	return "models:\n- model_id: " + modelID + "\n" + modelLines + "  specs:\n  - name: " + spec + "\n    engine: vllm\n    image: vllm:test\n" +
		"    weights: {quantization: bf16, sources: [{huggingface: " + modelID + "}]}\n    gpus: {vendor: nvidia}\n" + specLines
}

// portableTemplate is the archive of a package with one model of one spec
// named default, published on 2026-09-02, and its digest.
func portableTemplate(t *testing.T, modelID string) (string, string) {
	t.Helper()
	tree, err := inferencecatalog.BuildPackageFS("2026-09-02T00:00:00Z", inferencecatalog.FlatCatalog{Models: []inferencecatalog.InferenceModel{{
		ModelID: modelID, Source: "user", Specs: []inferencecatalog.InferenceSpec{{
			Name: "default", Engine: "vllm", Image: "example/vllm:test",
			Weights: inferencecatalog.Weights{Quantization: "bf16", Sources: []inferencecatalog.WeightSource{{Provider: "huggingface", RepoID: modelID}}},
			GPUs:    inferencecatalog.GPUSelector{Vendor: "nvidia"},
		}},
	}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := inferencecatalog.PackageDigest(tree)
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := inferencecatalog.PackPackage(&archive, tree); err != nil {
		t.Fatal(err)
	}
	return archive.String(), digest
}

func invalidCatalog(text string) libraryAnswer {
	return refusedWith(400, "CATALOG_INVALID", text, map[string]any{"detail": text})
}

func uncoded(status int, text string) libraryAnswer {
	return refusedWith(status, messages.GenericErrorCode(status), text, nil)
}

func execCatalogSQL(t *testing.T, f yamlFixture, statement string) {
	t.Helper()
	if err := f.database.DB().Exec(statement).Error; err != nil {
		t.Fatal(err)
	}
}

func wantNoTemplate(t *testing.T, f yamlFixture, modelID string) {
	t.Helper()
	if _, err := f.database.InferenceModelByModelID(modelID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("template %s was written: %v", modelID, err)
	}
}

func TestTemplateImportAnswersEachRefusalWhole(t *testing.T) {
	f := newFullTemplateFixture(t)
	stray := strayPackage(t, f)
	asked := 0
	f.handler.d.FetchModelMeta = func(context.Context, string, string, string, string, []string) (*modelmeta.Meta, error) {
		asked++
		return &modelmeta.Meta{WeightBytes: 7}, nil
	}
	ask := func(query, body string, want libraryAnswer) {
		t.Helper()
		wantLibraryAnswer(t, askLibrary(t, f.handler.importInferenceTemplates, http.MethodPost, "/i"+query, body), want)
	}
	const readme = "  readme_en: README.en.md\n"

	// What the document itself is refused for does not wait for the lock.
	f.handler.catalogWrite.Lock()
	f.handler.d.CatalogPackages = nil
	ask("", "\x1f\x8b", invalidCatalog("catalog package storage is unavailable"))
	f.handler.d.CatalogPackages = f.packages
	ask("", "\x1f\x8bnot a gzip stream", invalidCatalog("open inference catalog package gzip: gzip: invalid header"))
	ask("", "models: []\n", invalidCatalog("inference catalog requires at least one model"))
	if asked != 0 {
		t.Fatalf("an unreadable document asked for %d sizes", asked)
	}
	// The sizes are looked up before the files are asked for.
	for i, query := range []string{"", "?overwrite=false", "?overwrite=perhaps"} {
		ask(query, templateYAML("acme/none", "default", readme, ""), refusedWith(400, "CATALOG_PACKAGE_REQUIRED_FOR_FILES", catalogFilesNeedPackage, nil))
		if asked != i+1 {
			t.Fatalf("asked for %d sizes, want %d", asked, i+1)
		}
	}
	f.handler.catalogWrite.Unlock()

	ask("?overwrite=true", templateYAML("acme/none", "default", readme, ""),
		uncoded(400, "model acme/none has local files but no existing packaged template: "+store.ErrNotFound.Error()))
	f.handler.d.CatalogPackages = nil
	ask("?overwrite=true", templateYAML("acme/none", "default", readme, ""),
		uncoded(400, "catalog package storage is required to edit template documentation or assets"))
	f.handler.d.CatalogPackages = f.packages
	ask("?overwrite=true", templateYAML(fullTemplateID, "fresh", "", "    assets: [{file: assets/new.py, sha256: "+strings.Repeat("a", 64)+", unpack_to: /opt/gpuworks/new.py}]\n"),
		uncoded(400, "model acme/full spec fresh asset assets/new.py is not present in an existing user package; import a .gpuworks-catalog.tar.gz package"))
	ask("", templateYAML(fullTemplateID, "scripted", "", ""),
		uncoded(409, store.ErrInferenceCatalogConflict.Error()+": acme/full/scripted"))

	// A failed write is answered 400 and takes back the package it stored.
	archive, digest := portableTemplate(t, "acme/new")
	execCatalogSQL(t, f, blockSpecInserts)
	for _, body := range []string{archive, templateYAML("acme/new", "default", "", "")} {
		rec := askLibrary(t, f.handler.importInferenceTemplates, http.MethodPost, "/i", body)
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), `"code":"`+messages.GenericErrorCode(400)+`"`) || !strings.Contains(rec.Body.String(), "spec insert blocked") {
			t.Fatalf("failed write: %d %s", rec.Code, rec.Body)
		}
	}
	wantStored(t, f, digest, false)
	wantNoTemplate(t, f, "acme/new")
	wantNoTemplate(t, f, "acme/none")
	wantStored(t, f, stray, true)

	execCatalogSQL(t, f, "DROP TRIGGER block_spec")
	ask("", archive, libraryAnswer{200, map[string]any{"models": 1, "package_digest": digest}})
	wantStored(t, f, digest, true)
	wantStored(t, f, stray, false)
}

// Only a spec that states no size is looked up, from its sources in their
// order until one gives a size; a rank-scoped source is asked for rank 0's.
func TestTemplateImportLooksUpMissingSizes(t *testing.T) {
	f := newFullTemplateFixture(t)
	var asked []string
	f.handler.d.FetchModelMeta = func(_ context.Context, source, repo, revision, subfolder string, _ []string) (*modelmeta.Meta, error) {
		asked = append(asked, strings.Join([]string{source, repo, revision, subfolder}, "|"))
		switch repo {
		case "acme/refused":
			return &modelmeta.Meta{WeightBytes: 5}, errors.New("refused")
		case "acme/silent":
			return nil, nil
		case "acme/empty":
			return &modelmeta.Meta{}, nil
		}
		return &modelmeta.Meta{WeightBytes: 12}, nil
	}
	spec := func(name, extra, sources string) string {
		return "  - name: " + name + "\n    engine: vllm\n    image: vllm:test\n" + extra +
			"    weights: {quantization: bf16, sources: [" + sources + "]}\n    gpus: {vendor: nvidia}\n"
	}
	document := "models:\n- model_id: acme/sizes\n  specs:\n" +
		spec("stated", "    weight_bytes: 9\n", "{huggingface: acme/stated}") +
		spec("asked", "", "{modelscope: acme/refused}, {huggingface: acme/silent}, {huggingface: acme/empty}, {modelscope: {repo_id: acme/found, revision: v1}}, {huggingface: acme/later}") +
		spec("ranks", "", `{huggingface: {repo_id: acme/ranks, subfolder: "rank${GPUWORKS_NODE_RANK}"}}`) +
		spec("unknown", "", "{huggingface: acme/refused}")
	wantLibraryAnswer(t, askLibrary(t, f.handler.importInferenceTemplates, http.MethodPost, "/i", document),
		libraryAnswer{200, map[string]any{"models": 1, "package_digest": ""}})
	want := []string{"modelscope|acme/refused||", "huggingface|acme/silent||", "huggingface|acme/empty||", "modelscope|acme/found|v1|", "huggingface|acme/ranks||rank0", "huggingface|acme/refused||"}
	if !slices.Equal(asked, want) {
		t.Fatalf("asked %q, want %q", asked, want)
	}
	row, err := f.database.InferenceModelByModelID("acme/sizes")
	if err != nil {
		t.Fatal(err)
	}
	sizes := map[string]int64{}
	for _, spec := range row.Specs {
		sizes[spec.Name] = spec.WeightBytes
	}
	if len(sizes) != 4 || sizes["stated"] != 9 || sizes["asked"] != 12 || sizes["ranks"] != 12 || sizes["unknown"] != 0 {
		t.Fatalf("sizes = %v", sizes)
	}

	// A package states what it states.
	asked = nil
	archive, digest := portableTemplate(t, "acme/new")
	wantLibraryAnswer(t, askLibrary(t, f.handler.importInferenceTemplates, http.MethodPost, "/i", archive),
		libraryAnswer{200, map[string]any{"models": 1, "package_digest": digest}})
	if len(asked) != 0 {
		t.Fatalf("a package asked for %q", asked)
	}
}

// Evaluating finds what an import would, but takes no lock and needs no
// package storage.
func TestTemplateEvaluateAnswers(t *testing.T) {
	f := newFullTemplateFixture(t)
	stray := strayPackage(t, f)
	f.handler.d.FetchModelMeta = func(context.Context, string, string, string, string, []string) (*modelmeta.Meta, error) {
		t.Error("evaluating looked up a size")
		return nil, nil
	}
	f.handler.catalogWrite.Lock()
	defer f.handler.catalogWrite.Unlock()
	evaluate := func(query, body, want string) {
		t.Helper()
		rec := askLibrary(t, f.handler.evaluateInferenceTemplates, http.MethodPost, "/e"+query, body)
		if rec.Code != 200 || rec.Body.String() != want+"\n" {
			t.Fatalf("evaluated %d %s, want %s", rec.Code, rec.Body, want)
		}
	}
	refused := func(code, params, text string) string {
		return `{"valid":false,"errors":[{"code":"` + code + `",` + params + `"error":"` + text + `"}],"warnings":[]}`
	}
	const valid = `{"valid":true,"errors":[],"warnings":[]}`
	const empty = "inference catalog requires at least one model"
	evaluate("", "models: []\n", refused("CATALOG_INVALID", `"params":{"detail":"`+empty+`"},`, empty))

	document := f.yaml(t, "model_id="+fullTemplateID).Body.String()
	evaluate("?overwrite=perhaps", document, refused("CATALOG_PACKAGE_REQUIRED_FOR_FILES", "", catalogFilesNeedPackage))
	archive, _ := portableTemplate(t, "acme/new")
	f.handler.d.CatalogPackages = nil
	evaluate("", archive, valid)
	// Nothing tells that the import would find a spec of that name.
	evaluate("", templateYAML(fullTemplateID, "scripted", "", ""), valid)
	f.handler.d.CatalogPackages = f.packages

	// The template mounts a model the document does not carry: failing to read
	// it is answered as a finding about the document.
	hideInferenceModels(t, f)
	rec := askLibrary(t, f.handler.evaluateInferenceTemplates, http.MethodPost, "/e?overwrite=true", document)
	if rec.Code != 200 || !strings.HasPrefix(rec.Body.String(), `{"valid":false,"errors":[{"code":"CATALOG_INVALID","params":{"detail":`) || !strings.Contains(rec.Body.String(), "no such table") {
		t.Fatalf("unreadable catalog: %d %s", rec.Code, rec.Body)
	}
	rec = askLibrary(t, f.handler.importInferenceTemplates, http.MethodPost, "/i?overwrite=true", document)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), `"code":"CATALOG_INVALID"`) || !strings.Contains(rec.Body.String(), "no such table") {
		t.Fatalf("unreadable catalog: %d %s", rec.Code, rec.Body)
	}
	wantStored(t, f, stray, true)
}

func TestTemplateCloneAnswers(t *testing.T) {
	f := newFullTemplateFixture(t)
	stray := strayPackage(t, f)
	clone := func(fields map[string]string) string {
		body := map[string]string{"source_model_id": fullTemplateID}
		for name, value := range fields {
			body[name] = value
		}
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	ask := func(fields map[string]string, want libraryAnswer) {
		t.Helper()
		wantLibraryAnswer(t, askLibrary(t, f.handler.cloneInferenceTemplate, http.MethodPost, "/c", clone(fields)), want)
	}
	// The new ID is judged before the files are read.
	f.handler.d.CatalogPackages = nil
	ask(map[string]string{"model_id": "not a model id"}, uncoded(400, "requires a valid model_id"))
	ask(map[string]string{"model_id": "acme/../mine"}, uncoded(400, "model_id cannot contain dot segments or backslashes"))
	ask(nil, uncoded(500, "catalog package storage is unavailable"))
	f.handler.d.CatalogPackages = f.packages
	ask(map[string]string{"model_id": fullTemplateID, "spec_source": "user", "spec_name": "scripted"},
		uncoded(409, store.ErrInferenceCatalogConflict.Error()+": acme/full/scripted"))

	execCatalogSQL(t, f, blockSpecInserts)
	rec := askLibrary(t, f.handler.cloneInferenceTemplate, http.MethodPost, "/c", clone(nil))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), `"code":"`+messages.GenericErrorCode(400)+`"`) || !strings.Contains(rec.Body.String(), "spec insert blocked") {
		t.Fatalf("failed write: %d %s", rec.Code, rec.Body)
	}
	wantNoTemplate(t, f, "acme/full-copy")
	wantStored(t, f, stray, true)
	execCatalogSQL(t, f, "DROP TRIGGER block_spec")

	for _, tc := range []struct {
		fields    map[string]string
		id, title string
	}{
		{map[string]string{"model_id": "  ACME/Mine ", "display_title": "  "}, "acme/mine", "Full Copy"},
		{map[string]string{"model_id": " "}, "acme/full-copy", "Full Copy"},
		{map[string]string{"display_title": " Mine "}, "acme/full-copy-2", "Mine"},
	} {
		rec := askLibrary(t, f.handler.cloneInferenceTemplate, http.MethodPost, "/c", clone(tc.fields))
		var created struct {
			ID     uint   `json:"id"`
			Model  string `json:"model_id"`
			Title  string `json:"display_title"`
			Source string `json:"source"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		if rec.Code != 201 || created.ID == 0 || created.Model != tc.id || created.Title != tc.title || created.Source != "user" {
			t.Fatalf("clone %v: %d %+v", tc.fields, rec.Code, created)
		}
	}
	wantStored(t, f, stray, false)

	// A source that cannot be read is answered like one that does not exist.
	hideInferenceModels(t, f)
	rec = askLibrary(t, f.handler.cloneInferenceTemplate, http.MethodPost, "/c", clone(nil))
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), `"code":"`+messages.GenericErrorCode(404)+`"`) || !strings.Contains(rec.Body.String(), "no such table") {
		t.Fatalf("unreadable source: %d %s", rec.Code, rec.Body)
	}
}
