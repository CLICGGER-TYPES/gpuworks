package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A deployment's own environment keys that a vendor's runtime reads (ADR
// 0129 decision 8): a device switch turned on is refused while the security
// setting container_host_access is off and accepted with a warning while it
// is on; a platform-owned key is refused whatever the setting says; a card
// selection key and a runtime option, and an --annotation among the docker
// args that asks for no CDI devices, are accepted and warned about. An edit may keep what the stored row
// states; a clone is a new deployment.
//
//	go test -timeout 40m ./internal/server/api/ -run TestDeploymentRuntimeEnv
func TestDeploymentRuntimeEnv(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	modelID := automaticPlacementModel(t, st)
	request := func(name, overrides string) string {
		return fmt.Sprintf(`{"name":%q,"served_name":%q,"model_id":%d,"engine":"vllm","image":"example/vllm:test","node_uuid":"auto-big","quick_params":{},"container_overrides":%s}`, name, name, modelID, overrides)
	}
	allow := func(t *testing.T, on bool) {
		t.Helper()
		if err := st.SetSecurityPolicy(store.SecurityPolicy{ContainerHostAccess: on}); err != nil {
			t.Fatal(err)
		}
	}
	create := func(t *testing.T, body string) (int, map[string]any) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("body is not JSON: %s", rec.Body)
		}
		return rec.Code, out
	}
	warningsOf := func(t *testing.T, raw map[string]json.RawMessage) []string {
		t.Helper()
		var warnings []messages.Warning
		if err := json.Unmarshal(raw["warnings"], &warnings); err != nil {
			t.Fatalf("warnings %s: %v", raw["warnings"], err)
		}
		var got []string
		for _, w := range warnings {
			switch w.Code {
			case messages.WarningEnvHostAccess, messages.WarningEnvPlatformOwned, messages.WarningEnvIgnored, messages.WarningEnvVendorRuntimeOption:
				got = append(got, w.Code+" "+fmt.Sprint(w.Params["key"]))
			case messages.WarningDockerArgAnnotation:
				got = append(got, w.Code+" "+fmt.Sprint(w.Params["arg"]))
			}
		}
		slices.Sort(got)
		return got
	}
	const switchOn = `{"env":{"NVIDIA_MOFED":"enabled","NVIDIA_GDS":"disabled","HF_HOME":"/cache"}}`
	const owned = `{"env":{"ASCEND_VNPU_SPECS":"vir02"}}`
	const notices = `{"env":{"NVIDIA_VISIBLE_DEVICES":"all","ASCEND_RUNTIME_MOUNTS":"extra"},"docker_args":["--annotation","io.example/trace=on"]}`

	t.Run("refused by default", func(t *testing.T) {
		allow(t, false)
		status, raw := evaluateForFieldErrors(t, h, request("evaluated", `{"env":{"NVIDIA_MOFED":"enabled","ASCEND_VNPU_SPECS":"vir02","NVIDIA_VISIBLE_DEVICES":"all"}}`))
		if status != http.StatusOK || string(raw["ok"]) != "false" {
			t.Fatalf("evaluate = %d ok=%s", status, raw["ok"])
		}
		var got []string
		for _, e := range fieldErrorsOf(t, raw) {
			if e.Field != deployment.FieldContainerEnv {
				t.Fatalf("refusal %+v not on %s", e, deployment.FieldContainerEnv)
			}
			got = append(got, fmt.Sprintf("%s %v", e.Code, e.Params["key"]))
		}
		if want := "[ENV_PLATFORM_OWNED_REFUSED ASCEND_VNPU_SPECS ENV_HOST_ACCESS_REFUSED NVIDIA_MOFED]"; fmt.Sprint(got) != want {
			t.Fatalf("refusals = %v, want %s", got, want)
		}
		status, out := create(t, request("refused", switchOn))
		params, _ := out["params"].(map[string]any)
		if status != http.StatusBadRequest || out["code"] != messages.ErrorEnvHostAccessRefused || params["key"] != "NVIDIA_MOFED" {
			t.Fatalf("create = %d %v", status, out)
		}
		if stored, err := st.DeploymentsByServedName(store.DefaultTenantID, "refused"); err != nil || len(stored) != 0 {
			t.Fatal("a refused create stored the deployment")
		}
		// A switch at its off value takes nothing; the notices refuse nothing.
		status, raw = evaluateForFieldErrors(t, h, request("notices", notices))
		if status != http.StatusOK || len(fieldErrorsOf(t, raw)) != 0 {
			t.Fatalf("evaluate notices = %d %s", status, raw["errors"])
		}
		want := []string{"DOCKER_ARG_ANNOTATION --annotation io.example/trace=on", "ENV_IGNORED NVIDIA_VISIBLE_DEVICES", "ENV_VENDOR_RUNTIME_OPTION ASCEND_RUNTIME_MOUNTS"}
		if got := warningsOf(t, raw); !slices.Equal(got, want) {
			t.Fatalf("warnings = %v, want %v", got, want)
		}
		if status, out := create(t, request("notices", notices)); status != http.StatusCreated {
			t.Fatalf("create with notices = %d %v", status, out)
		}
		// An empty platform-owned key states nothing and is dropped from the
		// launch (GWKS-965), so it is accepted like a switch at its off value.
		if status, out := create(t, request("switch-off", `{"env":{"NVIDIA_MOFED":"disabled","ASCEND_VNPU_SPECS":""}}`)); status != http.StatusCreated {
			t.Fatalf("create with switches off = %d %v", status, out)
		}
	})

	var allowedID uint
	t.Run("the setting allows device switches, not platform-owned keys", func(t *testing.T) {
		allow(t, true)
		status, raw := evaluateForFieldErrors(t, h, request("evaluated", switchOn))
		if status != http.StatusOK || len(fieldErrorsOf(t, raw)) != 0 {
			t.Fatalf("evaluate = %d %s", status, raw["errors"])
		}
		if got := warningsOf(t, raw); !slices.Equal(got, []string{"ENV_HOST_ACCESS NVIDIA_MOFED"}) {
			t.Fatalf("warnings = %v", got)
		}
		status, out := create(t, request("allowed", switchOn))
		if status != http.StatusCreated {
			t.Fatalf("create = %d %v", status, out)
		}
		allowedID = uint(out["id"].(float64))
		status, out = create(t, request("owned", owned))
		if status != http.StatusBadRequest || out["code"] != messages.ErrorEnvPlatformOwnedRefused {
			t.Fatalf("create with a platform-owned key = %d %v", status, out)
		}
	})
	if allowedID == 0 {
		t.Fatal("no allowed deployment to edit")
	}

	t.Run("an edit keeps what the stored row states", func(t *testing.T) {
		allow(t, false)
		// A row stored before the rule: it states a platform-owned key too.
		row, err := st.GetDeployment(allowedID)
		if err != nil {
			t.Fatal(err)
		}
		stored := strings.Replace(row.ContainerOverrides, `"NVIDIA_MOFED":"enabled"`, `"NVIDIA_MOFED":"enabled","ASCEND_VNPU_SPECS":"vir02"`, 1)
		if stored == row.ContainerOverrides {
			t.Fatalf("stored overrides %s", row.ContainerOverrides)
		}
		if err := st.DB().Model(&store.Deployment{}).Where("id = ?", allowedID).Update("container_overrides", stored).Error; err != nil {
			t.Fatal(err)
		}
		draft, _ := getDraft(t, h, allowedID)
		encoded, err := json.Marshal(draft.Deployment)
		if err != nil {
			t.Fatal(err)
		}
		status, raw := evaluateForFieldErrors(t, h, strings.TrimSuffix(string(encoded), "}")+fmt.Sprintf(`,"deployment_id":%d}`, allowedID))
		if status != http.StatusOK || len(fieldErrorsOf(t, raw)) != 0 {
			t.Fatalf("edit preview = %d %s", status, raw["errors"])
		}
		if got := warningsOf(t, raw); !slices.Equal(got, []string{"ENV_HOST_ACCESS NVIDIA_MOFED", "ENV_PLATFORM_OWNED ASCEND_VNPU_SPECS"}) {
			t.Fatalf("edit preview warnings = %v", got)
		}
		edit := draft.Deployment
		status, body := putEdit(t, h, allowedID, dto.DeploymentEditRequest{Deployment: edit, BaseRevision: draft.Revision, Apply: string(store.EditApplyNone)}, false)
		if status != http.StatusOK {
			t.Fatalf("edit keeping the items = %d %s", status, body)
		}
		// Another value is another setting, judged as new.
		draft, _ = getDraft(t, h, allowedID)
		edit = draft.Deployment
		env, _ := edit.ContainerOverrides["env"].(map[string]any)
		env["ASCEND_VNPU_SPECS"] = "vir04"
		status, body = putEdit(t, h, allowedID, dto.DeploymentEditRequest{Deployment: edit, BaseRevision: draft.Revision, Apply: string(store.EditApplyNone)}, false)
		if status != http.StatusBadRequest || !strings.Contains(body, messages.ErrorEnvPlatformOwnedRefused) || !strings.Contains(body, `"key":"ASCEND_VNPU_SPECS"`) {
			t.Fatalf("edit changing a platform-owned key = %d %s", status, body)
		}
	})

	t.Run("a slice's own limit keys are named as ignored", func(t *testing.T) {
		// The key list the agent's drop test reads too: the server warns
		// about exactly the keys the agent drops on an NVIDIA slice
		// (GWKS-898; the agent half is
		// TestADGPUInstanceDropsTheKeysTheServerWarnsAbout). No request
		// carries a compute limit, so the agent's is 0 and the list is
		// asked with compute not limited.
		allow(t, false)
		raw, err := os.ReadFile(filepath.Join("..", "..", "accelerator", "testdata", "dgpu_limit_env_keys.txt"))
		if err != nil {
			t.Fatal(err)
		}
		env := map[string]string{}
		var dropped []string
		for _, line := range strings.Split(string(raw), "\n") {
			if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			env[line] = "own-" + line
			if accelerator.DGPULimitEnvKey(line, accelerator.DGPUComputeLimited(0)) {
				dropped = append(dropped, line)
			}
		}
		slices.Sort(dropped)
		encoded, err := json.Marshal(map[string]any{"env": env})
		if err != nil {
			t.Fatal(err)
		}
		sliced := func(extra string) string {
			return strings.Replace(request("sliced", string(encoded)), `"quick_params":{}`, `"quick_params":{}`+extra, 1)
		}
		ignored := func(t *testing.T, body string) []string {
			t.Helper()
			_, raw := evaluateForFieldErrors(t, h, body)
			var warnings []messages.Warning
			if err := json.Unmarshal(raw["warnings"], &warnings); err != nil {
				t.Fatalf("warnings %s: %v", raw["warnings"], err)
			}
			var got []string
			for _, w := range warnings {
				if w.Code == messages.WarningEnvPartitionLimitIgnored {
					got = append(got, fmt.Sprint(w.Params["key"]))
				}
			}
			slices.Sort(got)
			return got
		}
		if len(dropped) == 0 {
			t.Fatal("the list drops nothing")
		}
		for _, extra := range []string{`,"vram_limit_gib":8`, `,"vram_limit_gib":8,"partition_backend":"nvidia-dgpu"`} {
			if got := ignored(t, sliced(extra)); !slices.Equal(got, dropped) {
				t.Fatalf("%s: warned %v, the agent drops %v", extra, got, dropped)
			}
		}
		// Not a slice, or not NVIDIA's: nothing is dropped, nothing warned.
		for _, extra := range []string{``, `,"vram_limit_gib":8,"partition_backend":"ascend-dgpu"`} {
			if got := ignored(t, sliced(extra)); got != nil {
				t.Fatalf("%q: warned %v, want none", extra, got)
			}
		}
	})

	t.Run("a clone is a new deployment", func(t *testing.T) {
		allow(t, true)
		rec := httptest.NewRecorder()
		h.cloneDeployment(rec, asDeploymentCaller(withID(httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/deployments/%d/clone", allowedID), strings.NewReader(`{}`)), allowedID)))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), messages.ErrorEnvPlatformOwnedRefused) {
			t.Fatalf("clone of a row with a platform-owned key = %d %s", rec.Code, rec.Body)
		}
	})
}
