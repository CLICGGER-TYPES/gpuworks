package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// In the default tenant an option that does not begin its row is judged as
// one that does (ADR 0129 decision 2): host access is refused by evaluate,
// create, an edit that adds it and a clone while container_host_access is
// off, and accepted and warned about while it is on; an edit keeps what the
// row already states, in any spelling (decision 6).
//
//	go test -tags tenantguard ./internal/server/api/ -run TestDeploymentDockerArgsInsideARow
func TestDeploymentDockerArgsInsideARowTakeHostAccess(t *testing.T) {
	_, st := automaticPlacementFixture(t)
	modelID := automaticPlacementModel(t, st)
	rig := tenantRig(t, st)
	allow := func(on bool) {
		t.Helper()
		if err := st.SetSecurityPolicy(store.SecurityPolicy{ContainerHostAccess: on}); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range []struct{ row, option, respelled string }{
		{"--init --privileged", "--privileged", "--privileged=true"},
		{"-it --pid=host", "--pid", "--pid host"},
		{"--use-api-socket", "--use-api-socket", "--use-api-socket=true"},
		{"--init --use-api-socket", "--use-api-socket", "--use-api-socket"},
		{`--ipc="host"`, "--ipc", "--ipc=host"},
		{"--label --device=/root", "--device", "--device=/root"},
	} {
		name := fmt.Sprintf("row-%d", i)
		body := dockerArgsRequest(name, modelID, c.row)
		refusal := fmt.Sprintf("%s %s %s %s", deployment.FieldContainerDocker, messages.ErrorDockerArgHostAccessRefused, c.row, c.option)

		allow(false)
		if errs, warned := evaluateDockerArgs(t, rig, body); fmt.Sprint(errs) != fmt.Sprint([]string{refusal}) || len(warned) != 0 {
			t.Errorf("%s, setting off: evaluate errors = %q warnings = %q, want %q", c.row, errs, warned, refusal)
		}
		wantRefused(t, rig, c.row+", setting off: create", http.MethodPost, "/api/v1/deployments", body, messages.ErrorDockerArgHostAccessRefused, c.row, c.option)

		allow(true)
		if errs, warned := evaluateDockerArgs(t, rig, body); len(errs) != 0 || fmt.Sprint(warned) != fmt.Sprint([]string{c.row}) {
			t.Errorf("%s, setting on: evaluate errors = %q warnings = %q, want the warning alone", c.row, errs, warned)
		}
		id := createDockerArgs(t, rig, body)
		path := fmt.Sprintf("/api/v1/deployments/%d", id)
		if rec := rig.do(rig.session, http.MethodPost, path+"/clone", `{}`); rec.Code != http.StatusCreated {
			t.Errorf("%s, setting on: clone = %d %s", c.row, rec.Code, rec.Body)
		}

		allow(false)
		wantRefused(t, rig, c.row+", setting off: clone", http.MethodPost, path+"/clone", `{}`, messages.ErrorDockerArgHostAccessRefused, c.row, c.option)
		for _, kept := range []string{c.row, c.respelled} {
			if rec := editDockerArgs(t, rig, id, kept); rec != "200" {
				t.Errorf("%s, setting off: edit keeping it as %q = %s", c.row, kept, rec)
			}
		}
		if got := editDockerArgs(t, rig, id, c.respelled, "--init --device=/dev/sda"); !strings.Contains(got, `"arg":"--init --device=/dev/sda"`) || !strings.Contains(got, messages.ErrorDockerArgHostAccessRefused) {
			t.Errorf("%s, setting off: edit adding a device = %s", c.row, got)
		}
		allow(true)
		if got := editDockerArgs(t, rig, id, c.respelled, "--init --device=/dev/sda"); got != "200" {
			t.Errorf("%s, setting on: edit adding a device = %s", c.row, got)
		}
	}
	allow(false)
	// =false takes nothing, and a value is not an option.
	createDockerArgs(t, rig, dockerArgsRequest("harmless", modelID, "--use-api-socket=false", "--init --use-api-socket=false", "--ulimit memlock=-1:-1", "--tmpfs /a:size=1g", "--label a=b c", "--health-cmd curl -f x", "--oom-score-adj -500"))
}

// An option the platform manages is refused inside a row as at its
// beginning, whatever the setting. A deployment stored with one is answered
// as a deployment stored with the option on its own row is: an edit of
// something else is refused until the option is removed, and so is a clone.
func TestDeploymentManagedDockerArgsInsideARow(t *testing.T) {
	_, st := automaticPlacementFixture(t)
	modelID := automaticPlacementModel(t, st)
	rig := tenantRig(t, st)
	const option = "--network"
	for i, row := range []string{"--network=host", "--init --network=host"} {
		for _, on := range []bool{false, true} {
			if err := st.SetSecurityPolicy(store.SecurityPolicy{ContainerHostAccess: on}); err != nil {
				t.Fatal(err)
			}
			body := dockerArgsRequest("managed", modelID, row)
			want := fmt.Sprintf("%s %s %s %s", deployment.FieldContainerDocker, ErrorDockerArgPlatformManaged, row, option)
			if errs, _ := evaluateDockerArgs(t, rig, body); fmt.Sprint(errs) != fmt.Sprint([]string{want}) {
				t.Errorf("%s, setting %v: evaluate errors = %q, want %q", row, on, errs, want)
			}
			wantRefused(t, rig, row+": create", http.MethodPost, "/api/v1/deployments", body, ErrorDockerArgPlatformManaged, row, option)

			id := createDockerArgs(t, rig, dockerArgsRequest(fmt.Sprintf("stored-%d-%v", i, on), modelID, "--init"))
			if err := st.DB().Model(&store.Deployment{}).Where("id = ?", id).Update("container_overrides", string(mustJSON(t, map[string]any{"docker_args": []string{row}}))).Error; err != nil {
				t.Fatal(err)
			}
			if got := editDockerArgs(t, rig, id, row); !strings.HasPrefix(got, "400") || !strings.Contains(got, ErrorDockerArgPlatformManaged) {
				t.Errorf("%s: edit keeping it = %s", row, got)
			}
			wantRefused(t, rig, row+": clone", http.MethodPost, fmt.Sprintf("/api/v1/deployments/%d/clone", id), `{}`, ErrorDockerArgPlatformManaged, row, option)
			if got := editDockerArgs(t, rig, id, "--init"); got != "200" {
				t.Errorf("%s: edit removing it = %s", row, got)
			}
		}
	}
}

func dockerArgsRequest(name string, modelID uint, args ...string) string {
	encoded, _ := json.Marshal(args)
	return fmt.Sprintf(`{"name":%q,"served_name":%q,"model_id":%d,"engine":"vllm","image":"example/vllm:test","node_uuid":"auto-big","quick_params":{},"container_overrides":{"docker_args":%s}}`, name, name, modelID, encoded)
}

// evaluateDockerArgs answers "field code arg option" of each error and the
// arg of each host access warning.
func evaluateDockerArgs(t *testing.T, rig *tokenRig, body string) (errs, warned []string) {
	t.Helper()
	rec := rig.do(rig.session, http.MethodPost, "/api/v1/evaluate", body)
	var out struct {
		Errors   []dto.FieldError   `json:"errors"`
		Warnings []messages.Warning `json:"warnings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("evaluate = %d %s (%v)", rec.Code, rec.Body, err)
	}
	for _, e := range out.Errors {
		errs = append(errs, fmt.Sprintf("%s %s %v %v", e.Field, e.Code, e.Params["arg"], e.Params["option"]))
	}
	for _, w := range out.Warnings {
		if w.Code == messages.WarningDockerArgHostAccess {
			warned = append(warned, fmt.Sprint(w.Params["arg"]))
		}
	}
	return errs, warned
}

func createDockerArgs(t *testing.T, rig *tokenRig, body string) uint {
	t.Helper()
	rec := rig.do(rig.session, http.MethodPost, "/api/v1/deployments", body)
	var dep dto.Deployment
	if err := json.Unmarshal(rec.Body.Bytes(), &dep); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("create %s = %d %s (%v)", body, rec.Code, rec.Body, err)
	}
	return dep.ID
}

// editDockerArgs renames the deployment, as an unrelated edit does, sending
// args as its docker args; it answers the status, with the body on failure.
func editDockerArgs(t *testing.T, rig *tokenRig, id uint, args ...string) string {
	t.Helper()
	path := fmt.Sprintf("/api/v1/deployments/%d", id)
	rec := rig.do(rig.session, http.MethodGet, path+"/draft", "")
	var draft dto.DeploymentDraft
	if err := json.Unmarshal(rec.Body.Bytes(), &draft); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("draft = %d %s (%v)", rec.Code, rec.Body, err)
	}
	draft.Deployment.Name += "x"
	draft.Deployment.ContainerOverrides = map[string]any{"docker_args": args}
	rec = rig.do(rig.session, http.MethodPut, path, string(mustJSON(t, dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision, Apply: string(store.EditApplyNone)})))
	if rec.Code == http.StatusOK {
		return "200"
	}
	return fmt.Sprintf("%d %s", rec.Code, rec.Body)
}

func wantRefused(t *testing.T, rig *tokenRig, what, method, path, body, code, arg, option string) {
	t.Helper()
	rec := rig.do(rig.session, method, path, body)
	var out struct {
		Code   string         `json:"code"`
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusBadRequest || out.Code != code || out.Params["arg"] != arg || out.Params["option"] != option {
		t.Errorf("%s = %d %s, want 400 %s for %q (%s)", what, rec.Code, rec.Body, code, arg, option)
	}
}
