package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// container_overrides is read as deploy.ContainerOverrides (ADR 0114,
// 2026-12-04 amendment): a key it does not declare, a value of the wrong
// type or a key stated twice is refused with its full path - evaluate as a
// field error, create and edit with 400 and the same code - instead of being
// dropped while the rest of the request is taken (GWKS-720). A misspelt
// read_only left a host directory mounted read-write. A mount key recognised
// as misplaced still says where it belongs, ahead of any unknown key.
//
// go test ./internal/server/api -run 'TestContainerOverrides' -count=1
func TestContainerOverridesRefuseAKeyTheyDoNotDeclare(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	modelID := automaticPlacementModel(t, st)
	dep := editableDeployment(t, h, modelID)
	for _, tc := range []struct{ name, overrides, field, code, expected string }{
		{"a misspelt read_only", `{"extra_mounts":[{"host_path":"/srv/data","container_path":"/data","readonly":true}]}`,
			"container_overrides.extra_mounts[0].readonly", ErrorRequestFieldUnknown, ""},
		{"volumes beside extra_mounts", `{"volumes":["/srv/data:/data"]}`,
			"container_overrides.volumes", ErrorRequestFieldUnknown, ""},
		// The plural slips a later report found: a typo beside the right key
		// was stored and shown in the draft while the container never got it.
		{"envs beside env", `{"envs":{"TYPO":"on"},"env":{"GOOD":"on"}}`,
			"container_overrides.envs", ErrorRequestFieldUnknown, ""},
		{"extra_mount for extra_mounts", `{"extra_mount":[{"host_path":"/srv/data","container_path":"/data"}]}`,
			"container_overrides.extra_mount", ErrorRequestFieldUnknown, ""},
		{"a key in the second row", `{"extra_mounts":[{"host_path":"/srv/a","container_path":"/a"},{"host_path":"/srv/b","container_path":"/b","mode":"ro"}]}`,
			"container_overrides.extra_mounts[1].mode", ErrorRequestFieldUnknown, ""},
		{"read_only that is not a boolean", `{"extra_mounts":[{"host_path":"/srv/data","container_path":"/data","read_only":"yes"}]}`,
			"container_overrides.extra_mounts[0].read_only", ErrorRequestFieldType, "boolean"},
		{"env that is not an object of strings", `{"env":{"FLAG":1}}`,
			"container_overrides.env.FLAG", ErrorRequestFieldType, "string"},
		{"read_only stated twice in two cases", `{"extra_mounts":[{"host_path":"/srv/data","container_path":"/data","read_only":true,"READ_ONLY":false}]}`,
			"container_overrides.extra_mounts[0].read_only", ErrorRequestFieldDuplicate, ""},
		{"a misplaced key ahead of an unknown one", `{"binds":["/srv/data:/data"],"mounts":[{"container_path":"/data"}]}`,
			"container_overrides.mounts", ErrorRequestFieldMisplaced, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := func(what string, status int, body, field string) {
				t.Helper()
				refusal := decodeRefusal(t, body)
				if status != http.StatusBadRequest || refusal.Code != tc.code || refusal.Params["field"] != field ||
					(tc.expected != "" && refusal.Params["expected"] != tc.expected) {
					t.Errorf("%s = %d %s, want 400 %s on %s", what, status, body, tc.code, field)
				}
			}
			body := fmt.Sprintf(`{"model_id":%d,"node_uuid":"auto-big","engine":"vllm","served_name":"strict","container_overrides":%s}`, modelID, tc.overrides)
			status, preview := evaluateForFieldErrors(t, h, body)
			fields := fieldErrorsOf(t, preview)
			if status != http.StatusOK || string(preview["ok"]) != "false" || len(fields) != 1 || fields[0].Field != tc.field ||
				fields[0].Code != tc.code || fields[0].Params["field"] != tc.field || (tc.expected != "" && fields[0].Params["expected"] != tc.expected) {
				t.Errorf("evaluate = %d ok=%s errors=%+v, want one %s on %s", status, preview["ok"], fields, tc.code, tc.field)
			}
			create := httptest.NewRecorder()
			h.createDeployment(create, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
			want("create", create.Code, create.Body.String(), tc.field)

			// The edit states the overrides inside its deployment object.
			draft, raw := getDraft(t, h, dep.ID)
			var wire struct {
				Deployment map[string]json.RawMessage `json:"deployment"`
			}
			if err := json.Unmarshal([]byte(raw), &wire); err != nil {
				t.Fatal(err)
			}
			wire.Deployment["container_overrides"] = json.RawMessage(tc.overrides)
			encoded, err := json.Marshal(map[string]any{"deployment": wire.Deployment, "base_revision": draft.Revision})
			if err != nil {
				t.Fatal(err)
			}
			for _, dryRun := range []bool{true, false} {
				status, body := putEdit(t, h, dep.ID, string(encoded), dryRun)
				want(fmt.Sprintf("edit dry_run=%v", dryRun), status, body, "deployment."+tc.field)
			}
		})
	}
	if n := deploymentCount(t, st); n != 1 {
		t.Fatalf("deployments = %d, want only the one edited", n)
	}
	row, err := st.GetDeployment(dep.ID)
	if err != nil || strings.Contains(row.ContainerOverrides, "/srv") {
		t.Fatalf("a refused edit stored overrides %q (%v)", row.ContainerOverrides, err)
	}
}

// read_only as declared is taken and stored, and the draft gives it back.
func TestContainerOverridesTakeADeclaredReadOnlyMount(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	modelID := automaticPlacementModel(t, st)
	body := fmt.Sprintf(`{"name":"ro","model_id":%d,"node_uuid":"auto-big","engine":"vllm","image":"example/vllm:test","served_name":"ro","quick_params":{},"container_overrides":{"extra_mounts":[{"host_path":"/srv/data","container_path":"/data","read_only":true}]}}`, modelID)
	create := httptest.NewRecorder()
	h.createDeployment(create, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
	if create.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", create.Code, create.Body)
	}
	var dep dto.Deployment
	if err := json.Unmarshal(create.Body.Bytes(), &dep); err != nil {
		t.Fatal(err)
	}
	row, err := st.GetDeployment(dep.ID)
	if err != nil || !sameJSON(row.ContainerOverrides, `{"extra_mounts":[{"host_path":"/srv/data","container_path":"/data","read_only":true}]}`) {
		t.Fatalf("stored overrides = %q (%v)", row.ContainerOverrides, err)
	}
	draft, _ := getDraft(t, h, dep.ID)
	status, out := putEdit(t, h, dep.ID, dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision}, false)
	if status != http.StatusOK || len(decodeEditResult(t, out).Plan.Changes) != 0 {
		t.Fatalf("unchanged edit of a read-only mount = %d %s", status, out)
	}
}

// A deployment stored before the overrides were read strictly may hold keys
// they do not declare. Its draft gives back only what the overrides mean, so
// writing the draft back unchanged is taken and changes nothing, and an edit
// that changes something else is taken too.
func TestContainerOverridesOfAnEarlierDeploymentStayEditable(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	dep := editableDeployment(t, h, automaticPlacementModel(t, st))
	const legacy = `{"volumes":["/srv/old:/old"],"envs":{"TYPO":"on"},"env":{"A":"1"},"extra_mounts":[{"host_path":"/srv/data","container_path":"/data","readonly":true}]}`
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", dep.ID).Update("container_overrides", legacy).Error; err != nil {
		t.Fatal(err)
	}
	draft, _ := getDraft(t, h, dep.ID)
	const meaning = `{"env":{"A":"1"},"extra_mounts":[{"host_path":"/srv/data","container_path":"/data"}]}`
	if !sameJSON(draft.Deployment.ContainerOverrides, meaning) {
		t.Fatalf("draft overrides = %+v, want only what they mean: %s", draft.Deployment.ContainerOverrides, meaning)
	}
	status, body := putEdit(t, h, dep.ID, dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision}, false)
	if status != http.StatusOK || len(decodeEditResult(t, body).Plan.Changes) != 0 {
		t.Fatalf("unchanged edit of an earlier deployment = %d %s", status, body)
	}
	if row, err := st.GetDeployment(dep.ID); err != nil || row.ContainerOverrides != legacy || row.RestartRequestedAt != nil {
		t.Fatalf("an unchanged edit rewrote the row: %+v (%v)", row, err)
	}

	draft, _ = getDraft(t, h, dep.ID)
	draft.Deployment.Replicas = 1
	status, body = putEdit(t, h, dep.ID, dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision}, false)
	if status != http.StatusOK {
		t.Fatalf("replica edit of an earlier deployment = %d %s", status, body)
	}
	for _, change := range decodeEditResult(t, body).Plan.Changes {
		if strings.HasPrefix(change.Field, "container_overrides") {
			t.Fatalf("a replica edit changed %s", change.Field)
		}
	}
}

func deploymentCount(t *testing.T, st *store.Store) int64 {
	t.Helper()
	var n int64
	if err := st.DB().Model(&store.Deployment{}).Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

// An unknown key is answered with the keys accepted in its place and, when
// one is close, the key it most likely meant, by its full path: a misspelt
// readonly names read_only, envs names env.
func TestContainerOverridesUnknownKeyNamesTheKeyItMeant(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	modelID := automaticPlacementModel(t, st)
	for overrides, want := range map[string][2]string{
		`{"extra_mounts":[{"host_path":"/srv/data","container_path":"/data","readonly":true}]}`: {"container_overrides.extra_mounts[0].readonly", "container_overrides.extra_mounts[0].read_only"},
		`{"envs":{"TYPO":"on"}}`: {"container_overrides.envs", "container_overrides.env"},
	} {
		body := fmt.Sprintf(`{"model_id":%d,"node_uuid":"auto-big","engine":"vllm","served_name":"hint","container_overrides":%s}`, modelID, overrides)
		rec := httptest.NewRecorder()
		h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
		refusal := decodeRefusal(t, rec.Body.String())
		accepted, _ := refusal.Params["accepted"].([]any)
		if rec.Code != http.StatusBadRequest || refusal.Code != ErrorRequestFieldUnknown || refusal.Params["field"] != want[0] ||
			refusal.Params["did_you_mean"] != want[1] || len(accepted) == 0 {
			t.Errorf("create with %s = %d %s, want %s on %s meaning %s", overrides, rec.Code, rec.Body, ErrorRequestFieldUnknown, want[0], want[1])
		}
	}
}
