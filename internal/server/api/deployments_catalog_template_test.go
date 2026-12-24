package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// fakeCatalogTemplates answers like the app's exporter: a fixed export, or
// the error it is told to return, and records what it was asked.
type fakeCatalogTemplates struct {
	out   dto.CatalogTemplateExport
	err   error
	calls []string
}

func (f *fakeCatalogTemplates) Export(_ context.Context, id uint, includeEnv []string, redactSecrets, readsTemplates bool) (dto.CatalogTemplateExport, error) {
	call := fmt.Sprintf("%d %v", id, includeEnv)
	if redactSecrets {
		call += " redacted"
	}
	if !readsTemplates {
		call += " without templates"
	}
	f.calls = append(f.calls, call)
	return f.out, f.err
}

func catalogTemplateRouter(t *testing.T, exporter CatalogTemplates) (http.Handler, string, string) {
	t.Helper()
	return catalogTemplateRouterWithSnapshot(t, exporter, "")
}

func catalogTemplateRouterWithSnapshot(t *testing.T, exporter CatalogTemplates, snapshot string) (http.Handler, string, string) {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	signer, member := roleTestToken(t, st, "member")
	_, admin := roleTestToken(t, st, "admin")
	// The handler reads the deployment in the caller's tenant before the
	// exporter does (ADR 0099 decision 6), so deployment 7 is a row. A test
	// that builds the router twice opens the same database again.
	if _, err := st.InTenant(store.DefaultTenantID).Deployment(7); errors.Is(err, store.ErrNotFound) {
		if _, err := createDeployment(st, &store.Deployment{ID: 7, Name: "exported", ServedName: "exported", CatalogSelectionSnapshot: snapshot}); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	return Router(Deps{Store: st, AuthSigner: signer, CatalogTemplates: exporter}), member, admin
}

func callRouter(t *testing.T, router http.Handler, token, method, path, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func TestCatalogTemplateExportWire(t *testing.T) {
	exporter := &fakeCatalogTemplates{out: dto.CatalogTemplateExport{
		ModelID: "allenai/olmo-2-0425-1b-instruct", SpecName: "vllm-1xnvidia-h20-d7", YAML: "models: []\n",
		Verified: true, Saveable: true,
		Checks: []dto.CatalogTemplateCheck{{ID: "operation_reply", Operation: "openai.chat", Status: proto.CheckPass, Code: messages.CheckTemplateOperationAnswered,
			Params: dto.CatalogTemplateCheckParams{Operation: "openai.chat", Endpoint: "/v1/chat/completions", HTTPStatus: 200}, Message: "openai.chat answered with HTTP 200"}},
		Notes:       []messages.Warning{messages.NewWarning("verified_on", map[string]any{"gpu": "NVIDIA H20", "count": 1})},
		ExcludedEnv: []string{"HF_TOKEN"}, Evidence: "record",
	}}
	router, member, _ := catalogTemplateRouter(t, exporter)
	if code, _ := callRouter(t, router, "", http.MethodPost, "/api/v1/deployments/7/catalog-template", ""); code != http.StatusUnauthorized {
		t.Fatalf("anonymous = %d, want 401", code)
	}
	// Any signed-in user may export: saving is the import, which is not.
	code, body := callRouter(t, router, member, http.MethodPost, "/api/v1/deployments/7/catalog-template", `{"include_env":["LOG"]}`)
	if code != http.StatusOK {
		t.Fatalf("member export = %d %s", code, body)
	}
	want := `{"model_id":"allenai/olmo-2-0425-1b-instruct","spec_name":"vllm-1xnvidia-h20-d7","yaml":"models: []\n","verified":true,"saveable":true,` +
		`"checks":[{"id":"operation_reply","operation":"openai.chat","status":"pass","code":"TEMPLATE_OPERATION_ANSWERED",` +
		`"params":{"operation":"openai.chat","endpoint":"/v1/chat/completions","http_status":200},"message":"openai.chat answered with HTTP 200"}],` +
		`"notes":[{"code":"verified_on","params":{"count":1,"gpu":"NVIDIA H20"}}],"excluded_env":["HF_TOKEN"],"evidence":"record"}`
	if strings.TrimSpace(body) != want {
		t.Fatalf("wire =\n%s\nwant\n%s", strings.TrimSpace(body), want)
	}
	if !slices.Equal(exporter.calls, []string{"7 [LOG]"}) {
		t.Fatalf("calls = %q", exporter.calls)
	}
	// No body is the same as no env to keep.
	if code, _ := callRouter(t, router, member, http.MethodPost, "/api/v1/deployments/7/catalog-template", ""); code != http.StatusOK || exporter.calls[1] != "7 []" {
		t.Fatalf("empty body = %d calls %q", code, exporter.calls)
	}
}

func TestCatalogTemplateExportWireKeysRoundTrip(t *testing.T) {
	encoded, err := json.Marshal(dto.CatalogTemplateExport{Checks: []dto.CatalogTemplateCheck{{
		ID: "operation_reply", Operation: "openai.video.generate", Status: proto.CheckSkip, Code: messages.CheckTemplateOperationNotProbed,
		Params: dto.CatalogTemplateCheckParams{Operation: "openai.video.generate"}, Message: "no test request is sent for openai.video.generate",
	}, {
		ID: "operation_reply", Operation: "openai.chat", Status: proto.CheckFail, Code: messages.CheckTemplateOperationHTTPError,
		Params: dto.CatalogTemplateCheckParams{Operation: "openai.chat", HTTPStatus: 503}, Message: "openai.chat answered with HTTP 503", Evidence: "engine busy",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(wire))
	for key := range wire {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if want := []string{"checks", "evidence", "excluded_env", "model_id", "notes", "saveable", "spec_name", "verified", "yaml"}; !slices.Equal(keys, want) {
		t.Fatalf("keys = %q, want %q", keys, want)
	}
	// An operation without a request is skipped with a code saying why; a
	// failed one keeps what the gateway answered as evidence, not message.
	want := `[{"id":"operation_reply","operation":"openai.video.generate","status":"skip","code":"TEMPLATE_OPERATION_NOT_PROBED",` +
		`"params":{"operation":"openai.video.generate"},"message":"no test request is sent for openai.video.generate"},` +
		`{"id":"operation_reply","operation":"openai.chat","status":"fail","code":"TEMPLATE_OPERATION_HTTP_ERROR",` +
		`"params":{"operation":"openai.chat","http_status":503},"message":"openai.chat answered with HTTP 503","evidence":"engine busy"}]`
	if got := string(wire["checks"]); got != want {
		t.Fatalf("checks = %s\nwant     %s", got, want)
	}
	var back dto.CatalogTemplateExport
	if err := json.Unmarshal(encoded, &back); err != nil {
		t.Fatal(err)
	}
	again, err := json.Marshal(back.Checks)
	if err != nil || string(again) != want {
		t.Fatalf("round trip = %s %v", again, err)
	}
	for _, key := range []string{`"tested":`, `"passed":`} {
		if strings.Contains(string(wire["checks"]), key) {
			t.Fatalf("old key %s on the wire", key)
		}
	}
}

func TestCatalogTemplateExportErrors(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"unknown deployment", store.ErrNotFound, http.StatusNotFound, messages.ErrorNotFound},
		{"not exportable", messages.NewProductError(messages.ErrorTemplateExportUnavailable, "x", map[string]any{"reason": "not_running"}), http.StatusConflict, messages.ErrorTemplateExportUnavailable},
		{"command not reproducible", messages.NewProductError(deploy.ErrorLaunchNotExportable, "x", map[string]any{"engine": "vllm"}), http.StatusConflict, deploy.ErrorLaunchNotExportable},
		{"store failure", fmt.Errorf("disk I/O error"), http.StatusInternalServerError, messages.ErrorInternal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router, member, _ := catalogTemplateRouter(t, &fakeCatalogTemplates{err: tc.err})
			code, body := callRouter(t, router, member, http.MethodPost, "/api/v1/deployments/7/catalog-template", "")
			if code != tc.status {
				t.Fatalf("status = %d %s, want %d", code, body, tc.status)
			}
			var wire struct {
				Code string `json:"code"`
			}
			_ = json.Unmarshal([]byte(body), &wire)
			if wire.Code != tc.code {
				t.Fatalf("code = %q, want %q", wire.Code, tc.code)
			}
		})
	}
	exporter := &fakeCatalogTemplates{}
	router, member, _ := catalogTemplateRouter(t, exporter)
	if code, _ := callRouter(t, router, member, http.MethodGet, "/api/v1/deployments/7/catalog-template", ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d, want 405", code)
	}
	if code, _ := callRouter(t, router, member, http.MethodPost, "/api/v1/deployments/7/catalog-template", `{"include_env":`); code != http.StatusBadRequest {
		t.Fatalf("malformed body = %d, want 400", code)
	}
	if len(exporter.calls) != 0 {
		t.Fatalf("a malformed request reached the exporter: %q", exporter.calls)
	}
	unwired, member, _ := catalogTemplateRouter(t, nil)
	if code, _ := callRouter(t, unwired, member, http.MethodPost, "/api/v1/deployments/7/catalog-template", ""); code != http.StatusNotFound {
		t.Fatalf("no exporter = %d, want 404", code)
	}
}

// Cloning a template writes a user spec into the shared catalog, as import
// does, so it is an administrator's action too.
func TestInferenceTemplateCloneRequiresAdministrator(t *testing.T) {
	router, member, admin := catalogTemplateRouter(t, nil)
	body := `{"source_model_id":"no/such-model"}`
	if code, resp := callRouter(t, router, member, http.MethodPost, "/api/v1/inference-templates/clone", body); code != http.StatusForbidden || !strings.Contains(resp, ErrorAdministratorRequired) {
		t.Fatalf("member clone = %d %s, want 403 %s", code, resp, ErrorAdministratorRequired)
	}
	if code, resp := callRouter(t, router, admin, http.MethodPost, "/api/v1/inference-templates/clone", body); code == http.StatusForbidden || code == http.StatusUnauthorized {
		t.Fatalf("admin clone = %d %s, want the handler to answer", code, resp)
	}
}

func TestInferenceTemplateDeleteRequiresAdministrator(t *testing.T) {
	router, member, admin := catalogTemplateRouter(t, nil)
	const path = "/api/v1/inference-templates?model_id=no%2Fsuch-model"
	for _, tc := range []struct {
		role, token string
		status      int
	}{
		{"anonymous", "", http.StatusUnauthorized},
		{"member", member, http.StatusForbidden},
		{"admin", admin, http.StatusNotFound},
	} {
		code, body := callRouter(t, router, tc.token, http.MethodDelete, path, "")
		if code != tc.status {
			t.Errorf("%s delete = %d %s, want %d", tc.role, code, body, tc.status)
		}
	}
}

func TestCatalogTemplateAttachmentRequiresTemplateManagement(t *testing.T) {
	exporter := &fakeCatalogTemplates{out: dto.CatalogTemplateExport{Package: []byte("package")}}
	// As persisted by deploy.CatalogSelection.Encode for an attached file.
	router, member, admin := catalogTemplateRouterWithSnapshot(t, exporter, `{"runtime_assets":[{"file":"init.py"}]}`)
	const path = "/api/v1/deployments/7/catalog-template"
	if code, body := callRouter(t, router, member, http.MethodPost, path, "{}"); code != http.StatusForbidden || strings.Contains(body, "package_base64") {
		t.Fatalf("unexpected member response %d", code)
	}
	if len(exporter.calls) != 0 {
		t.Fatal("member triggered a probe before authorization")
	}
	code, body := callRouter(t, router, admin, http.MethodPost, path, "{}")
	var out dto.CatalogTemplateExport
	if code != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil || string(out.Package) != "package" {
		t.Fatalf("admin export %d", code)
	}
	// Pin the public key and the padded base64 encoding independently of
	// the Go field tag used to decode the response above.
	var wire map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &wire); err != nil || string(wire["package_base64"]) != `"cGFja2FnZQ=="` {
		t.Fatalf("attachment wire value = %s, error = %v", wire["package_base64"], err)
	}
}

func TestCatalogTemplateChecksPackageAfterSnapshotChanges(t *testing.T) {
	// The second read sees a package that the first snapshot did not have.
	exporter := &fakeCatalogTemplates{out: dto.CatalogTemplateExport{Package: []byte("package")}}
	router, member, _ := catalogTemplateRouter(t, exporter)
	code, body := callRouter(t, router, member, http.MethodPost, "/api/v1/deployments/7/catalog-template", "{}")
	if code != http.StatusForbidden || len(exporter.calls) != 1 || strings.Contains(body, "package_base64") {
		t.Fatalf("unexpected member response %d, calls %d", code, len(exporter.calls))
	}
}

func TestCatalogTemplateUnreadableSnapshotDoesNotStartExport(t *testing.T) {
	exporter := &fakeCatalogTemplates{}
	router, member, _ := catalogTemplateRouterWithSnapshot(t, exporter, `{"runtime_assets":`)
	code, _ := callRouter(t, router, member, http.MethodPost, "/api/v1/deployments/7/catalog-template", "{}")
	if code != http.StatusInternalServerError || len(exporter.calls) != 0 {
		t.Fatalf("invalid selection: response %d, calls %d", code, len(exporter.calls))
	}
}

// A deployment whose template is gone, or is another account's private copy,
// is still there: the export answers, with the exporter's own refusal or as a
// preview nobody may save.
func TestCatalogTemplateExportWithoutReadableProvenance(t *testing.T) {
	exporter := &fakeCatalogTemplates{err: messages.NewProductError(messages.ErrorTemplateExportUnavailable, "the source template is gone", map[string]any{"reason": "template_missing"})}
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	signer, admin := roleTestToken(t, st, "admin")
	rel, _, err := st.StoreCommunitySpec(store.VerifiedCommunitySpec{
		HubID: "hub", PlanID: "P1", ReleaseID: "R1", Version: "1", PublisherID: "author", PublisherKind: "individual",
		ManifestSHA: "manifest", ReceivedFileSHA: "file", Manifest: []byte("signed"),
		Model: store.InferenceModel{ModelID: "org/market", Source: "user", Specs: []store.InferenceSpecRow{{Name: "plan", Source: "user", Engine: "vllm", Quantization: "bf16", Image: "vllm:1", WeightSources: "[]", GPUs: "{}"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ImportUserInferenceCatalog([]store.InferenceModel{{ModelID: "org/private", Specs: []store.InferenceSpecRow{{Name: "mine", Engine: "vllm", Quantization: "bf16", Image: "vllm:1", WeightSources: "[]", GPUs: "{}"}}}}, false); err != nil {
		t.Fatal(err)
	}
	private, err := st.InferenceModelByModelID("org/private")
	if err != nil {
		t.Fatal(err)
	}
	// Account 9999 is not the caller.
	if err := st.DB().Create(&store.PrivateOrigin{TenantID: store.DefaultTenantID, OwnerAccountID: 9999, PrivateID: private.Specs[0].ID, LocalReleaseID: rel.ID, ConfigSHA: "sha"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, dep := range []*store.Deployment{
		{ID: 7, Name: "gone", ServedName: "gone", TemplateID: 4242, TemplateSpecSource: "user", TemplateSpecName: "gone"},
		{ID: 8, Name: "theirs", ServedName: "theirs", TemplateID: private.ID, TemplateSpecSource: "user", TemplateSpecName: "mine"},
	} {
		if _, err := createDeployment(st, dep); err != nil {
			t.Fatal(err)
		}
	}
	router := Router(Deps{Store: st, AuthSigner: signer, CatalogTemplates: exporter})
	code, body := callRouter(t, router, admin, http.MethodPost, "/api/v1/deployments/7/catalog-template", "")
	if code != http.StatusConflict || !strings.Contains(body, "template_missing") {
		t.Fatalf("template gone = %d %s, want 409 template_missing", code, body)
	}
	exporter.err, exporter.out = nil, dto.CatalogTemplateExport{ModelID: "org/private", YAML: "models: []\n", Verified: true, Saveable: true, SaveDigest: "digest"}
	code, body = callRouter(t, router, admin, http.MethodPost, "/api/v1/deployments/8/catalog-template", "")
	var out dto.CatalogTemplateExport
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	if code != http.StatusOK || !out.Managed || out.Saveable || out.SaveToken != "" || out.YAML == "" {
		t.Fatalf("another account's copy = %d %s, want a read-only preview", code, body)
	}
	if code, _ := callRouter(t, router, admin, http.MethodPost, "/api/v1/deployments/99/catalog-template", ""); code != http.StatusNotFound {
		t.Fatalf("missing deployment = %d, want 404", code)
	}
}
