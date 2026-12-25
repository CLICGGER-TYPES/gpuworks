package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	scalingChanged    = `{"code":"REPLICAS_CHANGED","error":"the replicas changed since the request was read; read them again"}`
	scalingUnreadable = `{"code":"INTERNAL_ERROR","error":"injected read failure"}`
	scalingUnwritten  = `{"code":"INTERNAL_ERROR","error":"injected update failure"}`

	twoUnits     = `{"units":[{"node_uuid":"pd-a","followers":[{"node_uuid":"pd-b"}]},{"node_uuid":"pd-b","followers":[{"node_uuid":"pd-a"}]}]}`
	onePrefill   = `{"roles":{"prefill":{"units":[{"node_uuid":"pd-a","gpus":[0]}]}}}`
	threePrefill = `{"roles":{"prefill":{"units":[{"node_uuid":"pd-a","gpus":[0]},{"node_uuid":"pd-a","gpus":[1]},{"node_uuid":"pd-b"}]}}}`
)

// askScaling sends body to a scaling route, as the named user when there is
// one and with refusal on its context under key when there is a key.
func askScaling(route http.HandlerFunc, id uint, body, user string, key any) *httptest.ResponseRecorder {
	req := withID(httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body)), id)
	if user != "" {
		req = as(req, auth.Claims{UserID: 1, Username: user, Role: "admin"})
	}
	if key != nil {
		req = req.WithContext(context.WithValue(req.Context(), key, growthNotice))
	}
	rec := httptest.NewRecorder()
	route(rec, req)
	return rec
}

func wantScaling(t *testing.T, rec *httptest.ResponseRecorder, status int, answer string) {
	t.Helper()
	if rec.Code != status || strings.TrimSpace(rec.Body.String()) != answer {
		t.Fatalf("answer = %d %s, want %d %s", rec.Code, rec.Body, status, answer)
	}
}

// replicaChanges are the timeline's entries of changed replica counts.
func replicaChanges(t *testing.T, st *store.Store, id uint) []string {
	t.Helper()
	events, err := st.DeploymentEvents(id, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, event := range events {
		if event.Code != store.EventReplicasChanged {
			continue
		}
		if event.Kind != store.EventKindLifecycle {
			t.Fatalf("a changed count is recorded as %q, want %q", event.Kind, store.EventKindLifecycle)
		}
		out = append(out, event.Data)
	}
	return out
}

// pdReplicaFixture is replicaFixture's PD deployment.
func pdReplicaFixture(t *testing.T, st *store.Store) *store.Deployment {
	t.Helper()
	all, err := st.ListDeployments()
	if err != nil {
		t.Fatal(err)
	}
	for i := range all {
		if strings.Contains(all[i].Placement, `"pd"`) {
			return &all[i]
		}
	}
	t.Fatal("the fixture has no PD deployment")
	return nil
}

// wantNotScaled checks that a refused request wrote, hinted and recorded
// nothing.
func wantNotScaled(t *testing.T, h *apiHandlers, st *store.Store, was *store.Deployment) {
	t.Helper()
	now := mustDeployment(t, st, was.ID)
	if now.Replicas != was.Replicas || now.Placement != was.Placement || now.NodeIDs != was.NodeIDs {
		t.Fatalf("a refused request wrote replicas %d placement %s nodes %s", now.Replicas, now.Placement, now.NodeIDs)
	}
	if node, ok := h.orders().NextPlacementHint(was.ID); ok {
		t.Fatalf("a refused request hinted %s", node)
	}
	if got := replicaChanges(t, st, was.ID); len(got) != 0 {
		t.Fatalf("a refused request recorded %v", got)
	}
}

// The whole answer of the refusals of a single-node deployment's count, each
// asked with what a later check would refuse too.
func TestScaleReplicasRefusalAnswers(t *testing.T) {
	h, st, dep := lifecycleAnswersFixture(t, store.DeployActive)
	for _, tc := range []struct {
		name, body string
		status     int
		answer     string
	}{
		{"units before the count", `{"units":[{"node_uuid":"a"}],"replicas":0}`, http.StatusBadRequest,
			`{"code":"REPLICAS_BODY_SHAPE","error":"a single-node deployment's replicas are a count","params":{"want":"replicas"}}`},
		{"too few before the removals", `{"replicas":0,"remove":["x"]}`, http.StatusBadRequest,
			`{"code":"REPLICAS_TOO_FEW","error":"replicas must be at least 1; stop the deployment to run none","params":{"minimum":1}}`},
		{"no count", `{"place_on":["a"]}`, http.StatusBadRequest,
			`{"code":"REPLICAS_TOO_FEW","error":"replicas must be at least 1; stop the deployment to run none","params":{"minimum":1}}`},
		{"too many before the nodes", `{"replicas":1025,"place_on":["nope"]}`, http.StatusBadRequest,
			`{"code":"REPLICAS_TOO_MANY","error":"replicas must be at most 1024","params":{"maximum":1024}}`},
		{"removals before the nodes", `{"replicas":2,"remove":["x"],"place_on":["a","b"]}`, http.StatusBadRequest,
			`{"code":"REPLICAS_REMOVE_TOO_MANY","error":"more instances named than replicas removed","params":{"count":1,"maximum":0}}`},
		{"more nodes than added", `{"replicas":2,"place_on":["nope","nope"]}`, http.StatusBadRequest,
			`{"code":"REPLICAS_PLACE_ON_TOO_MANY","error":"more nodes named than replicas added","params":{"count":2,"maximum":1}}`},
		{"an unknown node", `{"replicas":2,"place_on":["nope"]}`, http.StatusConflict,
			`{"code":"REPLICAS_PLACE_ON_REFUSED","error":"node nope cannot take a new replica: unknown","params":{"node":"nope","reason":"unknown"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantScaling(t, askScaling(h.scaleReplicas, dep.ID, tc.body, "", nil), tc.status, tc.answer)
			wantNotScaled(t, h, st, dep)
		})
	}
	// A deployment being deleted is refused before the count is judged.
	if err := st.SetDeploymentState(dep.ID, store.DeployDeleting); err != nil {
		t.Fatal(err)
	}
	wantScaling(t, askScaling(h.scaleReplicas, dep.ID, `{"replicas":0}`, "", platformReducingKey{}), http.StatusConflict, lifecycleDeleting)
}

// Both scaling routes look the deployment up before they read the body; the
// PD one also judges there that it is a PD deployment.
func TestScalingLooksTheDeploymentUpFirst(t *testing.T) {
	h, st, plain, _ := replicaFixture(t)
	const malformed = `{"x":`
	for name, route := range map[string]http.HandlerFunc{"replicas": h.scaleReplicas, "pd": h.updatePD} {
		wantScaling(t, askScaling(route, plain.ID+100, malformed, "", nil), http.StatusNotFound, lifecycleMissing)
		if name == "replicas" {
			if rec := askScaling(route, plain.ID, malformed, "", nil); rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "REPLICAS_") {
				t.Fatalf("malformed body = %d %s", rec.Code, rec.Body)
			}
		}
	}
	wantScaling(t, askScaling(h.updatePD, plain.ID, malformed, "", nil), http.StatusBadRequest,
		`{"code":"PD_NOT_PD","error":"deployment is not PD disaggregated"}`)

	// A placement that cannot be read is the server's failure to both, to
	// the count before the state is judged.
	if err := st.DB().Exec("UPDATE deployments SET placement = ?, desired_state = ? WHERE id = ?", `{"pd":7}`, store.DeployDeleting, plain.ID).Error; err != nil {
		t.Fatal(err)
	}
	for _, rec := range []*httptest.ResponseRecorder{
		askScaling(h.updatePD, plain.ID, malformed, "", nil),
		askScaling(h.scaleReplicas, plain.ID, `{"replicas":0}`, "", nil),
	} {
		if code, _ := errorBody(t, rec.Body.String()); rec.Code != http.StatusInternalServerError || code != "INTERNAL_ERROR" {
			t.Fatalf("unreadable placement = %d %s", rec.Code, rec.Body)
		}
	}
}

// Under a limit on the whole server the count's own route answers with the
// limit before it judges the request, unless the request shrinks.
func TestScaleReplicasUnderALimit(t *testing.T) {
	h, st, plain, multi := replicaFixture(t)
	for _, tc := range []struct {
		dep  *store.Deployment
		body string
	}{
		{plain, `{"replicas":2}`},
		{plain, `{"replicas":3,"remove":["plain-0"]}`},
		{plain, `{"replicas":0}`},
		{plain, `{"replicas":1025}`},
		{plain, `{"replicas":1,"place_on":["pd-a"]}`},
		{plain, `{"units":[{"node_uuid":"pd-a"}]}`},
		{multi, `{"replicas":1}`},
		{multi, twoUnits},
	} {
		wantScaling(t, askScaling(h.scaleReplicas, tc.dep.ID, tc.body, "", platformReducingKey{}), http.StatusForbidden, growthWire)
		wantNotScaled(t, h, st, tc.dep)
	}
	wantScaling(t, askScaling(h.scaleReplicas, plain.ID, `{"replicas":1,"remove":["nope"]}`, "", platformReducingKey{}), http.StatusBadRequest,
		`{"code":"REPLICAS_REMOVE_INVALID","error":"a named instance does not fill a replica of this deployment","params":{"instance":"nope"}}`)
	wantNotScaled(t, h, st, plain)
	if rec := askScaling(h.scaleReplicas, plain.ID, `{"replicas":1}`, "", platformReducingKey{}); rec.Code != http.StatusOK || mustDeployment(t, st, plain.ID).Replicas != 1 {
		t.Fatalf("a shrink = %d %s", rec.Code, rec.Body)
	}
}

// While growth is refused a PD update that grows a role is, and one that
// shrinks it is served.
func TestUpdatePDWhileGrowthIsRefused(t *testing.T) {
	h, st, created := createPDForOps(t)
	dep := mustDeployment(t, st, created.ID)
	wantScaling(t, askScaling(h.updatePD, dep.ID, threePrefill, "", platformGrowthKey{}), http.StatusForbidden, growthWire)
	wantNotScaled(t, h, st, dep)
	if rec := askScaling(h.updatePD, dep.ID, onePrefill, "", platformGrowthKey{}); rec.Code != http.StatusOK {
		t.Fatalf("a shrink = %d %s", rec.Code, rec.Body)
	}
}

// A changed count is recorded with the numbers before and after and the user
// who asked, when the request names one; a request that changes no count
// records nothing.
func TestScalingEvents(t *testing.T) {
	h, st, plain, multi := replicaFixture(t)
	pd := pdReplicaFixture(t, st).ID
	for _, tc := range []struct {
		name       string
		route      http.HandlerFunc
		id         uint
		body, user string
		want       []string // every entry so far
	}{
		{"a growth", h.scaleReplicas, plain.ID, `{"replicas":3}`, "carol", []string{`{"actor":"carol","from":2,"to":3}`}},
		{"the same count", h.scaleReplicas, plain.ID, `{"replicas":3}`, "carol", []string{`{"actor":"carol","from":2,"to":3}`}},
		{"by nobody named", h.scaleReplicas, plain.ID, `{"replicas":1}`, "", []string{`{"actor":"carol","from":2,"to":3}`, `{"from":3,"to":1}`}},
		{"listed units", h.scaleReplicas, multi.ID, twoUnits, "carol", []string{`{"actor":"carol","from":1,"to":2}`}},
		{"the same units", h.scaleReplicas, multi.ID, twoUnits, "carol", []string{`{"actor":"carol","from":1,"to":2}`}},
		{"a PD fallback", h.updatePD, pd, `{"fallback":"fail"}`, "carol", nil},
		{"a PD role", h.updatePD, pd, onePrefill, "carol", []string{`{"actor":"carol","from":2,"role":"prefill","to":1}`}},
	} {
		if rec := askScaling(tc.route, tc.id, tc.body, tc.user, nil); rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", tc.name, rec.Code, rec.Body)
		}
		if got := replicaChanges(t, st, tc.id); !slices.Equal(got, tc.want) {
			t.Fatalf("%s: entries = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Each reason a named node is refused for, in the order they are judged, and
// the nodes hinted once the count is written. The trial of a node places
// nothing on it.
func TestScaleReplicasOnNamedNodes(t *testing.T) {
	r := newAutoRig(t, 4)
	h := &apiHandlers{d: r.deps}
	created := r.mustCreate(t, r.singleBody("one", "vllm/vllm-openai:v0.25.1", ""))
	dep := mustDeployment(t, r.st, created.ID)
	for _, uuid := range []string{"au-2", "au-3"} {
		if _, err := r.st.SetNodeScheduling(uuid, store.NodeCordoned); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.st.SetNodeState("au-3", store.NodeStateOffline); err != nil {
		t.Fatal(err)
	}
	r.occupy(t, "au-4", 0, 1)
	zoned, err := createDeploymentWithRequirements(r.st, &store.Deployment{Name: "zoned", ServedName: "zoned", ModelID: r.modelID, Replicas: 1, State: store.DeployActive}, nodelabel.Requirements{"zone": {"a"}})
	if err != nil {
		t.Fatal(err)
	}
	refused := func(node, reason, more string) string {
		return `{"code":"REPLICAS_PLACE_ON_REFUSED","error":"node ` + node + ` cannot take a new replica: ` + reason + `","params":{` + more + `"node":"` + node + `","reason":"` + reason + `"}}`
	}
	for _, tc := range []struct {
		dep          *store.Deployment
		node, answer string
	}{
		{dep, "au-3", refused("au-3", "offline", "")},
		{dep, "au-2", refused("au-2", "cordoned", "")},
		{zoned, "au-2", refused("au-2", "cordoned", "")},
		{zoned, "au-4", refused("au-4", "requirements", `"detail":"node au-4 does not satisfy zone ∈ {a}",`)},
	} {
		wantScaling(t, askScaling(h.scaleReplicas, tc.dep.ID, `{"replicas":2,"place_on":["`+tc.node+`"]}`, "", nil), http.StatusConflict, tc.answer)
		wantNotScaled(t, h, r.st, tc.dep)
	}
	rec := askScaling(h.scaleReplicas, dep.ID, `{"replicas":3,"place_on":["au-1","au-4"]}`, "", nil)
	code, params := errorBody(t, rec.Body.String())
	if why, _ := params["code"].(string); rec.Code != http.StatusConflict || code != ErrorReplicasPlaceOnRefused || params["node"] != "au-4" || params["reason"] != "no_room" || why == "" {
		t.Fatalf("a full node = %d %s", rec.Code, rec.Body)
	}
	if _, ok := params["params"]; !ok {
		t.Fatalf("a full node's refusal lacks the scheduler's params: %s", rec.Body)
	}
	wantNotScaled(t, h, r.st, dep)

	if rec := askScaling(h.scaleReplicas, dep.ID, `{"replicas":3,"place_on":["au-1","au-1"]}`, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("a free node named twice = %d %s", rec.Code, rec.Body)
	}
	for range 2 {
		node, ok := h.orders().NextPlacementHint(dep.ID)
		if !ok || node != "au-1" {
			t.Fatalf("hint = %q %v, want au-1", node, ok)
		}
		h.orders().ConsumePlacementHint(dep.ID, node)
	}
	insts, err := r.st.InstancesForDeployment(dep.ID)
	if err != nil || len(insts) != 0 {
		t.Fatalf("the trial placed %d instances (%v)", len(insts), err)
	}
}

// afterInstancesRead runs between once, right after the next read of
// instances: after the request read the deployment, before its write.
func afterInstancesRead(t *testing.T, st *store.Store, between func()) {
	t.Helper()
	const name = "test:after_instances_read"
	done := false
	if err := st.DB().Callback().Query().After("gorm:query").Register(name, func(tx *gorm.DB) {
		if done || tx.Statement.Table != "instances" {
			return
		}
		done = true
		between()
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = st.DB().Callback().Query().Remove(name)
		if !done {
			t.Error("nothing ran between the read and the write")
		}
	})
}

// A count is written only while the one read first is still stored: changed
// meanwhile it is 409, deleted meanwhile 404.
func TestScaleReplicasInterleaved(t *testing.T) {
	const body = `{"replicas":1,"remove":["plain-1"]}`
	t.Run("changed", func(t *testing.T) {
		h, st, plain, _ := replicaFixture(t)
		afterInstancesRead(t, st, func() {
			if err := st.DB().Exec("UPDATE deployments SET replicas = 5 WHERE id = ?", plain.ID).Error; err != nil {
				t.Error(err)
			}
		})
		wantScaling(t, askScaling(h.scaleReplicas, plain.ID, body, "", nil), http.StatusConflict, scalingChanged)
		if got := mustDeployment(t, st, plain.ID).Replicas; got != 5 {
			t.Fatalf("replicas = %d, want the other write's 5", got)
		}
		if got := instanceStates(t, st, "plain-1"); got["plain-1"] != proto.InstRunning {
			t.Fatalf("a refused shrink drained: %v", got)
		}
		if got := replicaChanges(t, st, plain.ID); len(got) != 0 {
			t.Fatalf("a refused shrink recorded %v", got)
		}
	})
	t.Run("deleted", func(t *testing.T) {
		h, st, plain, _ := replicaFixture(t)
		afterInstancesRead(t, st, func() {
			if err := st.DeleteDeployment(plain.ID); err != nil {
				t.Error(err)
			}
		})
		wantScaling(t, askScaling(h.scaleReplicas, plain.ID, body, "", nil), http.StatusNotFound, noRowWire)
	})
}

// A deployment that cannot be read is a missing one to both routes, and
// instances that cannot be read, or a write that fails, are a server failure
// that changes and records nothing.
func TestScalingStoreFailures(t *testing.T) {
	h, st, plain, multi := replicaFixture(t)
	pd := pdReplicaFixture(t, st)
	broken, instances := "", false
	failDeployments(t, st, func(statement string) bool { return statement == broken })
	failReads(t, st, "instances", &instances)

	broken = "read"
	for _, route := range []http.HandlerFunc{h.scaleReplicas, h.updatePD} {
		wantScaling(t, askScaling(route, plain.ID, `{}`, "", nil), http.StatusNotFound, `{"code":"NOT_FOUND","error":"injected read failure"}`)
	}
	broken = "update"
	wantScaling(t, askScaling(h.scaleReplicas, plain.ID, `{"replicas":3}`, "", nil), http.StatusInternalServerError, scalingUnwritten)
	wantScaling(t, askScaling(h.scaleReplicas, multi.ID, twoUnits, "", nil), http.StatusInternalServerError, scalingUnwritten)
	wantScaling(t, askScaling(h.updatePD, pd.ID, onePrefill, "", nil), http.StatusInternalServerError, scalingUnwritten)
	broken, instances = "", true
	wantScaling(t, askScaling(h.scaleReplicas, plain.ID, `{"replicas":1,"remove":["plain-1"]}`, "", nil), http.StatusInternalServerError, scalingUnreadable)
	instances = false
	wantNotScaled(t, h, st, plain)
	wantNotScaled(t, h, st, multi)
	wantNotScaled(t, h, st, pd)
}

// The answer is the deployment read after the write: when that read fails
// the count stays written. A single-node deployment's change is recorded by
// then; a multi-node one's is not, its entry takes the count from that read.
func TestScalingUnreadableAfterItsWrite(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		pick       func(plain, multi *store.Deployment) *store.Deployment
		replicas   int
		events     []string
	}{
		{"a count", `{"replicas":3}`, func(plain, _ *store.Deployment) *store.Deployment { return plain }, 3, []string{`{"from":2,"to":3}`}},
		{"units", twoUnits, func(_, multi *store.Deployment) *store.Deployment { return multi }, 2, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, st, plain, multi := replicaFixture(t)
			dep := tc.pick(plain, multi)
			written, healed := false, false
			failDeployments(t, st, func(statement string) bool {
				if statement == "update" {
					written = true
					return false
				}
				return written && !healed
			})
			wantScaling(t, askScaling(h.scaleReplicas, dep.ID, tc.body, "", nil), http.StatusInternalServerError, scalingUnreadable)
			healed = true
			if got := mustDeployment(t, st, dep.ID).Replicas; got != tc.replicas {
				t.Fatalf("replicas = %d, want %d", got, tc.replicas)
			}
			if got := replicaChanges(t, st, dep.ID); !slices.Equal(got, tc.events) {
				t.Fatalf("entries = %v, want %v", got, tc.events)
			}
		})
	}
}

// The response of a count is the deployment as written.
func TestScaleReplicasResponse(t *testing.T) {
	h, st, dep := lifecycleAnswersFixture(t, store.DeployStopped)
	rec := askScaling(h.scaleReplicas, dep.ID, `{"replicas":2}`, "", nil)
	var out struct {
		ID       uint `json:"id"`
		Replicas int  `json:"replicas"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK || out.ID != dep.ID || out.Replicas != 2 {
		t.Fatalf("answer = %d %s (%v)", rec.Code, rec.Body, err)
	}
	if got := mustDeployment(t, st, dep.ID); got.Replicas != 2 || got.State != store.DeployStopped {
		t.Fatalf("stored = %d replicas, %s", got.Replicas, got.State)
	}
}
