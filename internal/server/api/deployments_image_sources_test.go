package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// imageSourcesRouter serves a deployment created from a user template on the
// spec's image, whose snapshot records a source the spec has since replaced.
func imageSourcesRouter(t *testing.T) (http.Handler, *store.Store, *store.Deployment, map[string]string) {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.ImportUserInferenceCatalog([]store.InferenceModel{{ModelID: "org/chat", Source: "user", Specs: []store.InferenceSpecRow{{
		Name: "general", Engine: "vllm", Image: "vllm/vllm-openai:v0.10.1", ImageSources: `["quay.io/new/vllm-openai:v0.10.1"]`,
		Quantization: "bf16", WeightSources: `[]`, GPUs: `{}`, Args: `[]`, Env: `{}`,
	}}}}, false); err != nil {
		t.Fatal(err)
	}
	template, err := st.InferenceModelByModelID("org/chat")
	if err != nil {
		t.Fatal(err)
	}
	id := strconv.FormatUint(uint64(template.ID), 10)
	dep, err := createDeployment(st, &store.Deployment{
		Name: "chat", ServedName: "chat", Engine: "vllm", Image: "vllm/vllm-openai:v0.10.1", State: store.DeployStopped,
		TemplateID: template.ID, TemplateSpecSource: "user", TemplateSpecName: "general",
		CatalogSelectionSnapshot: `{"image":"vllm/vllm-openai:v0.10.1","image_sources":["quay.io/old/vllm-openai:v0.10.1"],"spec_name":"general","spec_source":"user","template_id":` + id + `}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	signer, member := roleTestToken(t, st, "member")
	return Router(Deps{Store: st, AuthSigner: signer}), st, dep, map[string]string{"member": member}
}

// The detail and the list row carry image_sources_outdated while the
// snapshot's sources differ from the spec's, and omit it once they do not.
func TestDeploymentImageSourcesOutdatedWire(t *testing.T) {
	router, _, dep, tokens := imageSourcesRouter(t)
	path := "/api/v1/deployments/" + strconv.FormatUint(uint64(dep.ID), 10)
	field := func(body string) (bool, bool) {
		var object map[string]json.RawMessage
		if err := json.Unmarshal([]byte(body), &object); err != nil {
			t.Fatalf("body %s: %v", body, err)
		}
		raw, ok := object["image_sources_outdated"]
		return ok, string(raw) == "true"
	}
	listRow := func() string {
		code, body := callRouter(t, router, tokens["member"], http.MethodGet, "/api/v1/deployments?page=1&page_size=10", "")
		if code != http.StatusOK {
			t.Fatalf("list: %d %s", code, body)
		}
		var page struct {
			Items []json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal([]byte(body), &page); err != nil || len(page.Items) != 1 {
			t.Fatalf("list page %s: %v", body, err)
		}
		return string(page.Items[0])
	}

	code, body := callRouter(t, router, tokens["member"], http.MethodGet, path, "")
	if present, set := field(body); code != http.StatusOK || !present || !set {
		t.Fatalf("detail: %d, image_sources_outdated present %v true %v: %s", code, present, set, body)
	}
	if present, set := field(listRow()); !present || !set {
		t.Fatalf("list row without image_sources_outdated: %s", listRow())
	}

	if code, body := callRouter(t, router, tokens["member"], http.MethodPost, path+"/image-sources/refresh", ""); code != http.StatusOK {
		t.Fatalf("refresh: %d %s", code, body)
	}
	_, body = callRouter(t, router, tokens["member"], http.MethodGet, path, "")
	if present, _ := field(body); present {
		t.Fatalf("detail after the refresh still carries image_sources_outdated: %s", body)
	}
	if present, _ := field(listRow()); present {
		t.Fatalf("list row after the refresh still carries image_sources_outdated: %s", listRow())
	}
}

// The list row's key, as literal wire JSON: omitted when false, after
// node_names when set.
func TestDeploymentListItemImageSourcesOutdatedWireJSON(t *testing.T) {
	got, err := json.Marshal(dto.DeploymentListItem{ID: 1, Name: "bare", ImageSourcesOutdated: true, Operations: []dto.DeploymentOperation{}})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"id":1,"name":"bare","template_deviated":false,"engine":"","model_id":0,"model_name":"","served_name":"","node_uuid":"","image_sources_outdated":true,"desired_state":"","runtime_state":"","state":"","sleepable":false,"replicas":0,"health":{"status":"","threshold_sec":0,"last":null,"recent_mean_ms":null,"recent_ok":0,"recent":null},"operations":[],"created_at":"0001-01-01T00:00:00Z","clone_eligible":{"ok":false}}`
	if string(got) != want {
		t.Fatalf("wire JSON\n got: %s\nwant: %s", got, want)
	}
	var back dto.DeploymentListItem
	if err := json.Unmarshal(got, &back); err != nil || !back.ImageSourcesOutdated {
		t.Fatalf("round trip = %+v, %v", back, err)
	}
}

// POST /deployments/{id}/image-sources/refresh: authentication first (what
// each kind of token gets, read-only ones included, is pinned in
// route_answers.golden); then the spec's sources replace the snapshot's,
// the timeline records both with the operator, and the answer is the
// deployment. With nothing to refresh it is 409 with its code; an unknown
// deployment is 404 and another method 405.
func TestRefreshDeploymentImageSourcesRoute(t *testing.T) {
	router, st, dep, tokens := imageSourcesRouter(t)
	path := "/api/v1/deployments/" + strconv.FormatUint(uint64(dep.ID), 10) + "/image-sources/refresh"

	if code, _ := callRouter(t, router, "", http.MethodPost, path, ""); code != http.StatusUnauthorized {
		t.Fatalf("anonymous = %d, want 401", code)
	}
	// The request takes no body: a key is refused by name before anything
	// is read or written; an empty object is no key at all.
	if code, body := callRouter(t, router, tokens["member"], http.MethodPost, path, `{"sources":["quay.io/x/y:1"]}`); code != http.StatusBadRequest ||
		!strings.Contains(body, `"code":"REQUEST_FIELD_UNKNOWN"`) || !strings.Contains(body, `"field":"sources"`) {
		t.Fatalf("a body with a key = %d %s, want 400 REQUEST_FIELD_UNKNOWN naming sources", code, body)
	}
	if stored, _ := st.GetDeployment(dep.ID); stored.CatalogSelectionSnapshot != dep.CatalogSelectionSnapshot {
		t.Fatalf("a refused refresh wrote the snapshot: %s", stored.CatalogSelectionSnapshot)
	}

	code, body := callRouter(t, router, tokens["member"], http.MethodPost, path, "{}")
	if code != http.StatusOK {
		t.Fatalf("member = %d %s", code, body)
	}
	var answer dto.Deployment
	if err := json.Unmarshal([]byte(body), &answer); err != nil || answer.ID != dep.ID || answer.ImageSourcesOutdated {
		t.Fatalf("answer = %+v, %v", answer, err)
	}
	stored, err := st.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored.CatalogSelectionSnapshot, `"image_sources":["quay.io/new/vllm-openai:v0.10.1"]`) {
		t.Fatalf("snapshot = %s", stored.CatalogSelectionSnapshot)
	}
	events, err := st.DeploymentEventsByCode(dep.ID, []string{store.EventDeploymentImageSourcesRefreshed}, 5)
	if err != nil || len(events) != 1 {
		t.Fatalf("events = %+v, %v", events, err)
	}
	if events[0].Kind != store.EventKindLifecycle ||
		events[0].Data != `{"actor":"member","after":"quay.io/new/vllm-openai:v0.10.1","before":"quay.io/old/vllm-openai:v0.10.1"}` {
		t.Fatalf("event kind %q data %s", events[0].Kind, events[0].Data)
	}
	if _, found, err := st.LatestScheduleEvent(dep.ID); err != nil || found {
		t.Fatalf("the refresh reached the placement status's schedule entries: found %v, %v", found, err)
	}

	code, body = callRouter(t, router, tokens["member"], http.MethodPost, path, "")
	if code != http.StatusConflict || !strings.Contains(body, `"code":"DEPLOYMENT_IMAGE_SOURCES_CURRENT"`) {
		t.Fatalf("second refresh = %d %s, want 409 DEPLOYMENT_IMAGE_SOURCES_CURRENT", code, body)
	}
	if code, body := callRouter(t, router, tokens["member"], http.MethodPost, "/api/v1/deployments/9999/image-sources/refresh", ""); code != http.StatusNotFound {
		t.Fatalf("unknown deployment = %d %s, want 404", code, body)
	}
	if code, _ := callRouter(t, router, tokens["member"], http.MethodGet, path, ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d, want 405", code)
	}
}

// A snapshot another write changes before each of the refresh's two
// conditional writes is 409 DEPLOYMENT_CHANGED, and the refresh records no
// event; a deployment being deleted is 409 DEPLOYMENT_DELETING and is not
// marked outdated.
func TestRefreshDeploymentImageSourcesRefusesAChangingOrDeletedDeployment(t *testing.T) {
	router, st, dep, tokens := imageSourcesRouter(t)
	path := "/api/v1/deployments/" + strconv.FormatUint(uint64(dep.ID), 10) + "/image-sources/refresh"
	writes := 0
	name := "test:change-the-snapshot-before-each-write"
	if err := st.DB().Callback().Update().Before("gorm:update").Register(name, func(tx *gorm.DB) {
		if values, ok := tx.Statement.Dest.(map[string]any); !ok || tx.Statement.Table != "deployments" || values["template_snapshot"] == nil {
			return
		}
		writes++
		changed := strings.Replace(dep.CatalogSelectionSnapshot, `"spec_name"`, `"extra_args":["--n`+strconv.Itoa(writes)+`"],"spec_name"`, 1)
		if err := tx.Session(&gorm.Session{NewDB: true}).Exec("UPDATE deployments SET template_snapshot = ? WHERE id = ?", changed, dep.ID).Error; err != nil {
			t.Errorf("intervening write: %v", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	code, body := callRouter(t, router, tokens["member"], http.MethodPost, path, "")
	if code != http.StatusConflict || !strings.Contains(body, `"code":"DEPLOYMENT_CHANGED"`) {
		t.Fatalf("refresh = %d %s, want 409 DEPLOYMENT_CHANGED", code, body)
	}
	if writes != 2 {
		t.Fatalf("conditional writes = %d, want 2 (one read again)", writes)
	}
	if events, err := st.DeploymentEventsByCode(dep.ID, []string{store.EventDeploymentImageSourcesRefreshed}, 5); err != nil || len(events) != 0 {
		t.Fatalf("events = %+v, %v; want none", events, err)
	}
	if err := st.DB().Callback().Update().Remove(name); err != nil {
		t.Fatal(err)
	}

	if err := st.SetDeploymentState(dep.ID, store.DeployDeleting); err != nil {
		t.Fatal(err)
	}
	code, body = callRouter(t, router, tokens["member"], http.MethodPost, path, "")
	if code != http.StatusConflict || !strings.Contains(body, `"code":"DEPLOYMENT_DELETING"`) {
		t.Fatalf("refresh while deleting = %d %s, want 409 DEPLOYMENT_DELETING", code, body)
	}
	code, body = callRouter(t, router, tokens["member"], http.MethodGet, "/api/v1/deployments/"+strconv.FormatUint(uint64(dep.ID), 10), "")
	if code != http.StatusOK || strings.Contains(body, `"image_sources_outdated"`) {
		t.Fatalf("detail while deleting = %d, image_sources_outdated present: %s", code, body)
	}
}

// A deletion that begins between the refresh's read and its write is
// 409 DEPLOYMENT_DELETING: the snapshot stays as it was and no refresh is
// recorded on the timeline.
func TestRefreshDeploymentImageSourcesRacingADeletion(t *testing.T) {
	router, st, dep, tokens := imageSourcesRouter(t)
	path := "/api/v1/deployments/" + strconv.FormatUint(uint64(dep.ID), 10) + "/image-sources/refresh"
	writes := 0
	name := "test:delete-before-the-snapshot-write"
	if err := st.DB().Callback().Update().Before("gorm:update").Register(name, func(tx *gorm.DB) {
		if values, ok := tx.Statement.Dest.(map[string]any); !ok || tx.Statement.Table != "deployments" || values["template_snapshot"] == nil {
			return
		}
		if writes++; writes > 1 {
			return
		}
		if err := tx.Session(&gorm.Session{NewDB: true}).Exec("UPDATE deployments SET desired_state = ? WHERE id = ?", store.DeployDeleting, dep.ID).Error; err != nil {
			t.Errorf("intervening deletion: %v", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DB().Callback().Update().Remove(name) })
	code, body := callRouter(t, router, tokens["member"], http.MethodPost, path, "")
	if code != http.StatusConflict || !strings.Contains(body, `"code":"DEPLOYMENT_DELETING"`) {
		t.Fatalf("refresh = %d %s, want 409 DEPLOYMENT_DELETING", code, body)
	}
	if stored, err := st.GetDeployment(dep.ID); err != nil || stored.CatalogSelectionSnapshot != dep.CatalogSelectionSnapshot {
		t.Fatalf("snapshot = %+v, %v; want it unchanged", stored, err)
	}
	if events, err := st.DeploymentEventsByCode(dep.ID, []string{store.EventDeploymentImageSourcesRefreshed}, 5); err != nil || len(events) != 0 {
		t.Fatalf("events = %+v, %v; want none", events, err)
	}
}
