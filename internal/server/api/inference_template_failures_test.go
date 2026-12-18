package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestTemplateChannelsWithoutUpdateChannel(t *testing.T) {
	run, asked, _ := noChannelRun(t)
	const base = "/api/v1/inference-templates/channels"
	rec := run.do("GET", base, "", "")
	var choices dto.TemplateChannels
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &choices) != nil ||
		!slices.Equal(choices.Channels, distribution.Channels) || choices.DefaultChannel != "release" {
		t.Fatalf("template channels: %d %s", rec.Code, rec.Body)
	}
	if got := asked(); len(got) != 0 {
		t.Fatalf("listing channel names contacted %v", got)
	}

	// This installation's transport refuses every request. Only explicit
	// browsing should reach the community indexes, without a fleet report.
	for _, channel := range choices.Channels {
		rec := run.do("GET", base+"/"+channel, "", "")
		if rec.Code != 502 || !strings.Contains(rec.Body.String(), ErrorUpdateSourcesUnavailable) {
			t.Fatalf("browse %s: %d %.300s", channel, rec.Code, rec.Body.String())
		}
		requests := asked()
		for _, source := range distribution.DefaultSources {
			if !slices.Contains(requests, source+"/"+channel+"/index.json") {
				t.Fatalf("missing plain %s index request to %s: %v", channel, source, requests)
			}
		}
	}
	if status := getUpdateStatus(t, run); status.HasChannel || status.UnavailableReason != distribution.ReasonNoChannel {
		t.Fatal("browsing enabled an update channel")
	}
	if got := asked(); len(got) != len(choices.Channels)*len(distribution.DefaultSources) {
		t.Fatalf("unexpected requests: %v", got)
	}
}

func TestOnlineTemplatesRejectInvalidPublicationsBeforeImport(t *testing.T) {
	run := newOfficialCatalogRun(t)
	const base = "/api/v1/inference-templates/channels"
	check := func(path string, status int, code string) {
		t.Helper()
		// Each case starts with a cold index for its own publication.
		run.router = Router(run.deps)
		rec := run.do("GET", base+path, nil)
		if rec.Code != status || !strings.Contains(rec.Body.String(), code) {
			t.Fatalf("want %d/%s, got %d: %.300s", status, code, rec.Code, rec.Body.String())
		}
	}
	source := newTestChannel(t)
	run.useChannel(source)
	check("/nightly", 404, ErrorUpdateNotPublished)
	digest := strings.Repeat("ab", 32)
	const version = "2026-10-20.abababab"
	source.publishTemplateCatalogAs([]byte("new format"), digest, inferencecatalog.PackageSchemaVersion+1, version)
	check("/nightly", 409, ErrorUpdateCatalogIncompatible)
	if countRequests(source, source.templatePath) != 0 {
		t.Fatal("downloaded incompatible bytes")
	}
	source.publishTemplateCatalogAs([]byte("not an archive"), digest, inferencecatalog.PackageSchemaVersion, version)
	check("/nightly", 400, ErrorOfficialCatalogNeedsNewerServer)
	source.replace(source.templatePath, []byte("tampered"))
	check("/nightly", 502, ErrorUpdateDownloadFailed)
	source.replace("nightly/index.json", []byte("{"))
	check("/nightly", 502, ErrorUpdateSourcesUnavailable)
	if run.upstreamDigest() != run.embedded {
		t.Fatal("browsing an invalid publication replaced the catalog")
	}
}

func TestOnlineSelectionErrorsDoNotWrite(t *testing.T) {
	run := newOfficialCatalogRun(t)
	source := newTestChannel(t)
	raw, digest := republishedCatalog(t)
	source.publishTemplateCatalog(raw, digest, inferencecatalog.PackageSchemaVersion)
	run.useChannel(source)
	const endpoint = "/api/v1/inference-templates/channels/nightly"
	for _, test := range []struct {
		body   string
		status int
		code   string
	}{
		{"{", 400, ""},
		{`{"model_id":"org/no-such-model","spec_name":"a","package_digest":"gg"}`, 400, ErrorOnlineSelectionRequired},
		{`{"model_id":"org/no-such-model","spec_name":"a","package_digest":"` + digest + `"}`, 404, ErrorOnlineSpecUnavailable},
	} {
		rec := run.do("POST", endpoint, []byte(test.body))
		if rec.Code != test.status || !strings.Contains(rec.Body.String(), test.code) {
			t.Fatalf("%s: %d %.200s", test.body, rec.Code, rec.Body.String())
		}
	}
	if _, err := run.store.InferenceModelByModelID("org/no-such-model"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("selection created a model: %v", err)
	}
}

func TestTemplateExportAndCloneRefuseIncompleteOrConflictingSources(t *testing.T) {
	handler := emptyTemplateLibrary(t)
	const id = "org/example"
	row := store.InferenceModel{ModelID: id, Source: "user", Specs: []store.InferenceSpecRow{{Name: "general", Engine: "vllm", Image: "runner:v1", Quantization: "bf16", GPUs: `{"vendor":"nvidia"}`, WeightSources: `[{"provider":"huggingface","repo_id":"org/example"}]`}}}
	if err := handler.d.Store.ImportUserInferenceCatalog([]store.InferenceModel{row}, false); err != nil {
		t.Fatal(err)
	}
	export := func(model string, status int) {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.exportTemplate(rec, httptest.NewRequest("GET", "/export?model_id="+model, nil))
		if rec.Code != status || rec.Header().Get("Content-Disposition") != "" {
			t.Fatalf("unexpected export %d %.140s", rec.Code, rec.Body.String())
		}
	}
	export("org/missing", 404)
	clone := func(fields string, status int, wantID string) {
		t.Helper()
		rec := httptest.NewRecorder()
		body := strings.NewReader(`{"source_model_id":"org/example"` + fields + `}`)
		handler.cloneInferenceTemplate(rec, httptest.NewRequest("POST", "/clone", body))
		if rec.Code != status {
			t.Fatalf("clone %s: %d %.280s", fields, rec.Code, rec.Body.String())
		}
		if wantID != "" {
			var result struct {
				ID    string `json:"model_id"`
				Title string `json:"display_title"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || result.ID != wantID || result.Title != "Copy of general" {
				t.Fatalf("clone identity %+v: %v", result, err)
			}
		}
	}
	clone(`,"display_title":" Copy of general "`, 201, id+"-copy")
	clone(`,"display_title":" Copy of general "`, 201, id+"-copy-2")
	clone(`,"model_id":"org/example-copy"`, 409, "")
	clone(`,"model_id":"invalid path"`, 400, "")
	stored, err := handler.d.Store.InferenceModelByModelID(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := handler.d.Store.DB().Model(&stored.Specs[0]).Update("assets", "{").Error; err != nil {
		t.Fatal(err)
	}
	export(id, 400)
	clone("", 500, "")
	if _, err := handler.d.Store.InferenceModelByModelID(id + "-copy-3"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("failed clone left a model")
	}
}

func TestTemplateArchiveRejectsMissingFiles(t *testing.T) {
	handler := emptyTemplateLibrary(t)
	absent := strings.Repeat("a", 64)
	for _, tc := range []struct {
		row  store.InferenceModel
		file string
	}{
		{store.InferenceModel{ModelID: "org/example", ReadmeEN: "README.en.md", PackageDigest: absent}, "README.en.md"},
		{store.InferenceModel{ModelID: "org/example", Specs: []store.InferenceSpecRow{{Name: "s", Assets: `[{"file":"assets/entry.py"}]`, PackageDigest: absent}}}, "assets/entry.py"},
	} {
		if snapshot, err := handler.collectTemplateExport(&tc.row); err == nil || snapshot != nil || !strings.Contains(err.Error(), tc.file) {
			t.Fatalf("expected missing file %q: %v", tc.file, err)
		}
	}
	// A file-backed YAML edit without the package must not create a broken spec.
	yaml := []byte("models:\n- model_id: org/example\n  source: user\n  readme_en: README.en.md\n  specs:\n  - name: s\n    engine: vllm\n    image: runner:v1\n    weights: {quantization: bf16, sources: [{huggingface: org/example}]}\n    gpus: {vendor: nvidia}\n")
	rec := httptest.NewRecorder()
	handler.importInferenceTemplates(rec, httptest.NewRequest("POST", "/import?overwrite=true", bytes.NewReader(yaml)))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "org/example") {
		t.Fatalf("unbacked file: %d %.240s", rec.Code, rec.Body.String())
	}
	handler.d.CatalogPackages = nil
	if _, _, err := handler.decodeInferenceCatalog([]byte{0x1f, 0x8b}); err == nil {
		t.Fatal("accepted an archive without storage")
	}
}

func TestTemplateChannelsIgnoreCachedIndexAndImportsRequireStorage(t *testing.T) {
	const id = "org/portable"
	model := inferencecatalog.InferenceModel{ModelID: id, Source: "user", Specs: []inferencecatalog.InferenceSpec{{
		Name: "general", Engine: "vllm", Image: "runner:v1", GPUs: inferencecatalog.GPUSelector{Vendor: "nvidia"},
		Weights: inferencecatalog.Weights{Quantization: "bf16", Sources: []inferencecatalog.WeightSource{{Provider: "huggingface", RepoID: id}}},
	}}}
	tree, err := inferencecatalog.BuildPackageFS("2026-10-20T00:00:00Z", inferencecatalog.FlatCatalog{Models: []inferencecatalog.InferenceModel{model}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := inferencecatalog.PackageDigest(tree)
	if err != nil {
		t.Fatal(err)
	}
	var raw bytes.Buffer
	if err := inferencecatalog.PackPackage(&raw, tree); err != nil {
		t.Fatal(err)
	}
	source := newTestChannel(t)
	source.publishTemplateCatalog(raw.Bytes(), digest, inferencecatalog.PackageSchemaVersion)
	h := emptyTemplateLibrary(t)
	h.d.Outside = source.sources()
	h.d.Server = StaticServerSettings{Channel: "retired"}
	if _, err, _ := h.updates.Probe(t.Context(), h.d.Outside.Channel, "nightly", true, nil); err != nil {
		t.Fatal(err)
	}
	before := len(source.requested())
	rec := httptest.NewRecorder()
	h.templateChannels(rec, httptest.NewRequest("GET", "/channels", nil))
	var result dto.TemplateChannels
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.DefaultChannel != distribution.Channels[0] ||
		bytes.Contains(rec.Body.Bytes(), []byte(`"downloads"`)) || len(source.requested()) != before {
		t.Fatalf("channel choices after an update check: %d %s", rec.Code, rec.Body)
	}
	router := chi.NewRouter()
	h.onlineTemplateRoutes(router)
	router.Get("/inference-templates/export/{digest}", h.exportInferenceTemplatePackage)
	router.Post("/inference-templates/import", h.importInferenceTemplates)
	do := func(method, path, body string, status int) {
		t.Helper()
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(method, "/inference-templates/"+path, strings.NewReader(body)))
		if response.Code != status {
			t.Fatalf("%s %s: %d %.160s", method, path, response.Code, response.Body.String())
		}
	}
	do("GET", "channels/nightly/spec?model_id="+id+"&spec_name=general&package_digest="+digest, "", 200)
	do("GET", "export/"+strings.Repeat("1", 64), "", 404)
	files := h.d.CatalogPackages
	h.d.CatalogPackages = nil
	do("GET", "export/"+digest, "", 404)
	body := `{"model_id":"org/portable","spec_name":"general","package_digest":"` + digest + `"}`
	do("POST", "channels/nightly", body, 500)
	if _, err := h.d.Store.InferenceModelByModelID(id); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("storage failure created rows")
	}
	// A local upload must also fail without storing specs if publishing
	// the verified files fails. Replace the empty test directory by a file.
	root := filepath.Join(t.TempDir(), "packages")
	h.d.CatalogPackages, err = packages.New(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root, nil, 0600); err != nil {
		t.Fatal(err)
	}
	do("POST", "import", raw.String(), 400)
	if _, err := h.d.Store.InferenceModelByModelID(id); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("unwritable package store left an imported model")
	}
	h.d.CatalogPackages = files
	db := h.d.Store.DB()
	if err := db.Exec("CREATE TRIGGER block_spec BEFORE INSERT ON inference_specs BEGIN SELECT RAISE(ABORT, 'blocked'); END").Error; err != nil {
		t.Fatal(err)
	}
	do("POST", "channels/nightly", body, 500)
	if _, err := h.d.Store.InferenceModelByModelID(id); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("database failure created rows")
	}
	if err := db.Exec("DROP TRIGGER block_spec").Error; err != nil {
		t.Fatal(err)
	}
	do("POST", "channels/nightly", body, 200)
}

func TestTemplateArchiveRejectsMissingOrUnreadableComponentModels(t *testing.T) {
	// Start with an exportable primary model and its real speculative draft.
	run := newOfficialCatalogRun(t)
	h := &apiHandlers{d: run.deps}
	row, err := run.store.InferenceModelByModelID("google/gemma-4-12b-it")
	if err != nil {
		t.Fatal(err)
	}
	const draft = "google/gemma-4-12b-it-assistant"
	if _, err := selectPortableSpecs(row, "upstream", "bf16-vllm-nvidia-general-speculative-draft"); err != nil {
		t.Fatal("missing speculative fixture")
	}
	snapshot, err := h.collectTemplateExport(row)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inferencecatalog.BuildPackageArchive(snapshot.catalog, snapshot.files); err != nil {
		t.Fatal(err)
	}
	row.Specs[0].Components = strings.ReplaceAll(row.Specs[0].Components, draft, "org/missing")
	// A missing database row is reported by package validation, after collection.
	snapshot, err = h.collectTemplateExport(row)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := inferencecatalog.BuildPackageArchive(snapshot.catalog, snapshot.files); err == nil || len(data) != 0 || !strings.Contains(err.Error(), "missing original model org/missing") {
		t.Fatalf("missing draft: %v", err)
	}
	// Simulate a database read failure distinctly from a missing catalog row.
	if err := run.store.DB().Migrator().RenameTable(&store.InferenceModel{}, "unavailable_models"); err != nil {
		t.Fatal(err)
	}
	if snapshot, err := h.collectTemplateExport(row); err == nil || snapshot != nil || !strings.Contains(err.Error(), "no such table") {
		t.Fatalf("unreadable catalog: %v", err)
	}
}

func TestTemplateBrowsingKeepsUpdateChecksIndependent(t *testing.T) {
	// Use the same built-in source and fleet as the automatic update tests.
	raw, digest := templateUpdateFixture(t)
	for _, mode := range []string{"automatic", "manual"} {
		t.Run(mode, func(t *testing.T) {
			server := &autoCheckServer{StaticServerSettings: StaticServerSettings{Channel: "nightly"}, manual: mode == "manual", id: "0123456789abcdef"}
			run, source := reportingRun(t, server)
			source.publishTemplateCatalog(raw, digest, inferencecatalog.PackageSchemaVersion)
			_, member := roleTestToken(t, run.store, "member")
			const path = "/api/v1/inference-templates/channels/nightly"
			code, _ := callRouter(t, run.router, member, "GET", path, "")
			if code != 200 || countRequests(source, "nightly/index.json") != 1 || source.queryLog()[0] != "" {
				t.Fatalf("member browse %d, unexpected source checks: %v", code, source.requested())
			}
			status := getUpdateStatus(t, run)
			if server.manual {
				if !status.CheckedAt.IsZero() || len(status.Sources) != 0 || countRequests(source, "nightly/index.json") != 1 {
					t.Fatal("browsing supplied a manual update result")
				}
				return
			}
			if countRequests(source, "nightly/index.json") != 2 {
				t.Fatal("browsing suppressed the automatic update check")
			}
			for i, file := range source.requested() {
				if file == "nightly/index.json" && i > 0 {
					report, err := url.ParseQuery(source.queryLog()[i])
					if err != nil || report.Get("id") != server.id || !report.Has("nodes") {
						t.Fatal("automatic update lost the fleet report")
					}
				}
			}
		})
	}
}

func TestTemplatePackageFailuresAreThrottled(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		code   string
	}{
		{"download", 502, ErrorUpdateDownloadFailed},
		{"parse", 400, ErrorOfficialCatalogNeedsNewerServer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newImageManifestRun(t)
			source := newTestChannel(t)
			digest := strings.Repeat("ab", 32)
			source.publishTemplateCatalogAs([]byte("bad archive"), digest, inferencecatalog.PackageSchemaVersion, "2026-10-20.abababab")
			if tc.code == ErrorUpdateDownloadFailed {
				source.fail(source.templatePath, 503)
			}
			run.useChannel(source)
			const path = "/api/v1/inference-templates/channels/nightly"
			check := func(endpoint string) {
				t.Helper()
				rec := run.do("GET", endpoint, "", "")
				if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.code) {
					t.Fatalf("unexpected response %d %.180s", rec.Code, rec.Body.String())
				}
			}
			check(path)
			attempts := countRequests(source, source.templatePath)
			check(path)
			check(path + "/spec?model_id=org/model&spec_name=general&package_digest=" + digest)
			if attempts == 0 || countRequests(source, source.templatePath) != attempts || countRequests(source, "nightly/index.json") != 1 {
				t.Fatalf("retried within the failure window: %v", source.requested())
			}
		})
	}
}

func TestOnlineCatalogFailureRecovery(t *testing.T) {
	source := newTestChannel(t)
	raw, digest := templateUpdateFixture(t)
	source.publishTemplateCatalog(raw, digest, inferencecatalog.PackageSchemaVersion)
	client := source.sources().channel()
	fetch := func() *distribution.Fetched {
		t.Helper()
		fetched, err := client.FetchIndex(t.Context(), "nightly")
		if err != nil {
			t.Fatal(err)
		}
		return fetched
	}
	valid := fetch()
	var cache onlineCatalogCache
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := cache.load(ctx, client, valid); !errors.Is(got.downloadErr, context.Canceled) || cache.last != nil {
		t.Fatal("a cancelled download must not start the retry interval")
	}
	source.fail(source.templatePath, 503)
	first := cache.load(t.Context(), client, valid)
	if first.downloadErr == nil || first.failedAt.IsZero() {
		t.Fatal("unavailable archive did not start the retry interval")
	}
	source.fail(source.templatePath, 0)
	if got := cache.load(t.Context(), client, fetch()); got != first {
		t.Fatal("another probe of the same publication retried too early")
	}
	first.failedAt = first.failedAt.Add(-distribution.FailedCheckTTL)
	if got := cache.load(t.Context(), client, valid); got.list.Total != 1 {
		t.Fatal("archive was not retried after backoff")
	}

	// A new signed publication must be usable even inside the previous
	// publication's retry interval.
	source.publishTemplateCatalogAs([]byte("invalid package"), strings.Repeat("ab", 32), inferencecatalog.PackageSchemaVersion, "2026-10-20.abababab")
	if got := cache.load(t.Context(), client, fetch()); got.parseErr == nil || got.failedAt.IsZero() {
		t.Fatal("invalid archive did not start the retry interval")
	}
	source.publishTemplateCatalog(raw, digest, inferencecatalog.PackageSchemaVersion)
	if got := cache.load(t.Context(), client, fetch()); got.list.Total != 1 {
		t.Fatal("failure for a previous publication blocked its replacement")
	}
}

func TestOnlineCatalogCancelledWaiter(t *testing.T) {
	h := emptyTemplateLibrary(t)
	source := newTestChannel(t)
	h.d.Outside = source.sources()
	router := chi.NewRouter()
	h.onlineTemplateRoutes(router)
	cache := h.templateChannel("nightly")
	cache.slot <- struct{}{}
	defer func() { <-cache.slot }()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, "GET", "/inference-templates/channels/nightly", nil))
	if rec.Code != 504 || len(source.requested()) != 0 || cache.last != nil {
		t.Fatalf("cancelled waiter status %d, requests %v", rec.Code, source.requested())
	}
}
