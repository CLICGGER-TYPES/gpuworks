package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/benchrun"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/seed"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type apiFakePackageHolder struct {
	fetchErr error
}

func (h apiFakePackageHolder) Hold(context.Context, string, string, int64) error { return nil }
func (h apiFakePackageHolder) Keep(context.Context, string, string, int64) error { return nil }
func (h apiFakePackageHolder) Fetch(context.Context, string, int64, string) error {
	return h.fetchErr
}
func (h apiFakePackageHolder) FetchPackage(context.Context, string) error { return h.fetchErr }

func assertMaterialRefusalResponse(t *testing.T, rec *httptest.ResponseRecorder, wantClass, wantDigest string) {
	t.Helper()
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body = %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") != "5" {
		t.Fatalf("Retry-After = %q, want 5", rec.Header().Get("Retry-After"))
	}
	wantJSON := fmt.Sprintf(
		`{"code":"MATERIAL_NOT_ON_THIS_MEMBER","error":"material %s (%s) is not on this control-plane member; retry after it replicates or re-upload it","params":{"class":%q,"digest":%q},"retry":true}`,
		wantClass, wantDigest, wantClass, wantDigest,
	)
	got := strings.TrimSpace(rec.Body.String())
	if got != wantJSON {
		t.Fatalf("wire JSON mismatch\n got: %s\nwant: %s", got, wantJSON)
	}
}

func TestModelLogoOnDemandFetchAndMaterialRefusal(t *testing.T) {
	logoDir := t.TempDir()
	digest := strings.Repeat("a", 64)
	logoName := digest + ".png"
	logoBytes := []byte("\x89PNG\r\n\x1a\nlogo-bytes")

	var allowFetch bool
	r := newTokenRig(t, func(d *Deps) {
		d.ModelLogos = ModelLogoHooks{
			Dir: logoDir,
			Fetch: func(_ context.Context, gotDigest, target string) error {
				if gotDigest != digest {
					t.Fatalf("Fetch digest = %q, want %q", gotDigest, digest)
				}
				if !allowFetch {
					return messages.MaterialNotOnThisMember(string(memberdata.ClassModelLogo), gotDigest)
				}
				return os.WriteFile(target, logoBytes, 0o600)
			},
		}
	})
	model, err := r.st.UpsertModel(&store.Model{
		Source: "modelscope", SourceID: "acme/logo-model", Revision: "main", Name: "logo-model", LogoPath: logoName,
	})
	if err != nil {
		t.Fatal(err)
	}
	reqPath := fmt.Sprintf("/api/v1/models/%d/logo", model.ID)

	// Unavailable on peers: 503 MATERIAL_NOT_ON_THIS_MEMBER with Retry-After.
	req := httptest.NewRequest(http.MethodGet, reqPath, nil)
	req.Header.Set("Authorization", "Bearer "+r.session)
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	assertMaterialRefusalResponse(t, rec, string(memberdata.ClassModelLogo), digest)

	// Once a holder answers: fetched on demand and served immediately.
	allowFetch = true
	req = httptest.NewRequest(http.MethodGet, reqPath, nil)
	req.Header.Set("Authorization", "Bearer "+r.session)
	rec = httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), logoBytes) {
		t.Fatalf("after fetch: %d %q", rec.Code, rec.Body.Bytes())
	}
}

func TestBenchmarkDetailEndpointsOnDemandFetchAndMaterialRefusal(t *testing.T) {
	artifactDir := t.TempDir()
	var gzBuf bytes.Buffer
	zw := gzip.NewWriter(&gzBuf)
	_, _ = zw.Write([]byte(`{"version":1,"run_id":1,"point_seq":1,"session_id":"s-1","turn":1,"planned_turns":1,"attempt":1,"started_at_ms":1000,"first_token_at_ms":1050,"finished_at_ms":1200,"metrics":{"input_tokens":8,"output_tokens":4,"ttft_ms":50,"tpot_ms":30,"e2e_ms":200}}` + "\n"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	detailRaw := gzBuf.Bytes()
	digest := strings.Repeat("b", 64)
	var detailName string

	var allowFetch bool
	r := newTokenRig(t, func(d *Deps) {
		d.Benchmarks = BenchmarkHooks{
			ArtifactDir: artifactDir,
			FetchDetail: func(_ context.Context, name, gotDigest, target string) error {
				if name != detailName || gotDigest != digest {
					t.Fatalf("FetchDetail(%q, %q), want (%q, %q)", name, gotDigest, detailName, digest)
				}
				if !allowFetch {
					return messages.MaterialNotOnThisMember(string(memberdata.ClassBenchmarkDetail), gotDigest)
				}
				return os.WriteFile(target, detailRaw, 0o600)
			},
		}
	})
	run, err := r.st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{
		Name:        "detail-fetch",
		TargetKind:  "external",
		BaseURL:     "http://127.0.0.1:8000",
		Model:       "demo",
		LoadOrigin:  "server",
		Mode:        "grid",
		State:       "done",
		KeepDetail:  true,
		DetailCapMB: 1,
		Dataset:     `{"kind":"random","input_tokens":8,"output_tokens":4}`,
		Search:      `{"concurrency":[1],"isl":[8],"osl":[4],"requests_per_point_multiplier":1}`,
	}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	detailName = fmt.Sprintf("run-%d-point-1-%s.jsonl.gz", run.ID, digest)
	if err := r.st.InTenant(store.DefaultTenantID).UpsertBenchmarkPoint(&store.BenchmarkPoint{
		RunID:      run.ID,
		Seq:        1,
		State:      "done",
		DetailPath: detailName,
	}); err != nil {
		t.Fatal(err)
	}

	endpoints := []string{
		fmt.Sprintf("/api/v1/benchmarks/%d/points/1/detail", run.ID),
		fmt.Sprintf("/api/v1/benchmarks/%d/points/1/timeline", run.ID),
		fmt.Sprintf("/api/v1/benchmarks/%d/report?format=markdown", run.ID),
	}
	for _, ep := range endpoints {
		req := httptest.NewRequest(http.MethodGet, ep, nil)
		req.Header.Set("Authorization", "Bearer "+r.session)
		rec := httptest.NewRecorder()
		r.h.ServeHTTP(rec, req)
		assertMaterialRefusalResponse(t, rec, string(memberdata.ClassBenchmarkDetail), digest)
	}

	// Once a holder serves the detail, all three endpoints succeed.
	allowFetch = true
	for _, ep := range endpoints {
		req := httptest.NewRequest(http.MethodGet, ep, nil)
		req.Header.Set("Authorization", "Bearer "+r.session)
		rec := httptest.NewRecorder()
		r.h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s after fetch = %d %s", ep, rec.Code, rec.Body.String())
		}
	}
}

func TestCatalogPackageExportMissingReturnsMaterialRefusal(t *testing.T) {
	pkgStore, err := packages.New(filepath.Join(t.TempDir(), "packages"))
	if err != nil {
		t.Fatal(err)
	}
	pkgStore.SetMaterials(memberdata.NewMaterials(apiFakePackageHolder{fetchErr: &memberdata.NotHeldError{Tried: 2}}))
	r := newTokenRig(t, func(d *Deps) { d.CatalogPackages = pkgStore })

	digest := strings.Repeat("c", 64)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/inference-templates/export/"+digest, nil)
	req.Header.Set("Authorization", "Bearer "+r.session)
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	assertMaterialRefusalResponse(t, rec, string(memberdata.ClassCatalogPackage), digest)
}

func TestBenchmarkCreateMissingTokenizerReturnsMaterialRefusal(t *testing.T) {
	raw := []byte(`{"version":"1.0","model":{"type":"WordLevel","vocab":{"a":0},"unk_token":"a"}}`)
	file := benchexec.TokenizerName(raw, ".json")
	ref := benchrun.ArtifactTokenizerRef(file)
	prefix, ok := benchexec.TokenizerDigestPrefix(file)
	if !ok {
		t.Fatalf("unexpected tokenizer file name %q", file)
	}

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"demo"}]}`))
	}))
	defer target.Close()

	r := newTokenRig(t, func(d *Deps) {
		d.Outside.AllowPrivateHosts = []string{"127.0.0.1"}
		d.Benchmarks = BenchmarkHooks{
			ArtifactDir: t.TempDir(),
			Tokenizers: benchexec.TokenizerFiles{
				Dir: t.TempDir(),
				Fetch: func(context.Context, string) ([]byte, error) {
					return nil, &memberdata.NotHeldError{Tried: 2}
				},
			},
		}
	})
	body, _ := json.Marshal(map[string]any{
		"name":             "missing-tok",
		"target_kind":      "external",
		"base_url":         target.URL,
		"model":            "demo",
		"load_origin":      "server",
		"mode":             "grid",
		"tokenizer_source": "upload",
		"tokenizer_ref":    ref,
		"dataset":          map[string]any{"kind": "random", "input_tokens": 8, "output_tokens": 4},
		"search":           map[string]any{"concurrency": []int{1}, "isl": []int{8}, "osl": []int{4}, "requests_per_point_multiplier": 1},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/benchmarks", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+r.session)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	assertMaterialRefusalResponse(t, rec, string(memberdata.ClassBenchmarkInput), prefix)
}

func seedModelWithMissingPackageAsset(t *testing.T, st *store.Store) (templateID uint, modelID, specSource, specName, digest string) {
	t.Helper()
	pkgFS, pkgDigest, err := seed.Package()
	if err != nil {
		t.Fatal(err)
	}
	var foundModel string
	if err := fs.WalkDir(pkgFS, "models", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || foundModel != "" {
			return walkErr
		}
		rel := strings.TrimPrefix(p, "models/")
		if idx := strings.Index(rel, "/assets/"); idx > 0 {
			foundModel = rel[:idx]
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if foundModel == "" {
		t.Fatal("seed package has no model with assets")
	}
	cat, err := seed.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range cat.Models {
		if m.ModelID != foundModel {
			continue
		}
		row := store.InferenceModel{
			ModelID: m.ModelID, DisplayTitle: m.DisplayTitle, Source: "upstream",
			PackageDigest: pkgDigest, ReadmeZHCN: m.ReadmeZHCN, ReadmeEN: m.ReadmeEN,
		}
		for _, sp := range m.Specs {
			if len(sp.Assets) == 0 {
				continue
			}
			assetsJSON, _ := json.Marshal(sp.Assets)
			weightsJSON, _ := json.Marshal(sp.Weights.Sources)
			gpusJSON, _ := json.Marshal(sp.GPUs)
			row.Specs = append(row.Specs, store.InferenceSpecRow{
				Source: "upstream", Name: sp.Name, Scenario: sp.Scenario, Engine: sp.Engine,
				Image: sp.Image, Quantization: sp.Weights.Quantization, WeightBytes: sp.WeightBytes, WeightSources: string(weightsJSON),
				GPUs: string(gpusJSON), Assets: string(assetsJSON), PackageDigest: pkgDigest,
			})
			specSource, specName = "upstream", sp.Name
			break
		}
		if len(row.Specs) == 0 {
			t.Fatalf("model %s has no spec with assets", foundModel)
		}
		if err := st.ReconcileInferenceCatalog([]store.InferenceModel{row}); err != nil {
			t.Fatal(err)
		}
		stored, err := st.InferenceModelByModelID(m.ModelID)
		if err != nil {
			t.Fatal(err)
		}
		return stored.ID, m.ModelID, specSource, specName, pkgDigest
	}
	t.Fatalf("model %s not found in seed catalog", foundModel)
	return 0, "", "", "", ""
}

func TestDeploymentCreateMissingCatalogPackageIsRefusalBeforeWork(t *testing.T) {
	pkgStore, err := packages.New(filepath.Join(t.TempDir(), "packages"))
	if err != nil {
		t.Fatal(err)
	}
	pkgStore.SetMaterials(memberdata.NewMaterials(apiFakePackageHolder{fetchErr: &memberdata.NotHeldError{Tried: 2}}))

	st, signer, token := monitorTestToken(t)
	useDefaultImage(t, "vllm", "example/vllm:test")
	templateID, _, specSource, specName, digest := seedModelWithMissingPackageAsset(t, st)
	if _, err := st.RegisterNode("1", store.HashToken("token"), "1"); err != nil {
		t.Fatal(err)
	}
	h := Router(Deps{
		Store: st, Bus: st.Bus, AuthSigner: signer, Monitor: &fakeMonitorService{},
		CatalogPackages: pkgStore,
		Outside:         OutsideSources{Channel: newTestChannel(t).sources().Channel, Community: publicSources.forTest(t).browser()},
		AgentConnect:    func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) },
	})
	watch := watchLedgers(t)
	body, _ := json.Marshal(map[string]any{
		"name":                 "missing-pkg-dep",
		"template_id":          templateID,
		"template_spec_source": specSource,
		"template_spec_name":   specName,
		"node_uuid":            "1",
		"quick_params":         map[string]any{},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/deployments", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assertMaterialRefusalResponse(t, rec, string(memberdata.ClassRuntimeAsset), digest)
	expectRefusalBeforeWork(t, watch, "POST /api/v1/deployments", messages.ErrorMaterialNotOnThisMember)
}

func TestTemplateCloneMissingCatalogPackageIsRefusalBeforeWork(t *testing.T) {
	pkgStore, err := packages.New(filepath.Join(t.TempDir(), "packages"))
	if err != nil {
		t.Fatal(err)
	}
	pkgStore.SetMaterials(memberdata.NewMaterials(apiFakePackageHolder{fetchErr: &memberdata.NotHeldError{Tried: 2}}))
	st, signer, token := monitorTestToken(t)
	_, modelID, specSource, specName, digest := seedModelWithMissingPackageAsset(t, st)
	h := Router(Deps{
		Store: st, Bus: st.Bus, AuthSigner: signer, Monitor: &fakeMonitorService{},
		CatalogPackages: pkgStore,
		Outside:         OutsideSources{Channel: newTestChannel(t).sources().Channel, Community: publicSources.forTest(t).browser()},
		AgentConnect:    func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) },
	})
	watch := watchLedgers(t)
	body, _ := json.Marshal(map[string]any{
		"source_model_id": modelID,
		"spec_source":     specSource,
		"spec_name":       specName,
		"model_id":        "me/cloned-missing",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/inference-templates/clone", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	// Clone reads documentation (catalog-package) or assets (runtime-asset), both returning MATERIAL_NOT_ON_THIS_MEMBER.
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "5" {
		t.Fatalf("clone missing package = %d Retry-After=%q body=%s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	var payload struct {
		Code   string            `json:"code"`
		Retry  bool              `json:"retry"`
		Params map[string]string `json:"params"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Code != messages.ErrorMaterialNotOnThisMember || !payload.Retry || payload.Params["digest"] != digest {
		t.Fatalf("clone refusal payload = %+v, want digest=%q", payload, digest)
	}
	expectRefusalBeforeWork(t, watch, "POST /api/v1/inference-templates/clone", messages.ErrorMaterialNotOnThisMember)
}

func TestTemplateImportOverwriteMissingCatalogPackageIsRefusalBeforeWork(t *testing.T) {
	pkgStore, err := packages.New(filepath.Join(t.TempDir(), "packages"))
	if err != nil {
		t.Fatal(err)
	}
	pkgStore.SetMaterials(memberdata.NewMaterials(apiFakePackageHolder{fetchErr: &memberdata.NotHeldError{Tried: 2}}))
	st, signer, token := monitorTestToken(t)
	digest := strings.Repeat("d", 64)
	userModel := store.InferenceModel{
		ModelID:       "me/packaged-missing",
		DisplayTitle:  "Packaged Missing",
		Source:        "user",
		ReadmeEN:      "README.en.md",
		PackageDigest: digest,
		Specs: []store.InferenceSpecRow{{
			Source:        "user",
			Name:          "default",
			Scenario:      "balanced",
			Engine:        "vllm",
			Image:         "vllm/vllm-openai:v0.10.0",
			Quantization:  "bf16",
			WeightBytes:   1 << 30,
			WeightSources: `[{"provider":"huggingface","repo_id":"me/packaged-missing"}]`,
			GPUs:          `{"vendor":"nvidia"}`,
			PackageDigest: digest,
		}},
	}
	if err := st.ImportUserInferenceCatalog([]store.InferenceModel{userModel}, true); err != nil {
		t.Fatal(err)
	}
	flatModel, err := inferencecatalog.FromFlatStoreModel(userModel)
	if err != nil {
		t.Fatal(err)
	}
	yamlBytes, err := inferencecatalog.MarshalYAML(inferencecatalog.FlatCatalog{Models: []inferencecatalog.InferenceModel{flatModel}})
	if err != nil {
		t.Fatal(err)
	}

	h := Router(Deps{
		Store: st, Bus: st.Bus, AuthSigner: signer, Monitor: &fakeMonitorService{},
		CatalogPackages: pkgStore,
		Outside:         OutsideSources{Channel: newTestChannel(t).sources().Channel, Community: publicSources.forTest(t).browser()},
		AgentConnect:    func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) },
	})
	watch := watchLedgers(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/inference-templates/import?overwrite=true", bytes.NewReader(yamlBytes))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/x-yaml")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assertMaterialRefusalResponse(t, rec, string(memberdata.ClassCatalogPackage), digest)
	expectRefusalBeforeWork(t, watch, "POST /api/v1/inference-templates/import", messages.ErrorMaterialNotOnThisMember)
}

func TestDeploymentCatalogTemplateExportMissingAssetIsRefusalBeforeWork(t *testing.T) {
	digest := strings.Repeat("f", 64)
	router, _, admin := catalogTemplateRouter(t, &fakeCatalogTemplates{
		err: messages.MaterialNotOnThisMember(string(memberdata.ClassRuntimeAsset), digest),
	})
	watch := watchLedgers(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/deployments/7/catalog-template", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+admin)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	assertMaterialRefusalResponse(t, rec, string(memberdata.ClassRuntimeAsset), digest)
	expectRefusalBeforeWork(t, watch, "POST /api/v1/deployments/{id}/catalog-template", messages.ErrorMaterialNotOnThisMember)
}
