package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run TestTenantByID ./internal/server/api/

// byIDRoute is one route that names a deployment (id), an instance (uuid)
// or an order of a deployment's schedule (sid), with the body it is sent.
type byIDRoute struct {
	route string
	serve func(*apiHandlers) http.HandlerFunc
	body  string
}

// byIDRoutes are the routes that read the deployment or instance the
// request names: the reads, and a write of each handler family.
var byIDRoutes = []byIDRoute{
	{"GET /deployments/{id}", func(h *apiHandlers) http.HandlerFunc { return h.getDeployment }, ""},
	{"GET /deployments/{id}/draft", func(h *apiHandlers) http.HandlerFunc { return h.getDeploymentDraft }, ""},
	{"GET /deployments/{id}/example", func(h *apiHandlers) http.HandlerFunc { return h.getDeploymentExample }, ""},
	{"GET /deployments/{id}/candidates", func(h *apiHandlers) http.HandlerFunc { return h.deploymentCandidates }, ""},
	{"GET /deployments/{id}/schedule", func(h *apiHandlers) http.HandlerFunc { return h.listSchedule }, ""},
	{"GET /instances/{uuid}", func(h *apiHandlers) http.HandlerFunc { return h.getInstance }, ""},
	{"GET /instances/{uuid}/launch-facts", func(h *apiHandlers) http.HandlerFunc { return h.getInstanceLaunchFacts }, ""},
	{"GET /instances/{uuid}/logs", func(h *apiHandlers) http.HandlerFunc { return h.instanceLogs }, ""},
	{"POST /deployments/{id}/stop", func(h *apiHandlers) http.HandlerFunc { return h.stopDeployment }, ""},
	{"POST /deployments/{id}/start", func(h *apiHandlers) http.HandlerFunc { return h.startDeployment }, ""},
	{"POST /deployments/{id}/restart", func(h *apiHandlers) http.HandlerFunc { return h.restartDeployment }, `{"strategy":"all"}`},
	{"POST /deployments/{id}/image-sources/refresh", func(h *apiHandlers) http.HandlerFunc { return h.refreshDeploymentImageSources }, ``},
	{"PUT /deployments/{id}", func(h *apiHandlers) http.HandlerFunc { return h.editDeployment }, `{"base_revision":"stale"}`},
	{"PUT /deployments/{id}/replicas", func(h *apiHandlers) http.HandlerFunc { return h.scaleReplicas }, `{"replicas":3}`},
	{"PUT /deployments/{id}/requirements", func(h *apiHandlers) http.HandlerFunc { return h.setDeploymentRequirements }, `{"node_requirements":{"zone":["z"]}}`},
	{"PUT /deployments/{id}/routing", func(h *apiHandlers) http.HandlerFunc { return h.setRoutingPolicy }, `{"routing_policy":"failover"}`},
	{"PUT /deployments/{id}/dgpu", func(h *apiHandlers) http.HandlerFunc { return h.setDeploymentDGPUQuota }, `{"vram_limit_gib":8}`},
	{"PUT /deployments/{id}/yield-policy", func(h *apiHandlers) http.HandlerFunc { return h.setYieldPolicy }, `{"policy":"idle"}`},
	{"PUT /deployments/{id}/placement-mode", func(h *apiHandlers) http.HandlerFunc { return h.setPlacementMode }, `{"mode":"manual"}`},
	{"POST /deployments/{id}/units/retry", func(h *apiHandlers) http.HandlerFunc { return h.retryUnit }, `{}`},
	{"POST /deployments/{id}/catalog-template", func(h *apiHandlers) http.HandlerFunc { return h.exportCatalogTemplate }, ""},
	{"POST /deployments/{id}/schedule", func(h *apiHandlers) http.HandlerFunc { return h.createSchedule }, `{"action":"sleep","weekdays":[1],"time":"21:00","timezone":"Asia/Shanghai"}`},
	{"PUT /deployments/{id}/schedule/{sid}", func(h *apiHandlers) http.HandlerFunc { return h.updateSchedule }, `{"action":"wake","weekdays":[2],"time":"08:00","timezone":"Asia/Shanghai"}`},
	{"DELETE /deployments/{id}/schedule/{sid}", func(h *apiHandlers) http.HandlerFunc { return h.deleteSchedule }, ""},
	{"POST /deployments/{id}/sleep", func(h *apiHandlers) http.HandlerFunc { return h.sleepDeployment }, ""},
	{"POST /deployments/{id}/wake", func(h *apiHandlers) http.HandlerFunc { return h.wakeDeployment }, ""},
	{"DELETE /deployments/{id}/wake-waiting", func(h *apiHandlers) http.HandlerFunc { return h.endWakeWaiting }, ""},
	{"POST /instances/{uuid}/sleep", func(h *apiHandlers) http.HandlerFunc { return h.sleepInstance }, ""},
	{"POST /instances/{uuid}/wake", func(h *apiHandlers) http.HandlerFunc { return h.wakeInstance }, ""},
	{"POST /instances/{uuid}/restart", func(h *apiHandlers) http.HandlerFunc { return h.restartInstance }, ""},
	// Last: the callers below delete their own deployment with it.
	{"DELETE /deployments/{id}", func(h *apiHandlers) http.HandlerFunc { return h.deleteDeployment }, ""},
}

// requestShapeRefusals are the codes that refuse a body for its shape
// (FIELD_INVALID also a body that is not one JSON object), before a
// handler reads what it names.
var requestShapeRefusals = map[string]bool{
	ErrorRequestFieldUnknown:   true,
	ErrorRequestFieldType:      true,
	ErrorRequestFieldMisplaced: true,
	ErrorRequestFieldDuplicate: true,
	ErrorFieldInvalid:          true,
	ErrorRoutingPolicyInvalid:  true,
}

// byIDAnswer is what a caller is told: the status and the product code.
type byIDAnswer struct {
	status int
	code   string
}

func byIDCall(t *testing.T, h *apiHandlers, c byIDRoute, claims auth.Claims, params map[string]string) byIDAnswer {
	t.Helper()
	method, path, _ := strings.Cut(c.route, " ")
	for key, value := range params {
		path = strings.ReplaceAll(path, "{"+key+"}", value)
	}
	r := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(c.body))
	if c.body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	r = r.WithContext(chiRouteContext(r.Context(), params))
	rec := httptest.NewRecorder()
	c.serve(h)(rec, as(r, claims))
	var wire struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &wire)
	return byIDAnswer{status: rec.Code, code: wire.Code}
}

// byIDRows are a deployment's rows a refused request must leave as they
// were, read across tenants.
type byIDRows struct {
	deployment   *store.Deployment
	instances    []store.Instance
	requirements nodelabel.Requirements
	schedule     []store.LifecycleSchedule
}

func readByIDRows(t *testing.T, st *store.Store, id uint) byIDRows {
	t.Helper()
	dep, err := st.GetDeployment(id)
	if err != nil {
		t.Fatal(err)
	}
	insts, err := st.InstancesForDeployment(id)
	if err != nil {
		t.Fatal(err)
	}
	reqs, err := st.DeploymentRequirements(id)
	if err != nil {
		t.Fatal(err)
	}
	schedule, err := st.InTenant(dep.TenantID).LifecycleSchedules(id)
	if err != nil {
		t.Fatal(err)
	}
	return byIDRows{deployment: dep, instances: insts, requirements: reqs, schedule: schedule}
}

// A request that names another tenant's deployment or instance, by id or
// uuid in the path or by id in the body, is answered as one that names a
// missing one (ADR 0099 decision 6), in both directions, and leaves the
// other tenant's rows as they were: the reads, a write of each handler
// family, and a benchmark aimed at the other tenant's deployment.
func TestTenantByIDRoutesAnswerAnotherTenantsDeploymentAsMissing(t *testing.T) {
	h, st, mine, theirs, carol := tenantFixture(t)
	// The fixture's instances are on no node, which the log stream refuses
	// as it refuses a missing instance; these are on one, so the log stream
	// of the caller's own answers otherwise and the comparison can fail.
	node, err := st.RegisterNode("byid-node", store.HashToken("token"), "byid-node")
	if err != nil {
		t.Fatal(err)
	}
	for _, inst := range []*store.Instance{{UUID: "mine-on-node", DeploymentID: mine.ID, NodeID: node.ID, State: "running"}, {UUID: "theirs-on-node", DeploymentID: theirs.ID, NodeID: node.ID, State: "running"}} {
		if _, err := st.CreateInstance(inst); err != nil {
			t.Fatal(err)
		}
	}
	// A model that declares an operation, so each deployment's own request
	// example answers 200.
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/byid", Revision: "main", Name: "byid", Operations: `[{"type":"openai.chat"}]`})
	if err != nil {
		t.Fatal(err)
	}
	for _, dep := range []*store.Deployment{mine, theirs} {
		if err := st.DB().Model(&store.Deployment{}).Where("id = ?", dep.ID).Update("model_id", model.ID).Error; err != nil {
			t.Fatal(err)
		}
	}
	exporter := &fakeCatalogTemplates{}
	h.d.CatalogTemplates = exporter
	schedules := map[uint]uint{}
	for _, dep := range []*store.Deployment{mine, theirs} {
		if err := st.SetDeploymentRequirements(dep.ID, nodelabel.Requirements{"zone": {"a"}}, store.PlacementSpread); err != nil {
			t.Fatal(err)
		}
		sc := &store.LifecycleSchedule{DeploymentID: dep.ID, Action: store.ScheduleActionSleep, Weekdays: 1, Minute: 60, Enabled: true}
		if err := st.CreateLifecycleSchedule(sc); err != nil {
			t.Fatal(err)
		}
		schedules[dep.ID] = sc.ID
	}
	admin := auth.Claims{UserID: 1, Username: "admin", Role: auth.RoleAdmin, TenantID: uint(store.DefaultTenantID)}
	theirAdmin := auth.Claims{UserID: carol.ID, Username: "carol", Role: auth.RoleAdmin, TenantID: 2}
	for _, caller := range []struct {
		claims auth.Claims
		other  *store.Deployment
		uuid   string
	}{{admin, theirs, "theirs-on-node"}, {theirAdmin, mine, "mine-on-node"}} {
		before := readByIDRows(t, st, caller.other.ID)
		for _, c := range byIDRoutes {
			name := fmt.Sprintf("tenant %d: %s", caller.claims.TenantID, c.route)
			missing := byIDCall(t, h, c, caller.claims, map[string]string{"id": "999999", "uuid": "no-such-instance", "sid": fmt.Sprint(schedules[caller.other.ID])})
			if missing.status < 400 {
				t.Fatalf("%s of a missing deployment = %+v, want a refusal", name, missing)
			}
			other := byIDCall(t, h, c, caller.claims, map[string]string{"id": fmt.Sprint(caller.other.ID), "uuid": caller.uuid, "sid": fmt.Sprint(schedules[caller.other.ID])})
			if other != missing {
				t.Errorf("%s of the other tenant's = %+v, want %+v as for a missing one", name, other, missing)
			}
			if after := readByIDRows(t, st, caller.other.ID); !reflect.DeepEqual(after, before) {
				t.Fatalf("%s changed the other tenant's rows:\n%+v\nwant\n%+v", name, after, before)
			}
		}
		if len(exporter.calls) != 0 {
			t.Fatalf("tenant %d: the exporter was asked for %q", caller.claims.TenantID, exporter.calls)
		}

		bench := byIDRoute{route: "POST /benchmarks", serve: func(h *apiHandlers) http.HandlerFunc { return h.createBenchmark }}
		target := func(id uint) string {
			return fmt.Sprintf(`{"name":"aimed","target_kind":"instance","deployment_id":%d}`, id)
		}
		bench.body = target(999999)
		missing := byIDCall(t, h, bench, caller.claims, nil)
		if missing != (byIDAnswer{http.StatusBadRequest, ErrorBenchmarkTargetInactive}) {
			t.Fatalf("tenant %d: a benchmark of a missing deployment = %+v", caller.claims.TenantID, missing)
		}
		bench.body = target(caller.other.ID)
		if other := byIDCall(t, h, bench, caller.claims, nil); other != missing {
			t.Errorf("tenant %d: a benchmark of the other tenant's deployment = %+v, want %+v as for a missing one", caller.claims.TenantID, other, missing)
		}
		if runs, _, err := st.InTenant(store.TenantID(caller.claims.TenantID)).BenchmarkRunPage(store.BenchmarkRunFilter{}, 0, 200); err != nil || len(runs) != 0 {
			t.Fatalf("tenant %d: runs after the refused benchmark = %+v (%v)", caller.claims.TenantID, runs, err)
		}
	}

	// Its own deployment and instance answer otherwise than a missing one
	// on every route, so each comparison above can fail: the reads answer
	// 200; the log stream, which this fixture has no stream for, is refused
	// otherwise than a missing instance is; and a write is not refused for
	// the shape of its body, so the body is one the API takes and the
	// handler goes on past its read of the deployment. A refusal of the
	// deployment's state (sleep not enabled, whole cards, a single-node
	// placement) comes after that read and is the answer it has to give.
	for _, c := range []struct {
		claims auth.Claims
		own    *store.Deployment
		uuid   string
	}{{admin, mine, "mine-on-node"}, {theirAdmin, theirs, "theirs-on-node"}} {
		for _, route := range byIDRoutes {
			params := map[string]string{"id": fmt.Sprint(c.own.ID), "uuid": c.uuid, "sid": fmt.Sprint(schedules[c.own.ID])}
			missing := byIDCall(t, h, route, c.claims, map[string]string{"id": "999999", "uuid": "no-such-instance", "sid": fmt.Sprint(schedules[c.own.ID])})
			got := byIDCall(t, h, route, c.claims, params)
			switch {
			case got == missing:
				t.Errorf("tenant %d: %s of its own = %+v, the answer for a missing one", c.claims.TenantID, route.route, got)
			case strings.HasPrefix(route.route, "GET ") && route.route != "GET /instances/{uuid}/logs" && got.status != http.StatusOK:
				t.Errorf("tenant %d: %s of its own = %+v, want 200", c.claims.TenantID, route.route, got)
			case requestShapeRefusals[got.code]:
				t.Errorf("tenant %d: %s of its own refused its body: %+v", c.claims.TenantID, route.route, got)
			}
		}
	}
}
