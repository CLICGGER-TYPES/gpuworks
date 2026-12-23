package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestTenantContainer|TestTenantTemplate' ./internal/server/api/

// tenantRig serves the whole router over st, with a session of the default
// tenant's administrator; tenantSession signs in accounts of tenant 2.
func tenantRig(t *testing.T, st *store.Store, with ...func(*Deps)) *tokenRig {
	t.Helper()
	signer, err := auth.NewTokenSigner("tenant-host-access-test", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	session, err := managementSessionTestToken(t, st, signer, auth.Claims{UserID: 1, Username: "admin", Role: auth.RoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	deps := Deps{AuthSigner: signer, Store: st}
	for _, f := range with {
		f(&deps)
	}
	return &tokenRig{t: t, h: Router(deps), st: st, signer: signer, session: session, deps: deps}
}

// hostAccessCases are container options that name the node, each with the
// refusal an account outside the default tenant reads and the field it is
// reported on. byDefault says the default tenant may write it while
// container_host_access is off.
var hostAccessCases = []struct {
	name, overrides, field, code string
	params                       map[string]any
	byDefault                    bool
}{
	{"data mount", `{"extra_mounts":[{"host_path":"/data/cache","container_path":"/cache"}]}`, "container_mount_rows", "MOUNT_HOST_PATH_TENANT_REFUSED", map[string]any{"host_path": "/data/cache"}, true},
	{"home mount", `{"extra_mounts":[{"host_path":"/home/x","container_path":"/cache","read_only":true}]}`, "container_mount_rows", "MOUNT_HOST_PATH_TENANT_REFUSED", map[string]any{"host_path": "/home/x"}, true},
	{"models directory", `{"extra_mounts":[{"host_path":"/opt/gpuworks/models","container_path":"/all"}]}`, "container_mount_rows", "MOUNT_HOST_PATH_TENANT_REFUSED", map[string]any{"host_path": "/opt/gpuworks/models"}, true},
	{"protected mount", `{"extra_mounts":[{"host_path":"/etc","container_path":"/host-etc"}]}`, "container_mount_rows", "MOUNT_HOST_PATH_TENANT_REFUSED", map[string]any{"host_path": "/etc"}, false},
	{"named volume", `{"extra_mounts":[{"volume":"shared-cache","container_path":"/cache"}]}`, "container_mount_rows", "MOUNT_VOLUME_TENANT_REFUSED", map[string]any{"volume": "shared-cache"}, true},
	{"privileged", `{"docker_args":["--privileged"]}`, "container_docker_args", "DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED", map[string]any{"arg": "--privileged", "option": "--privileged"}, false},
	{"host path argument", `{"docker_args":["--log-opt","syslog-tls-key=/srv/key.pem"]}`, "container_docker_args", "DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED", map[string]any{"arg": "--log-opt", "option": "--log-opt"}, true},
	{"relative host path argument", `{"docker_args":["--log-opt=syslog-tls-cert=certs/x.pem"]}`, "container_docker_args", "DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED", map[string]any{"arg": "--log-opt=syslog-tls-cert=certs/x.pem", "option": "--log-opt"}, true},
	{"ulimit", `{"docker_args":["--ulimit=nofile=65536"]}`, "container_docker_args", "DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED", map[string]any{"arg": "--ulimit=nofile=65536", "option": "--ulimit"}, true},
	{"security option", `{"docker_args":["--security-opt=no-new-privileges"]}`, "container_docker_args", "DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED", map[string]any{"arg": "--security-opt=no-new-privileges", "option": "--security-opt"}, true},
	{"host device limit", `{"docker_args":["--device-read-bps=/dev/sda:1mb"]}`, "container_docker_args", "DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED", map[string]any{"arg": "--device-read-bps=/dev/sda:1mb", "option": "--device-read-bps"}, true},
	{"another image", `{"docker_args":["docker.io/someone/tool"]}`, "container_docker_args", "DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED", map[string]any{"arg": "docker.io/someone/tool", "option": "docker.io/someone/tool"}, false},
	{"device switch", `{"env":{"NVIDIA_MOFED":"enabled"}}`, "container_env_rows", "ENV_HOST_ACCESS_TENANT_REFUSED", map[string]any{"key": "NVIDIA_MOFED"}, false},
	{"platform-owned key", `{"env":{"ASCEND_VNPU_SPECS":"vir01"}}`, "container_env_rows", "ENV_PLATFORM_OWNED_REFUSED", map[string]any{"key": "ASCEND_VNPU_SPECS"}, false},
}

// An account outside the default tenant, administrator or member, writes no
// host path, named volume or host access in a deployment's own container
// options, with container_host_access off and on: evaluation reports each on
// its field and create answers 400 with the same code and params, and writes
// nothing. The default tenant's administrator gets the answers of ADR 0129's
// setting. A registered model mounted by id and options that stay inside the
// container are accepted from everyone.
func TestTenantContainerOptionsNameNoHostPath(t *testing.T) {
	_, st := automaticPlacementFixture(t)
	modelID := automaticPlacementModel(t, st)
	draft, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/draft", Revision: "main", Name: "draft", WeightBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	rig := tenantRig(t, st)
	callers := map[string]string{
		"administrator": tenantSession(t, rig, 2, "t2-admin", auth.RoleAdmin),
		"member":        tenantSession(t, rig, 2, "t2-member", "user"),
	}
	request := func(name, overrides string) string {
		return fmt.Sprintf(`{"name":%q,"served_name":%q,"model_id":%d,"engine":"vllm","image":"example/vllm:test","node_uuid":"auto-big","quick_params":{},"container_overrides":%s}`, name, name, modelID, overrides)
	}
	type answer struct {
		Code   string           `json:"code"`
		Params map[string]any   `json:"params"`
		Errors []dto.FieldError `json:"errors"`
	}
	send := func(bearer, path, body string) (int, answer, string) {
		t.Helper()
		rec := rig.do(bearer, http.MethodPost, path, body)
		var out answer
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s = %d %s: %v", path, rec.Code, rec.Body, err)
		}
		return rec.Code, out, rec.Body.String()
	}
	for _, allowed := range []bool{false, true} {
		if err := st.SetSecurityPolicy(store.SecurityPolicy{ContainerHostAccess: allowed}); err != nil {
			t.Fatal(err)
		}
		for i, c := range hostAccessCases {
			for role, bearer := range callers {
				at := fmt.Sprintf("setting %v, tenant 2 %s, %s", allowed, role, c.name)
				code, got, raw := send(bearer, "/api/v1/evaluate", request("refused", c.overrides))
				if code != http.StatusOK || len(got.Errors) != 1 || got.Errors[0].Field != c.field || got.Errors[0].Code != c.code || fmt.Sprint(got.Errors[0].Params) != fmt.Sprint(c.params) {
					t.Errorf("%s: evaluate = %d %s, want one %s %v on %s", at, code, raw, c.code, c.params, c.field)
				}
				code, got, raw = send(bearer, "/api/v1/deployments", request("refused", c.overrides))
				if code != http.StatusBadRequest || got.Code != c.code || fmt.Sprint(got.Params) != fmt.Sprint(c.params) {
					t.Errorf("%s: create = %d %s, want 400 %s %v", at, code, raw, c.code, c.params)
				}
			}
			// The default tenant: accepted when the item is not host access
			// to it, else as the setting says, never by a tenant code.
			// An argument that is no option is refused whatever it says.
			accepted := c.byDefault || (allowed && c.code != "ENV_PLATFORM_OWNED_REFUSED" && c.name != "another image")
			code, got, raw := send(rig.session, "/api/v1/evaluate", request("evaluated", c.overrides))
			if code != http.StatusOK || (len(got.Errors) == 0) != accepted || strings.Contains(raw, "TENANT_REFUSED") {
				t.Errorf("setting %v, default tenant, %s: evaluate = %d %s, want accepted %v", allowed, c.name, code, raw, accepted)
			}
			want := http.StatusBadRequest
			if accepted {
				want = http.StatusCreated
			}
			if code, _, raw := send(rig.session, "/api/v1/deployments", request(fmt.Sprintf("default-%v-%d", allowed, i), c.overrides)); code != want || strings.Contains(raw, "TENANT_REFUSED") {
				t.Errorf("setting %v, default tenant, %s: create = %d %s, want %d", allowed, c.name, code, raw, want)
			}
		}
	}
	// An option not known to stay inside the container needs no value to be
	// refused, nor does it matter that another option begins the row.
	for _, arg := range []string{"--use-api-socket", "--no-such-option", "--init --use-api-socket", "--init --privileged"} {
		body := request("refused", fmt.Sprintf(`{"docker_args":[%q]}`, arg))
		if code, got, raw := send(callers["member"], "/api/v1/evaluate", body); code != http.StatusOK || len(got.Errors) != 1 || got.Errors[0].Field != "container_docker_args" || got.Errors[0].Code != "DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED" {
			t.Errorf("tenant 2's evaluate with %s = %d %s", arg, code, raw)
		}
		if code, got, raw := send(callers["member"], "/api/v1/deployments", body); code != http.StatusBadRequest || got.Code != "DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED" || got.Params["option"] != strings.TrimPrefix(arg, "--init ") {
			t.Errorf("tenant 2's create with %s = %d %s", arg, code, raw)
		}
	}
	if deps, err := st.InTenant(2).ListDeployments(); err != nil || len(deps) != 0 {
		t.Fatalf("tenant 2's deployments after the refusals = %v (%v), want none", deps, err)
	}

	// Several items are reported all at once.
	_, got, raw := send(callers["member"], "/api/v1/evaluate", request("many", `{"docker_args":["--privileged","--log-opt=syslog-tls-key=/srv/k"],"extra_mounts":[{"host_path":"/data","container_path":"/a"},{"volume":"shared","container_path":"/b"}]}`))
	var codes []string
	for _, e := range got.Errors {
		codes = append(codes, e.Code)
	}
	if want := []string{"DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED", "DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED", "MOUNT_HOST_PATH_TENANT_REFUSED", "MOUNT_VOLUME_TENANT_REFUSED"}; !slices.Equal(codes, want) {
		t.Errorf("evaluate of several items = %v, want %v: %s", codes, want, raw)
	}

	ordinary := fmt.Sprintf(`{"docker_args":["--group-add","video","--workdir=/app","--tmpfs","/scratch"],"env":{"HF_HOME":"/cache"},"extra_mounts":[{"model_id":%d,"container_path":"/draft"}]}`, draft.ID)
	if code, got, raw := send(callers["member"], "/api/v1/evaluate", request("ordinary", ordinary)); code != http.StatusOK || len(got.Errors) != 0 {
		t.Errorf("tenant 2's evaluate with a model mount = %d %s", code, raw)
	}
	if code, _, raw := send(callers["member"], "/api/v1/deployments", request("ordinary", ordinary)); code != http.StatusCreated {
		t.Errorf("tenant 2's create with a model mount = %d %s", code, raw)
	}
}

// A deployment of another tenant that already states host paths, as rows
// written before the rule may, gives no licence to them: an edit that keeps
// them, its preview and a clone are refused with the setting on, and an edit
// that removes them is accepted. The same row in the default tenant edits
// and clones as before.
func TestTenantContainerOptionsStoredAreNotKept(t *testing.T) {
	_, st := automaticPlacementFixture(t)
	modelID := automaticPlacementModel(t, st)
	rig := tenantRig(t, st)
	if err := st.SetSecurityPolicy(store.SecurityPolicy{ContainerHostAccess: true}); err != nil {
		t.Fatal(err)
	}
	const stored = `{"docker_args":["--ipc=host"],"extra_mounts":[{"host_path":"/data/cache","container_path":"/cache"}]}`
	for _, c := range []struct {
		name, bearer string
		tenant       store.TenantID
		kept         bool
	}{
		{"default", rig.session, store.DefaultTenantID, true},
		{"second", tenantSession(t, rig, 2, "t2-admin", auth.RoleAdmin), 2, false},
	} {
		rec := rig.do(c.bearer, http.MethodPost, "/api/v1/deployments", fmt.Sprintf(`{"name":%q,"served_name":%q,"model_id":%d,"engine":"vllm","image":"example/vllm:test","node_uuid":"auto-big","quick_params":{}}`, c.name, c.name, modelID))
		var dep dto.Deployment
		if err := json.Unmarshal(rec.Body.Bytes(), &dep); err != nil || rec.Code != http.StatusCreated {
			t.Fatalf("%s: create = %d %s (%v)", c.name, rec.Code, rec.Body, err)
		}
		if err := st.DB().Model(&store.Deployment{}).Where("id = ?", dep.ID).Update("container_overrides", stored).Error; err != nil {
			t.Fatal(err)
		}
		path := fmt.Sprintf("/api/v1/deployments/%d", dep.ID)
		var draft dto.DeploymentDraft
		rec = rig.do(c.bearer, http.MethodGet, path+"/draft", "")
		if err := json.Unmarshal(rec.Body.Bytes(), &draft); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s: draft = %d %s (%v)", c.name, rec.Code, rec.Body, err)
		}

		rec = rig.do(c.bearer, http.MethodPost, "/api/v1/evaluate", string(mustJSON(t, dto.EvaluateRequest{DeployRequest: draft.Deployment, DeploymentID: dep.ID})))
		var preview dto.EvaluateResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s: edit preview = %d %s (%v)", c.name, rec.Code, rec.Body, err)
		}
		if refused := len(preview.Errors) == 2 && preview.Errors[0].Code == "DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED" && preview.Errors[1].Code == "MOUNT_HOST_PATH_TENANT_REFUSED"; refused == c.kept || (c.kept && len(preview.Errors) != 0) {
			t.Errorf("%s: edit preview errors = %+v, want kept %v", c.name, preview.Errors, c.kept)
		}

		// An edit of something else sends the stored options back.
		draft.Deployment.Name = c.name + "-renamed"
		edit := dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision, Apply: string(store.EditApplyNone)}
		rec = rig.do(c.bearer, http.MethodPut, path, string(mustJSON(t, edit)))
		if kept := rec.Code == http.StatusOK; kept != c.kept || (!kept && (rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED"`))) {
			t.Errorf("%s: edit keeping the stored options = %d %s, want kept %v", c.name, rec.Code, rec.Body, c.kept)
		}
		rec = rig.do(c.bearer, http.MethodPost, path+"/clone", `{}`)
		if cloned := rec.Code == http.StatusCreated; cloned != c.kept || (!cloned && (rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED"`))) {
			t.Errorf("%s: clone = %d %s, want accepted %v", c.name, rec.Code, rec.Body, c.kept)
		}
		if c.kept {
			continue
		}
		if row, err := st.InTenant(c.tenant).Deployment(dep.ID); err != nil || row.Name != c.name || row.ContainerOverrides != stored {
			t.Fatalf("%s: the refused edit wrote %+v (%v)", c.name, row, err)
		}
		edit.Deployment.ContainerOverrides = nil
		if rec = rig.do(c.bearer, http.MethodPut, path, string(mustJSON(t, edit))); rec.Code != http.StatusOK {
			t.Errorf("%s: edit removing the host paths = %d %s", c.name, rec.Code, rec.Body)
		}
		if rec = rig.do(c.bearer, http.MethodPost, path+"/clone", `{}`); rec.Code != http.StatusCreated {
			t.Errorf("%s: clone without the host paths = %d %s", c.name, rec.Code, rec.Body)
		}
	}
}

// Docker args the platform's template states keep working for an account of
// another tenant: evaluation and create accept them, warned about as before.
func TestTenantTemplateHostAccessStillDeploys(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "tenant_template_host_access"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "Acme/HostAccess", Revision: "main", Name: "Acme/HostAccess", WeightBytes: 1 << 30}); err != nil {
		t.Fatal(err)
	}
	evaluateFieldErrorFixture(t, st)
	if err := st.ReconcileInferenceCatalog([]store.InferenceModel{{
		ModelID: "acme/host-access", DisplayTitle: "HostAccess", Source: "upstream", Architecture: "qwen3", ContextLength: 4096,
		Specs: []store.InferenceSpecRow{{
			Name: "host-ipc", Scenario: "balanced", Engine: "vllm", Quantization: "bf16", Image: "vllm/vllm-openai:latest", WeightBytes: 1 << 30,
			DockerArgs: `["--ipc=host","--init --cap-add=SYS_PTRACE"]`, WeightSources: `[{"provider":"huggingface","repo_id":"Acme/HostAccess"}]`, GPUs: `{"vendor":"nvidia"}`,
		}},
	}}); err != nil {
		t.Fatal(err)
	}
	template, err := st.InferenceModelByModelID("acme/host-access")
	if err != nil {
		t.Fatal(err)
	}
	rig := tenantRig(t, st)
	member := tenantSession(t, rig, 2, "t2-member", "user")
	body := fmt.Sprintf(`{"name":"from-template","served_name":"from-template","template_id":%d,"template_spec_name":"host-ipc","node_uuid":"field-errors-node"}`, template.ID)
	rec := rig.do(member, http.MethodPost, "/api/v1/evaluate", body)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) || !strings.Contains(rec.Body.String(), `"DOCKER_ARG_HOST_ACCESS"`) || !strings.Contains(rec.Body.String(), `"arg":"--init --cap-add=SYS_PTRACE","option":"--cap-add"`) {
		t.Errorf("evaluate = %d %s, want ok with the template's warning", rec.Code, rec.Body)
	}
	if rec := rig.do(member, http.MethodPost, "/api/v1/deployments", body); rec.Code != http.StatusCreated {
		t.Errorf("create = %d %s, want 201", rec.Code, rec.Body)
	}
}
