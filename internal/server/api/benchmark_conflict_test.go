package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/benchqueue"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// benchmarkAdmission is the smallest cluster an admission decision needs: a
// store, the tokens a create request carries, and the handlers.
type benchmarkAdmission struct {
	store    *store.Store
	handlers *apiHandlers
	token    string
}

func newBenchmarkAdmission(t *testing.T, dsn string) *benchmarkAdmission {
	t.Helper()
	b := bus.New()
	st, err := store.Open(memdb.DSN(t, dsn), b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	signer, err := auth.NewTokenSigner("benchmark-"+dsn, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	token, err := managementSessionTestToken(t, st, signer, auth.Claims{UserID: 1, Username: "admin", Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	box, err := auth.NewSecretbox("benchmark-" + dsn)
	if err != nil {
		t.Fatal(err)
	}
	return &benchmarkAdmission{
		store:    st,
		token:    token,
		handlers: &apiHandlers{d: Deps{Outside: OutsideSources{AllowPrivateHosts: []string{"127.0.0.1"}}, Store: st, Bus: b, AuthSigner: signer, AISecretbox: box, Benchmarks: BenchmarkHooks{ArtifactDir: benchmarkArtifactDir(t)}}},
	}
}

// managedTarget seeds a node hosting the running leader of an active
// deployment, which is what makes an instance-target create resolvable.
func (a *benchmarkAdmission) managedTarget(t *testing.T, name string) (*store.Deployment, *store.Node) {
	t.Helper()
	node, err := a.store.RegisterNode(name, store.HashToken("token-"+name), name)
	if err != nil {
		t.Fatal(err)
	}
	dep, err := createDeployment(a.store, &store.Deployment{Name: name, ModelID: benchmarkChatModel(t, a.store, name).ID, ServedName: name + "-served", State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.store.CreateInstance(&store.Instance{UUID: name + "-leader", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning, APIPort: 31000, GPUIndexes: `[0]`}); err != nil {
		t.Fatal(err)
	}
	return dep, node
}

// activeRun records a run directly: the admission decision reads the persisted
// state, not how the run got there.
func (a *benchmarkAdmission) activeRun(t *testing.T, run store.BenchmarkRun) *store.BenchmarkRun {
	t.Helper()
	if run.State == "" {
		run.State = "running"
	}
	created, err := a.store.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&run, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	return created
}

func (a *benchmarkAdmission) create(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:1/api/v1/benchmarks", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	a.handlers.createBenchmark(rec, req)
	return rec
}

// conflictBody measures from the target's node: node-origin runs are the ones
// that compete for a node's load generator.
func conflictBody(deploymentID uint, origin string, allowConflict bool) string {
	return fmt.Sprintf(`{"name":"new-run","target_kind":"instance","deployment_id":%d,"load_origin":%q,"dataset":{"kind":"random","input_tokens":8,"output_tokens":4},"mode":"grid","search":{"concurrency":[1],"isl":[8],"osl":[4],"requests_per_point_multiplier":1},"allow_conflict":%t}`, deploymentID, origin, allowConflict)
}

// policyBody is conflictBody with a conflict_policy, and allow_conflict only
// when allow is true.
func policyBody(deploymentID uint, origin, policy string, allow bool) string {
	body := strings.TrimSuffix(conflictBody(deploymentID, origin, allow), "}")
	if policy != "" {
		body += fmt.Sprintf(`,"conflict_policy":%q`, policy)
	}
	return body + "}"
}

type benchmarkRefusal struct {
	Error  string         `json:"error"`
	Code   string         `json:"code"`
	Params map[string]any `json:"params"`
}

func decodeBenchmarkRefusal(t *testing.T, rec *httptest.ResponseRecorder) benchmarkRefusal {
	t.Helper()
	var body benchmarkRefusal
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	return body
}

func TestBenchmarkAdmissionFlagsEachKindOfOverlap(t *testing.T) {
	a := newBenchmarkAdmission(t, "benchmark_admission_kinds")
	firstDeployment, sharedNode := a.managedTarget(t, "node-a")
	// A second deployment on the same node is the gap the older checks had:
	// nothing about the load origin or the target deployment matches.
	secondDeployment, err := createDeployment(a.store, &store.Deployment{Name: "second", ModelID: firstDeployment.ModelID, ServedName: "second-served", State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.store.CreateInstance(&store.Instance{UUID: "second-leader", DeploymentID: secondDeployment.ID, NodeID: sharedNode.ID, State: proto.InstRunning, APIPort: 31001}); err != nil {
		t.Fatal(err)
	}
	// A run elsewhere, for the negative cases.
	_, otherNode := a.managedTarget(t, "node-b")

	// One kind per active run, most specific first: a run that shares both the
	// load origin and the target reports the load origin, exactly as the
	// pre-existing check did.
	cases := []struct {
		name     string
		active   store.BenchmarkRun
		wantKind string
	}{
		{
			name:     "same managed target",
			active:   store.BenchmarkRun{TargetKind: "instance", DeploymentID: firstDeployment.ID, InstanceUUID: "node-a-leader", LoadOrigin: "somewhere-else"},
			wantKind: "deployment",
		},
		{
			name:     "same load origin on another deployment",
			active:   store.BenchmarkRun{TargetKind: "instance", DeploymentID: secondDeployment.ID, InstanceUUID: "second-leader", LoadOrigin: sharedNode.UUID},
			wantKind: "load_origin",
		},
		{
			name:     "same target node under different deployments",
			active:   store.BenchmarkRun{TargetKind: "instance", DeploymentID: secondDeployment.ID, InstanceUUID: "second-leader", LoadOrigin: "server"},
			wantKind: "target_node",
		},
		{
			name:     "other node and other origin",
			active:   store.BenchmarkRun{TargetKind: "instance", InstanceUUID: "", LoadOrigin: otherNode.UUID},
			wantKind: "",
		},
		{
			name:     "an external target has no node to share",
			active:   store.BenchmarkRun{TargetKind: "external", LoadOrigin: otherNode.UUID},
			wantKind: "",
		},
		{
			name:     "terminal runs never conflict",
			active:   store.BenchmarkRun{TargetKind: "instance", DeploymentID: firstDeployment.ID, InstanceUUID: "node-a-leader", LoadOrigin: "server", State: "done"},
			wantKind: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stale, _, err := a.store.InTenant(store.DefaultTenantID).BenchmarkRunPage(store.BenchmarkRunFilter{}, 0, 200)
			if err != nil {
				t.Fatal(err)
			}
			for i := range stale {
				if stale[i].State == "queued" || stale[i].State == "pending" || stale[i].State == "running" {
					if err := a.store.InTenant(store.DefaultTenantID).CancelBenchmarkRun(stale[i].ID, "test cleanup"); err != nil {
						t.Fatal(err)
					}
				}
			}
			created := a.activeRun(t, tc.active)
			// The new run measures the first deployment from its own node.
			rec := a.create(t, conflictBody(firstDeployment.ID, sharedNode.UUID, false))
			if tc.wantKind == "" {
				if rec.Code != http.StatusAccepted {
					t.Fatalf("no overlap: status %d %s", rec.Code, rec.Body)
				}
				return
			}
			body := decodeBenchmarkRefusal(t, rec)
			if rec.Code != http.StatusConflict || body.Params["run_id"] != float64(created.ID) || body.Params["kind"] != tc.wantKind {
				t.Fatalf("status %d params %v, want 409 naming run %d as %q", rec.Code, body.Params, created.ID, tc.wantKind)
			}
		})
	}
}

func TestBenchmarkAdmissionRefusesThenAdmitsOnRequest(t *testing.T) {
	a := newBenchmarkAdmission(t, "benchmark_admission_override")
	deployment, node := a.managedTarget(t, "override-node")
	a.activeRun(t, store.BenchmarkRun{Name: "already-running", TargetKind: "instance", DeploymentID: deployment.ID, InstanceUUID: "override-node-leader", LoadOrigin: node.UUID})

	refused := a.create(t, conflictBody(deployment.ID, node.UUID, false))
	if refused.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s", refused.Code, refused.Body.String())
	}
	body := decodeBenchmarkRefusal(t, refused)
	if body.Code != ErrorBenchmarkRunConflict {
		t.Fatalf("code=%s body=%s", body.Code, refused.Body.String())
	}
	// The client composes the sentence it shows, so every fact it needs has to
	// be on the wire: which run, what it overlaps, how many, and the place
	// the run would take if it queued.
	want := map[string]any{"run_id": float64(1), "run_name": "already-running", "kind": "load_origin", "count": float64(1), "queue_position": float64(1)}
	if !reflect.DeepEqual(body.Params, want) {
		t.Fatalf("params=%v", body.Params)
	}
	if runs, _, err := a.store.InTenant(store.DefaultTenantID).BenchmarkRunPage(store.BenchmarkRunFilter{}, 0, 200); err != nil || len(runs) != 1 {
		t.Fatalf("a refused create must persist nothing: runs=%d err=%v", len(runs), err)
	}

	admitted := a.create(t, conflictBody(deployment.ID, node.UUID, true))
	if admitted.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", admitted.Code, admitted.Body.String())
	}
	var created benchmarkDTO
	if err := json.Unmarshal(admitted.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	persisted, err := a.store.GetBenchmarkRun(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	var warnings []string
	if err := json.Unmarshal([]byte(persisted.Warnings), &warnings); err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || warnings[0] != proto.BenchmarkWarningConflictOverridden {
		t.Fatalf("warnings=%v", warnings)
	}
	// An unrelated create still carries no warning: the record marks the
	// override, not the run.
	clean, err := a.store.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{Name: "clean", TargetKind: "external", LoadOrigin: "elsewhere"}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	if clean.Warnings != "" {
		t.Fatalf("unexpected warnings on an unrelated run: %q", clean.Warnings)
	}
}

// Two server-origin runs keep their own code, with the run identity and the
// place the new one would take.
func TestBenchmarkAdmissionServerOriginKeepsItsCode(t *testing.T) {
	rec := httptest.NewRecorder()
	writeBenchmarkConflict(rec, "server", &store.BenchmarkConflictError{Conflicts: 1, Standing: benchqueue.Standing{Position: 2, Blockers: []benchqueue.Blocker{{RunID: 7, RunName: "server-run", Kind: benchqueue.KindLoadOrigin}}}})
	body := decodeBenchmarkRefusal(t, rec)
	if rec.Code != http.StatusConflict || body.Code != ErrorBenchmarkServerActive {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if want := map[string]any{"run_id": float64(7), "run_name": "server-run", "queue_position": float64(2)}; !reflect.DeepEqual(body.Params, want) {
		t.Fatalf("params=%v want %v", body.Params, want)
	}
	// A server run held back by its target node, not by the origin, is an
	// ordinary conflict.
	rec = httptest.NewRecorder()
	writeBenchmarkConflict(rec, "server", &store.BenchmarkConflictError{Conflicts: 1, Standing: benchqueue.Standing{Position: 1, Blockers: []benchqueue.Blocker{{RunID: 8, RunName: "on-node", Kind: benchqueue.KindTargetNode}}}})
	if body := decodeBenchmarkRefusal(t, rec); body.Code != ErrorBenchmarkRunConflict || body.Params["kind"] != "target_node" {
		t.Fatalf("node conflict of a server run: %s", rec.Body)
	}
}

// The run a refusal names can itself be queued (ADR 0124 decision 3), so the
// English fallback names it without claiming it runs, for either code, and
// against a real queued holder.
func TestBenchmarkRefusalDoesNotClaimTheHolderRuns(t *testing.T) {
	a := newBenchmarkAdmission(t, "benchmark_refusal_holder_state")
	deployment, node := a.managedTarget(t, "queued-holder-node")
	a.activeRun(t, store.BenchmarkRun{Name: "holder", TargetKind: "instance", DeploymentID: deployment.ID, InstanceUUID: "queued-holder-node-leader", LoadOrigin: node.UUID})
	if rec := a.create(t, policyBody(deployment.ID, node.UUID, "queue", false)); rec.Code != http.StatusAccepted {
		t.Fatalf("queue: %d %s", rec.Code, rec.Body)
	}
	rec := a.create(t, policyBody(deployment.ID, node.UUID, "refuse", false))
	refusal := decodeBenchmarkRefusal(t, rec)
	if rec.Code != http.StatusConflict || refusal.Params["queue_position"] != float64(2) {
		t.Fatalf("refused behind a queued run: %d %s", rec.Code, rec.Body)
	}
	refusals := []benchmarkRefusal{refusal}
	server := httptest.NewRecorder()
	writeBenchmarkConflict(server, "server", &store.BenchmarkConflictError{Conflicts: 1, Standing: benchqueue.Standing{Position: 2, Blockers: []benchqueue.Blocker{{RunID: 9, RunName: "queued-server-run", Kind: benchqueue.KindLoadOrigin}}}})
	refusals = append(refusals, decodeBenchmarkRefusal(t, server))
	for _, body := range refusals {
		if strings.Contains(strings.ToLower(body.Error), "running") {
			t.Fatalf("%s says the holder is running: %q", body.Code, body.Error)
		}
	}
}

// conflict_policy: refuse is the default, queue creates the run queued and
// answers 202, start is allow_conflict; naming both with different meanings
// is refused.
func TestBenchmarkConflictPolicies(t *testing.T) {
	a := newBenchmarkAdmission(t, "benchmark_conflict_policies")
	deployment, node := a.managedTarget(t, "policy-node")
	holder := a.activeRun(t, store.BenchmarkRun{Name: "holder", TargetKind: "instance", DeploymentID: deployment.ID, InstanceUUID: "policy-node-leader", LoadOrigin: node.UUID})

	if rec := a.create(t, policyBody(deployment.ID, node.UUID, "refuse", false)); rec.Code != http.StatusConflict {
		t.Fatalf("refuse: %d %s", rec.Code, rec.Body)
	}
	rec := a.create(t, policyBody(deployment.ID, node.UUID, "queue", false))
	var queued map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &queued); err != nil || rec.Code != http.StatusAccepted || queued["state"] != "queued" {
		t.Fatalf("queue: %d %s", rec.Code, rec.Body)
	}
	if rec := a.create(t, policyBody(deployment.ID, node.UUID, "start", true)); rec.Code != http.StatusAccepted {
		t.Fatalf("start with allow_conflict: %d %s", rec.Code, rec.Body)
	}
	for _, tc := range []struct {
		policy string
		allow  bool
		code   string
	}{
		{"queue", true, ErrorBenchmarkConflictPolicyAmbiguous},
		{"refuse", true, ErrorBenchmarkConflictPolicyAmbiguous},
		{"later", false, ErrorBenchmarkParameterInvalid},
	} {
		rec := a.create(t, policyBody(deployment.ID, node.UUID, tc.policy, tc.allow))
		if body := decodeBenchmarkRefusal(t, rec); rec.Code != http.StatusBadRequest || body.Code != tc.code {
			t.Fatalf("%s allow=%v: %d %s, want 400 %s", tc.policy, tc.allow, rec.Code, rec.Body, tc.code)
		}
	}
	runs, _, err := a.store.InTenant(store.DefaultTenantID).BenchmarkRunPage(store.BenchmarkRunFilter{}, 0, 200)
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]int{}
	for _, run := range runs {
		states[run.State]++
	}
	if len(runs) != 3 || states["running"] != 1 || states["queued"] != 1 || states["pending"] != 1 || runs[2].ID != holder.ID {
		t.Fatalf("runs %v, want the holder, one queued and one started", states)
	}
}
