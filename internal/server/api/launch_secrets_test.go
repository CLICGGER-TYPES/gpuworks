package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/aihelper"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The secrets a deployer puts into a deployment: a variable of its
// environment and the engine's key among its arguments.
const (
	launchEnvCanary = "canary-launch-env-5f1c"
	launchKeyCanary = "canary-launch-key-8a2e"
)

// launchWorld is a deployment that holds the two canaries wherever a
// deployment can: its row, its instance's launch, a benchmark run's record
// of that launch.
type launchWorld struct {
	deployment, benchmark uint
	instance              string
}

// addLaunchSecrets creates the deployment as the console does, over the API
// with the rig's login session, on a node of its own.
func addLaunchSecrets(t *testing.T, rig *tokenRig) launchWorld {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	useDefaultImage(t, "vllm", "example/vllm:test")
	node, err := rig.st.RegisterNode("launch-node", store.HashToken("launch-node"), "launch-node")
	must(err)
	must(rig.st.UpdateNodeStatus("launch-node", proto.NodeStatus{
		Sys:  proto.SysInfo{Hostname: "launch-node", Arch: "amd64", GPUVendor: "nvidia", Framework: "cuda", FrameworkVersion: "12.4"},
		GPUs: []proto.GPUInfo{{Index: 0, Name: "NVIDIA H100", Vendor: "nvidia", ArchID: "sm_90", ComputeCapability: "9.0", MemoryTotalBytes: 80 << 30, Healthy: true}},
	}))
	model, err := rig.st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/launch", Revision: "main", Name: "launch", WeightBytes: 20 << 30})
	must(err)
	rec := rig.do(rig.session, http.MethodPost, "/api/v1/deployments", fmt.Sprintf(
		`{"name":"launch","model_id":%d,"engine":"vllm","image":"example/vllm:test","node_uuid":"launch-node","replicas":1,"quick_params":{},`+
			`"extra_args":"--custom-flag x --api-key %s","container_overrides":{"env":{"HF_TOKEN":"%s","LOG_LEVEL":"debug"}}}`,
		model.ID, launchKeyCanary, launchEnvCanary))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	var dep dto.Deployment
	must(json.Unmarshal(rec.Body.Bytes(), &dep))
	w := launchWorld{deployment: dep.ID, instance: "launch-instance"}
	_, err = rig.st.CreateInstance(&store.Instance{UUID: w.instance, DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning,
		Image: "example/vllm:test", GPUIndexes: "[0]", Ports: "[8000]", DesiredStateJSON: fmt.Sprintf(
			`{"launch":{"command_mode":"engine","entrypoint":["vllm"],"argv":["serve","/model","--api-key","%s"],"env":{"HF_TOKEN":"%s","LOG_LEVEL":"debug"},`+
				`"pre_start_argv":["prepare","--hf-token=%s"],"pre_start_script":"export HF_TOKEN=%s","docker_args":["--env","HF_TOKEN=%s"]}}`,
			launchKeyCanary, launchEnvCanary, launchEnvCanary, launchEnvCanary, launchEnvCanary)})
	must(err)
	run, err := rig.st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{
		Name: "launch run", TargetKind: "instance", DeploymentID: dep.ID, InstanceUUID: w.instance, Model: "launch", LoadOrigin: "launch-node", State: "done",
		TargetSnapshot: fmt.Sprintf(`{"engine":"vllm","entrypoint":["vllm"],"argv":["serve","--api-key","%s"]}`, launchKeyCanary),
	}, store.BenchmarkConflictStart)
	must(err)
	w.benchmark = run.ID
	return w
}

// launchCallers are the callers of the launch answers and whether each may
// edit deployments, so reads the secrets.
func launchCallers(rig *tokenRig) []struct {
	name, bearer string
	edits        bool
} {
	return []struct {
		name, bearer string
		edits        bool
	}{
		{"read token", rig.mint("read"), false},
		{"recoverable token", rig.mint("recoverable"), true},
		{"write token", rig.mint("write"), true},
		{"session", rig.session, true},
	}
}

// Every answer that shows a launch shows its secrets to who may edit the
// deployment, exactly as stored, and masked to a read token. A recoverable
// token may PUT the deployment, so it reads them.
//
//	go test ./internal/server/api -run '^TestLaunchSecretsAreMaskedForWhoMayNotEdit$' -count=1
func TestLaunchSecretsAreMaskedForWhoMayNotEdit(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	w := addLaunchSecrets(t, rig)
	// As the wire writes it: encoding/json escapes the angle brackets.
	const masked = `\u003credacted\u003e`
	instance := func(env, key string) []string {
		script := "export HF_TOKEN=" + env
		if env == masked {
			script = masked // a script that sets a secret is masked whole
		}
		return []string{
			`"env":{"HF_TOKEN":"` + env + `","LOG_LEVEL":"debug"}`,
			`"argv":["serve","/model","--api-key","` + key + `"]`,
			`"pre_start_argv":["prepare","--hf-token=` + env + `"]`,
			`"pre_start_script":"` + script + `"`,
			`"docker_args":["--env","HF_TOKEN=` + env + `"]`,
		}
	}
	args := func(_, key string) []string { return []string{`"extra_args":"--custom-flag x --api-key ` + key + `"`} }
	run := func(_, key string) []string {
		return []string{`"argv":["serve","--api-key","` + key + `"]`}
	}
	for _, route := range []struct {
		path string
		want func(env, key string) []string
	}{
		{"/api/v1/instances", instance},
		{"/api/v1/instances?page=1", instance},
		{"/api/v1/instances/" + w.instance, instance},
		{fmt.Sprintf("/api/v1/deployments/%d", w.deployment), func(env, key string) []string { return append(args(env, key), instance(env, key)...) }},
		{"/api/v1/deployments", args},
		{"/api/v1/benchmarks", run},
		{fmt.Sprintf("/api/v1/benchmarks/%d", w.benchmark), run},
	} {
		for _, c := range launchCallers(rig) {
			rec := rig.do(c.bearer, http.MethodGet, route.path, "")
			body := rec.Body.String()
			if rec.Code != http.StatusOK {
				t.Fatalf("%s %s = %d %s", c.name, route.path, rec.Code, body)
			}
			env, key := masked, masked
			if c.edits {
				env, key = launchEnvCanary, launchKeyCanary
			}
			for _, want := range route.want(env, key) {
				if !strings.Contains(body, want) {
					t.Errorf("%s %s lacks %s\n%s", c.name, route.path, want, body)
				}
			}
			if !c.edits && (strings.Contains(body, launchEnvCanary) || strings.Contains(body, launchKeyCanary)) {
				t.Errorf("%s %s hands out a secret\n%s", c.name, route.path, body)
			}
		}
	}
}

// The benchmark report prints the command its target ran with: a read token
// gets no value of a flag that takes several keys.
//
//	go test ./internal/server/api -run '^TestBenchmarkReportMasksEveryKeyOfAFlag$' -count=1
func TestBenchmarkReportMasksEveryKeyOfAFlag(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	run, err := rig.st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{
		Name: "two keys", TargetKind: "external", Model: "m", LoadOrigin: "server", State: "done",
		TargetSnapshot: `{"engine":"vllm","argv":["serve","--api-key","canary-first-key","canary-second-key","--port","8123"]}`,
	}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	read := rig.mint("read")
	for _, format := range []string{"md", "html"} {
		rec := rig.do(read, http.MethodGet, fmt.Sprintf("/api/v1/benchmarks/%d/report?format=%s", run.ID, format), "")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "8123") {
			t.Fatalf("%s report = %d, without the command it ran\n%s", format, rec.Code, rec.Body)
		}
		for _, key := range []string{"canary-first-key", "canary-second-key"} {
			if strings.Contains(rec.Body.String(), key) {
				t.Errorf("the %s report hands a read token %s", format, key)
			}
		}
	}
}

// The draft exists to be edited and sent back, so it is refused to a read
// token rather than masked; a recoverable token, whose scope may send it
// back, reads it whole.
//
//	go test ./internal/server/api -run '^TestDeploymentDraftNeedsAScopeThatEdits$' -count=1
func TestDeploymentDraftNeedsAScopeThatEdits(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	w := addLaunchSecrets(t, rig)
	path := fmt.Sprintf("/api/v1/deployments/%d", w.deployment)
	for _, c := range launchCallers(rig) {
		rec := rig.do(c.bearer, http.MethodGet, path+"/draft", "")
		if !c.edits {
			if rec.Code != http.StatusForbidden || codeOfBody(rec) != ErrorPlatformTokenReadOnly {
				t.Errorf("%s draft = %d %s", c.name, rec.Code, rec.Body)
			}
			continue
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("%s draft = %d %s", c.name, rec.Code, rec.Body)
		}
		for _, want := range []string{`"HF_TOKEN":"` + launchEnvCanary + `"`, `"extra_args":"--custom-flag x --api-key ` + launchKeyCanary + `"`} {
			if !strings.Contains(rec.Body.String(), want) {
				t.Errorf("%s draft lacks %s\n%s", c.name, want, rec.Body)
			}
		}
		// The draft goes back unchanged with the same token.
		var draft dto.DeploymentDraft
		if err := json.Unmarshal(rec.Body.Bytes(), &draft); err != nil {
			t.Fatal(err)
		}
		edit, err := json.Marshal(dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision})
		if err != nil {
			t.Fatal(err)
		}
		if back := rig.do(c.bearer, http.MethodPut, path, string(edit)); back.Code != http.StatusOK {
			t.Errorf("%s sending the draft back = %d %s", c.name, back.Code, back.Body)
		}
	}
}

// The draft writes nothing, so a store that refuses its read during a leader
// change is answered as a refusal to send again, not as an edit whose outcome
// is unknown.
//
//	go test ./internal/server/api -run '^TestDeploymentDraftRefusedByTheStoreStaysRetryable$' -count=1
func TestDeploymentDraftRefusedByTheStoreStaysRetryable(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	w := addLaunchSecrets(t, rig)
	refused := 0
	name := "test:" + t.Name()
	db := rig.st.ReadDB() // the pool the draft reads the deployment through
	if err := db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == "deployments" {
			refused++
			_ = tx.AddError(storeLeaderChanging())
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(name) })
	rec := rig.do(rig.session, http.MethodGet, fmt.Sprintf("/api/v1/deployments/%d/draft", w.deployment), "")
	var answer refusalAnswerBody
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	if refused == 0 || rec.Code != http.StatusServiceUnavailable || answer.Code != messages.ErrorClusterLeaderChanging || answer.Retry == nil || !*answer.Retry {
		t.Fatalf("refused %d reads, draft = %d %s; want a retryable 503 %s", refused, rec.Code, rec.Body, messages.ErrorClusterLeaderChanging)
	}
}

// The dry run of an edit is a read, and a refused base_revision names the
// current one, so a read token can ask for a plan: what the plan says of a
// field that holds a secret has no value on either side.
//
//	go test ./internal/server/api -run '^TestEditPlanMasksStoredSecrets$' -count=1
func TestEditPlanMasksStoredSecrets(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	w := addLaunchSecrets(t, rig)
	path := fmt.Sprintf("/api/v1/deployments/%d", w.deployment)
	var draft dto.DeploymentDraft
	if err := json.Unmarshal(rig.do(rig.session, http.MethodGet, path+"/draft", "").Body.Bytes(), &draft); err != nil {
		t.Fatal(err)
	}
	draft.Deployment.ExtraArgs = "--custom-flag y"
	edit, err := json.Marshal(dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range launchCallers(rig) {
		rec := rig.do(c.bearer, http.MethodPut, path+"?dry_run=1", string(edit))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s dry run = %d %s", c.name, rec.Code, rec.Body)
		}
		var got *dto.DeploymentChange
		for _, change := range decodePlan(t, rec.Body.String()).Changes {
			if change.Field == "extra_args" {
				got = &change
			}
		}
		want := dto.DeploymentChange{Field: "extra_args", Layer: dto.DeploymentChangeRestart, Masked: true}
		if c.edits {
			want.From, want.To, want.Masked = "--custom-flag x --api-key "+launchKeyCanary, "--custom-flag y", false
		}
		if got == nil || *got != want {
			t.Errorf("%s: change = %+v, want %+v", c.name, got, want)
		}
		if !c.edits && strings.Contains(rec.Body.String(), launchKeyCanary) {
			t.Errorf("%s: the plan hands out the key: %s", c.name, rec.Body)
		}
	}
}

// maskChanges leaves a field with no secret as it is, and hides a container
// override whatever it holds.
func TestMaskChangesHidesOnlyWhatMayHoldASecret(t *testing.T) {
	changes := []dto.DeploymentChange{
		{Field: "extra_args", From: "--seed 1", To: "--seed 2"},
		{Field: "quick_params.max_model_len", From: "1", To: "2"},
		{Field: "quick_params.api_key", From: "", To: "k"},
		{Field: "container_overrides.cmd_display", From: "a", To: "b"},
		{Field: "replicas", From: "1", To: "2"},
	}
	maskChanges(changes)
	want := []dto.DeploymentChange{
		{Field: "extra_args", From: "--seed 1", To: "--seed 2"},
		{Field: "quick_params.max_model_len", From: "1", To: "2"},
		{Field: "quick_params.api_key", Masked: true},
		{Field: "container_overrides.cmd_display", Masked: true},
		{Field: "replicas", From: "1", To: "2"},
	}
	if !slices.Equal(changes, want) {
		t.Fatalf("changes = %+v\nwant %+v", changes, want)
	}
}

// An export that names environment values is refused to a read token before
// anything is exported; one that names none stays open to it, with the
// launch arguments redacted.
//
//	go test ./internal/server/api -run '^TestCatalogTemplateExportOfEnvValuesNeedsAScopeThatEdits$' -count=1
func TestCatalogTemplateExportOfEnvValuesNeedsAScopeThatEdits(t *testing.T) {
	exporter := &fakeCatalogTemplates{}
	rig := newTokenRig(t, func(d *Deps) { d.CatalogTemplates = exporter })
	t.Cleanup(func() { _ = rig.st.Close() })
	w := addLaunchSecrets(t, rig)
	path := fmt.Sprintf("/api/v1/deployments/%d/catalog-template", w.deployment)
	for _, c := range launchCallers(rig) {
		exporter.calls = nil
		named := rig.do(c.bearer, http.MethodPost, path, `{"include_env":["HF_TOKEN"]}`)
		plain := rig.do(c.bearer, http.MethodPost, path, `{"include_env":[]}`)
		if plain.Code != http.StatusOK {
			t.Errorf("%s export without env = %d %s", c.name, plain.Code, plain.Body)
		}
		want := []string{fmt.Sprintf("%d [HF_TOKEN]", w.deployment), fmt.Sprintf("%d []", w.deployment)}
		if c.edits {
			if named.Code != http.StatusOK {
				t.Errorf("%s export with env = %d %s", c.name, named.Code, named.Body)
			}
		} else {
			want = []string{fmt.Sprintf("%d [] redacted", w.deployment)}
			if named.Code != http.StatusForbidden || codeOfBody(named) != ErrorPlatformTokenReadOnly {
				t.Errorf("%s export with env = %d %s", c.name, named.Code, named.Body)
			}
		}
		if !slices.Equal(exporter.calls, want) {
			t.Errorf("%s: exporter calls = %q, want %q", c.name, exporter.calls, want)
		}
	}
}

// An MCP tool's request is the assistant's read, so naming environment values
// is refused with a code that says so even to a write token, which reads them
// over the REST API; the export without them works through MCP too.
//
//	go test ./internal/server/api -run '^TestCatalogTemplateExportThroughTheAssistantRefusesEnvValues$' -count=1
func TestCatalogTemplateExportThroughTheAssistantRefusesEnvValues(t *testing.T) {
	exporter := &fakeCatalogTemplates{}
	rig := newTokenRig(t, func(d *Deps) { d.CatalogTemplates = exporter })
	t.Cleanup(func() { _ = rig.st.Close() })
	w := addLaunchSecrets(t, rig)
	a := &apiHandlers{mux: rig.h.(*chi.Mux), d: rig.deps}
	ask := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", nil)
	ask.Header.Set("Authorization", "Bearer "+rig.mint("write"))
	writer := a.apiReaderFor(ask).(aihelper.APIWriter)
	path := fmt.Sprintf("/api/v1/deployments/%d/catalog-template", w.deployment)

	named, err := writer.Send(context.Background(), http.MethodPost, path, nil, []byte(`{"include_env":["LOG_LEVEL"]}`))
	if err != nil {
		t.Fatal(err)
	}
	var refusal struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(named.Body, &refusal); err != nil {
		t.Fatal(err)
	}
	if named.Status != http.StatusForbidden || refusal.Code != ErrorAssistantLaunchSecretsRefused || len(exporter.calls) != 0 {
		t.Errorf("export with env = %d %s, exporter calls %q", named.Status, named.Body, exporter.calls)
	}
	plain, err := writer.Send(context.Background(), http.MethodPost, path, nil, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{fmt.Sprintf("%d [] redacted", w.deployment)}; plain.Status != http.StatusOK || !slices.Equal(exporter.calls, want) {
		t.Errorf("export without env = %d %s, exporter calls %q, want %q", plain.Status, plain.Body, exporter.calls, want)
	}
}

// bundleKept is a server that keeps one finished diagnostics collection, the
// file at path.
type bundleKept struct {
	Diagnostics
	path string
}

func (b bundleKept) OpenBundle(id string) (*os.File, diagnostics.Bundle, error) {
	f, err := os.Open(b.path)
	return f, diagnostics.Bundle{ID: id, State: "ready", CreatedAt: time.Now().UTC()}, err
}

// A kept diagnostics collection may hold a launch as it is stored, so a read
// token does not download it; its state stays open to the token
// (TestRouteEffectReadsPreviewQueriesAndFailsClosed).
//
//	go test ./internal/server/api -run '^TestDiagnosticsDownloadNeedsAScopeThatEdits$' -count=1
func TestDiagnosticsDownloadNeedsAScopeThatEdits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kept.tar.gz")
	if err := os.WriteFile(path, []byte(launchKeyCanary), 0o600); err != nil {
		t.Fatal(err)
	}
	rig := newTokenRig(t, func(d *Deps) { d.Diagnostics = bundleKept{path: path} })
	t.Cleanup(func() { _ = rig.st.Close() })
	for _, c := range launchCallers(rig) {
		rec := rig.do(c.bearer, http.MethodGet, "/api/v1/diagnostics/bundles/kept/download", "")
		if c.edits {
			if rec.Code != http.StatusOK || rec.Body.String() != launchKeyCanary {
				t.Errorf("%s download = %d %s", c.name, rec.Code, rec.Body)
			}
			continue
		}
		if rec.Code != http.StatusForbidden || codeOfBody(rec) != ErrorPlatformTokenReadOnly {
			t.Errorf("%s download = %d %s", c.name, rec.Code, rec.Body)
		}
	}
}

// The rule is the account's as well as the token's: a signed-in member whom
// the action restrictions leave only reads gets the masked answer, and so
// does the assistant reading for an administrator.
func TestReadsLaunchSecretsAsksTheActionAndTheReader(t *testing.T) {
	a := &apiHandlers{}
	restrictions := auth.NewActionRestrictions([]auth.RestrictionRow{{TenantID: 1, UserID: 7, Allow: []string{"deployments.read", "instances.read"}}})
	admin := requestAs(http.MethodGet, auth.Claims{UserID: 1, Role: auth.RoleAdmin, TenantID: 1})
	for _, c := range []struct {
		name string
		r    *http.Request
		want bool
	}{
		{"member", requestAs(http.MethodGet, auth.Claims{UserID: 8, Role: "user", TenantID: 1, Restrictions: restrictions}), true},
		{"member restricted to reads", requestAs(http.MethodGet, auth.Claims{UserID: 7, Role: "user", TenantID: 1, Restrictions: restrictions}), false},
		{"administrator", admin, true},
		{"assistant for an administrator", admin.WithContext(context.WithValue(admin.Context(), assistantReadKey{}, true)), false},
	} {
		if got := a.readsLaunchSecrets(c.r); got != c.want {
			t.Errorf("%s reads launch secrets = %v, want %v", c.name, got, c.want)
		}
		rec := httptest.NewRecorder()
		if got := a.requireLaunchSecrets(rec, c.r); got != c.want {
			t.Errorf("%s: requireLaunchSecrets = %v (%d %s), want %v", c.name, got, rec.Code, rec.Body, c.want)
		}
	}
}

// A snapshot with no secret keeps its bytes, and a key this build does not
// know stays.
func TestMaskTargetSnapshot(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{``, ``},
		{`{"argv": ["serve"], "later": 1}`, `{"argv": ["serve"], "later": 1}`},
		{`{"later":1,"argv":["--api-key","a","b","--port","1"]}`, `{"argv":["--api-key","\u003credacted\u003e","\u003credacted\u003e","--port","1"],"later":1}`},
		{`{"env":{"HF_TOKEN":"a","K":"v"}}`, `{"env":{"HF_TOKEN":"\u003credacted\u003e","K":"v"}}`},
	} {
		if got := string(maskTargetSnapshot(json.RawMessage(c.in))); got != c.want {
			t.Errorf("mask %s = %s, want %s", c.in, got, c.want)
		}
	}
}
