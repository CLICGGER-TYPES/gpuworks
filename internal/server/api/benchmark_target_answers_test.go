package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	leaderNotServing   = "target deployment leader is not awake and running"
	instanceNotServing = "the named instance is not awake and running"
	originNotServing   = "no instance of the target deployment is awake and running on the load origin node"
	gatewayOnly        = "a request priority class applies only to a run of a managed deployment measured from the server, whose requests go through the gateway"
)

func targetRefusal(code, text string) benchmarkRefusal {
	return benchmarkRefusal{Code: code, Error: text}
}

// benchmarkTargetAnswers is a PD deployment over two nodes and the handlers
// that create runs of it. A read of the table broken fails; reads lists the
// reads of the tables a target is resolved from, in order.
type benchmarkTargetAnswers struct {
	*benchmarkAdmission
	dep       *store.Deployment
	near, far *store.Node
	broken    string
	reads     []string
}

func newBenchmarkTargetAnswers(t *testing.T) *benchmarkTargetAnswers {
	t.Helper()
	f := &benchmarkTargetAnswers{benchmarkAdmission: newBenchmarkAdmission(t, "")}
	f.handlers.d.Server = StaticServerSettings{Loopback: " http://127.0.0.1:1/ "}
	var err error
	if f.near, err = f.store.RegisterNode("near", store.HashToken("token-near"), "near"); err != nil {
		t.Fatal(err)
	}
	if f.far, err = f.store.RegisterNode("far", store.HashToken("token-far"), "far"); err != nil {
		t.Fatal(err)
	}
	f.dep, err = createDeployment(f.store, &store.Deployment{Name: "pd", ModelID: benchmarkChatModel(t, f.store, "pd").ID, ServedName: "pd-served", State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	// Selection walks them newest first, the last one here.
	for _, inst := range []store.Instance{
		{UUID: "decode-old", NodeID: f.near.ID, Role: "decode", APIPort: 31001, GPUIndexes: `[0]`},
		{UUID: "decode", NodeID: f.near.ID, Role: "decode", APIPort: 31002, GPUIndexes: `[1]`},
		{UUID: "prefill", NodeID: f.near.ID, Role: "prefill", APIPort: 31003, GPUIndexes: `[2,3]`},
		{UUID: "rank-1", NodeID: f.far.ID, Role: "decode", NodeRank: 1, APIPort: 31004, GPUIndexes: `[0]`},
		{UUID: "headless", NodeID: f.far.ID, Role: "decode", Headless: true, APIPort: 31005, GPUIndexes: `[1]`},
		{UUID: "portless", NodeID: f.far.ID, Role: "decode", GPUIndexes: `[2]`},
		{UUID: "asleep", NodeID: f.far.ID, Role: "decode", SleepLevel: 1, APIPort: 31006, GPUIndexes: `[3]`},
		{UUID: "starting", NodeID: f.far.ID, Role: "decode", State: proto.InstStarting, APIPort: 31007, GPUIndexes: `[4]`},
	} {
		inst.DeploymentID = f.dep.ID
		if inst.State == "" {
			inst.State = proto.InstRunning
		}
		if _, err := f.store.CreateInstance(&inst); err != nil {
			t.Fatal(err)
		}
	}
	tables := []string{"deployments", "models", "instances", "nodes", "priority_classes"}
	if err := f.store.DB().Callback().Query().Before("gorm:query").Register("test:benchmark_target_answers", func(tx *gorm.DB) {
		table := tx.Statement.Table
		if !slices.Contains(tables, table) {
			return
		}
		f.reads = append(f.reads, table)
		if table == f.broken {
			_ = tx.AddError(errors.New("injected read of " + table + " failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

// managedBody creates a run of the deployment id with the further fields.
func managedBody(id uint, fields string) string {
	return fmt.Sprintf(`{"name":"aimed","target_kind":"instance","deployment_id":%d%s,"dataset":{"kind":"random","input_tokens":8,"output_tokens":4},"mode":"grid","search":{"concurrency":[1]},"allow_conflict":true}`, id, fields)
}

// aim creates a run of the fixture's deployment.
func (f *benchmarkTargetAnswers) aim(t *testing.T, fields string) *httptest.ResponseRecorder {
	t.Helper()
	f.reads = nil
	return f.create(t, managedBody(f.dep.ID, fields))
}

// aimAs is aim by a caller the router authenticated as claims.
func (f *benchmarkTargetAnswers) aimAs(claims auth.Claims, fields string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/benchmarks", strings.NewReader(managedBody(f.dep.ID, fields)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.handlers.createBenchmark(rec, req.WithContext(context.WithValue(req.Context(), identityKey{}, identity{claims: claims})))
	return rec
}

func wantNoBenchmarkRun(t *testing.T, st *store.Store) {
	t.Helper()
	runs, _, err := st.InTenant(store.DefaultTenantID).BenchmarkRunPage(store.BenchmarkRunFilter{}, 0, 200)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 0 {
		t.Fatalf("refused requests recorded %d runs", len(runs))
	}
}

// createdBenchmarkRun is the run an accepted create recorded.
func createdBenchmarkRun(t *testing.T, st *store.Store, rec *httptest.ResponseRecorder) *store.BenchmarkRun {
	t.Helper()
	var created struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || rec.Code != http.StatusAccepted {
		t.Fatalf("answer = %d %s, want 202", rec.Code, rec.Body)
	}
	run, err := st.GetBenchmarkRun(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// Which instance a run measures or is described by, from where, and how many
// GPUs it counts. A directly measured instance is counted alone when it is
// named, and with the whole deployment when its node is.
func TestCreateBenchmarkTargetEntries(t *testing.T) {
	f := newBenchmarkTargetAnswers(t)
	const (
		gateway  = "http://127.0.0.1:1/api/v1/playground"
		awake    = 7 // the cards of every awake, running instance
		loopback = "http://127.0.0.1:"
	)
	near, far := f.near.UUID, f.far.UUID
	for _, tc := range []struct {
		name, fields                         string
		origin, url, entry, instance, inRole string
		gpus                                 int
	}{
		{"nothing named", ``, "server", gateway, benchexec.EntryGateway, "decode", "", awake},
		{"auto", `,"load_origin":" auto "`, "server", gateway, benchexec.EntryGateway, "decode", "", awake},
		{"server", `,"load_origin":"server"`, "server", gateway, benchexec.EntryGateway, "decode", "", awake},
		{"a node", fmt.Sprintf(`,"load_origin":" %s "`, near), near, loopback + "31002", benchexec.EntryInstance, "decode", "decode", awake},
		{"an instance", `,"instance_uuid":" decode-old "`, near, loopback + "31001", benchexec.EntryInstance, "decode-old", "decode", 1},
		{"a prefill instance from auto", `,"instance_uuid":"prefill","load_origin":"auto"`, near, loopback + "31003", benchexec.EntryInstance, "prefill", "prefill", 2},
		{"a further rank from its node", fmt.Sprintf(`,"instance_uuid":"rank-1","load_origin":%q`, far), far, loopback + "31004", benchexec.EntryInstance, "rank-1", "decode", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// What the request itself says of the target does not count.
			run := createdBenchmarkRun(t, f.store, f.aim(t, tc.fields+`,"base_url":"http://elsewhere.test","model":"other","num_gpus":99`))
			if run.LoadOrigin != tc.origin || run.BaseURL != tc.url || run.InstanceUUID != tc.instance || run.NumGPUs != tc.gpus || run.Model != "pd-served" || run.DeploymentID != f.dep.ID {
				t.Fatalf("run = %+v, want %+v", run, tc)
			}
			var snapshot benchexec.Snapshot
			if err := json.Unmarshal([]byte(run.TargetSnapshot), &snapshot); err != nil {
				t.Fatal(err)
			}
			if snapshot.Entry != tc.entry || snapshot.InstanceUUID != tc.instance || snapshot.Role != tc.inRole || snapshot.NumGPUs != tc.gpus {
				t.Fatalf("snapshot = %+v, want %+v", snapshot, tc)
			}
		})
	}
}

// A target whose cards are not known leaves the request's own count.
func TestCreateBenchmarkKeepsTheRequestsGPUCount(t *testing.T) {
	f := newBenchmarkTargetAnswers(t)
	if err := f.store.DB().Model(&store.Instance{}).Where("deployment_id = ?", f.dep.ID).Update("gpu_indexes", "").Error; err != nil {
		t.Fatal(err)
	}
	for _, fields := range []string{`,"num_gpus":3`, `,"num_gpus":3,"instance_uuid":"decode"`} {
		if run := createdBenchmarkRun(t, f.store, f.aim(t, fields)); run.NumGPUs != 3 {
			t.Fatalf("%s: %d GPUs, want the request's 3", fields, run.NumGPUs)
		}
	}
}

// Every refusal of a target, and every read of it that fails, with its whole
// answer and what was read by then.
func TestCreateBenchmarkTargetRefusals(t *testing.T) {
	f := newBenchmarkTargetAnswers(t)
	rows := []string{"deployments", "models", "instances"}
	failure := func(table string) benchmarkRefusal {
		return targetRefusal("INTERNAL_ERROR", "injected read of "+table+" failure")
	}
	notServing := func(text string) benchmarkRefusal { return targetRefusal("BENCHMARK_LEADER_NOT_RUNNING", text) }
	wrongOrigin := targetRefusal("BENCHMARK_INSTANCE_ORIGIN", "a single instance is measured from its own node")
	near, far := fmt.Sprintf(`,"load_origin":%q`, f.near.UUID), fmt.Sprintf(`,"load_origin":%q`, f.far.UUID)
	const named = `,"instance_uuid":"decode"`
	for _, tc := range []struct {
		name, fields, broken string
		status               int
		want                 benchmarkRefusal
		reads                []string
	}{
		{"unread deployment", ``, "deployments", 500, failure("deployments"), rows[:1]},
		{"unread model", ``, "models", 500, failure("models"), rows[:2]},
		{"unread instances", ``, "instances", 500, failure("instances"), rows},
		{"unread node of the gateway's instance", ``, "nodes", 500, failure("nodes"), append(slices.Clone(rows), "nodes")},
		{"unread node of a named instance", named, "nodes", 500, failure("nodes"), append(slices.Clone(rows), "nodes")},
		{"unread node of a candidate", near, "nodes", 500, failure("nodes"), append(slices.Clone(rows), "nodes")},
		{"no such instance", `,"instance_uuid":"other"`, "", 409, notServing(instanceNotServing), rows},
		{"asleep", `,"instance_uuid":"asleep"`, "", 409, notServing(instanceNotServing), rows},
		{"starting", `,"instance_uuid":"starting"`, "", 409, notServing(instanceNotServing), rows},
		{"headless", `,"instance_uuid":"headless"`, "", 409, notServing(instanceNotServing), rows},
		{"without a port", `,"instance_uuid":"portless"`, "", 409, notServing(instanceNotServing), rows},
		{"named, from the server", named + `,"load_origin":"server"`, "", 400, wrongOrigin, append(slices.Clone(rows), "nodes")},
		{"named, from another node", named + far, "", 400, wrongOrigin, append(slices.Clone(rows), "nodes")},
		// Both decode leaders are looked at, and both are elsewhere.
		{"a node with no leader", far, "", 409, notServing(originNotServing), append(slices.Clone(rows), "nodes", "nodes")},
		{"no such node", `,"load_origin":"other"`, "", 409, notServing(originNotServing), append(slices.Clone(rows), "nodes", "nodes")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.broken = tc.broken
			defer func() { f.broken = "" }()
			wantBenchmarkRefusal(t, f.aim(t, tc.fields), tc.status, tc.want)
			if !slices.Equal(f.reads, tc.reads) {
				t.Fatalf("read %q, want %q", f.reads, tc.reads)
			}
		})
	}
	wantNoBenchmarkRun(t, f.store)
}

// A request with everything wrong with its target is told of one thing at a
// time, in this order, and of its priority class last.
func TestCreateBenchmarkTargetRefusalOrder(t *testing.T) {
	a := newBenchmarkAdmission(t, "")
	dep, _ := a.managedTarget(t, "order")
	set := func(model any, id uint, column, value string) {
		t.Helper()
		result := a.store.DB().Model(model).Where("id = ?", id).Update(column, value)
		if result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("set %s: %v, %d rows", column, result.Error, result.RowsAffected)
		}
	}
	leader, err := a.store.InstanceByUUID("order-leader")
	if err != nil {
		t.Fatal(err)
	}
	set(&store.Deployment{}, dep.ID, "desired_state", "stopped")
	set(&store.Model{}, dep.ModelID, "operations", `[]`)
	set(&store.Instance{}, leader.ID, "state", proto.InstStopped)
	token := a.token
	a.token = ""
	id := uint(999999)
	inactive := targetRefusal("BENCHMARK_TARGET_INACTIVE", "target deployment is not active")
	for _, step := range []struct {
		status int
		want   benchmarkRefusal
		fix    func()
	}{
		{400, inactive, func() { id = dep.ID }},
		{400, inactive, func() { set(&store.Deployment{}, dep.ID, "desired_state", "active") }},
		{400, targetRefusal("BENCHMARK_CHAT_REQUIRED", "benchmark target must declare the Chat Completions operation"), func() { set(&store.Model{}, dep.ModelID, "operations", `[{"type":"openai.chat"}]`) }},
		{409, targetRefusal("BENCHMARK_LEADER_NOT_RUNNING", leaderNotServing), func() { set(&store.Instance{}, leader.ID, "state", proto.InstRunning) }},
		{401, targetRefusal("AUTHENTICATION_REQUIRED", "authentication required"), func() { a.token = token }},
		// No router placed this handler, so its 503 does not stand
		// (TestCreateBenchmarkWithoutALoopbackAddress has the routed one).
		{500, benchmarkRefusal{
			Code:   "CLUSTER_WRITE_OUTCOME_UNKNOWN",
			Error:  "the request may have taken effect before the cluster refused it (BENCHMARK_SERVER_ORIGIN_UNAVAILABLE); read the result back before doing it again",
			Params: map[string]any{"refused_code": "BENCHMARK_SERVER_ORIGIN_UNAVAILABLE"},
		}, func() { a.handlers.d.Server = StaticServerSettings{Loopback: "http://127.0.0.1:1"} }},
		{400, targetRefusal("PRIORITY_CLASS_NOT_FOUND", "no request priority class is named platinum"), func() {}},
	} {
		wantBenchmarkRefusal(t, a.create(t, managedBody(id, `,"priority_class":" Platinum "`)), step.status, step.want)
		step.fix()
	}
	wantNoBenchmarkRun(t, a.store)
	if run := createdBenchmarkRun(t, a.store, a.create(t, managedBody(id, `,"priority_class":" High "`))); run.PriorityClass != "high" {
		t.Fatalf("stored the class %q, want high", run.PriorityClass)
	}
}

// A server that binds no port it can reach refuses a gateway run before any
// work: a 503 with nothing to send again by itself.
func TestCreateBenchmarkWithoutALoopbackAddress(t *testing.T) {
	f := newBenchmarkTargetAnswers(t)
	f.handlers.d.Server = StaticServerSettings{Loopback: " / "}
	rec := postBenchmark(t, Router(f.handlers.d), f.token, managedBody(f.dep.ID, ``))
	wantBenchmarkRefusal(t, rec, http.StatusServiceUnavailable, targetRefusal("BENCHMARK_SERVER_ORIGIN_UNAVAILABLE", "the server binds no port it can reach itself on"))
	if after := rec.Header().Get("Retry-After"); after != "" {
		t.Fatalf("Retry-After = %q, want none", after)
	}
	wantNoBenchmarkRun(t, f.store)
}

// A gateway run is sent with the caller's own credential: the platform token
// the request came with, or a session token signed for its caller. A direct
// run is sent with the request's key when the engine demands none.
func TestCreateBenchmarkCredential(t *testing.T) {
	f := newBenchmarkTargetAnswers(t)
	box, signer := f.handlers.d.AISecretbox, f.handlers.d.AuthSigner
	const own = `,"api_key":"request-key"`
	key := func(fields string) string {
		t.Helper()
		return benchmarkRunKey(t, f.store, box, createdBenchmarkRun(t, f.store, f.aim(t, fields)).ID)
	}
	caller, err := signer.Verify(f.token)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := signer.Verify(key(own))
	if err != nil || signed.UserID != caller.UserID || signed.SessionID != caller.SessionID {
		t.Fatalf("a session's run is not sent as its caller's session: %v", err)
	}
	if got := key(own + `,"instance_uuid":"decode"`); got != "request-key" {
		t.Fatal("a direct run of a keyless engine is not sent with the request's key")
	}
	platform, _, err := f.store.InTenant(store.DefaultTenantID).CreatePlatformToken(caller.UserID, "benchmark", store.PlatformTokenWrite, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.token = platform
	if key(own) != platform {
		t.Fatal("a platform token's run is not sent with that token")
	}
}

// A session token that cannot be signed refuses the gateway run alone.
func TestCreateBenchmarkUnsignedCredential(t *testing.T) {
	f := newBenchmarkTargetAnswers(t)
	f.handlers.d.AuthSigner = nil
	wantBenchmarkRefusal(t, f.aimAs(platformAdmin, ``), http.StatusInternalServerError, targetRefusal("BENCHMARK_SERVER_ORIGIN_UNAVAILABLE", auth.ErrInvalidToken.Error()))
	wantNoBenchmarkRun(t, f.store)
	createdBenchmarkRun(t, f.store, f.aimAs(platformAdmin, `,"instance_uuid":"decode"`))
}

// A priority class is judged once the target is resolved: who may name one,
// then whether the run goes through the gateway, then whether it exists.
func TestCreateBenchmarkPriorityClassRefusals(t *testing.T) {
	f := newBenchmarkTargetAnswers(t)
	const class, direct = `,"priority_class":" Platinum "`, `,"instance_uuid":"decode"`
	administrator := targetRefusal("ADMINISTRATOR_REQUIRED", "only an administrator may choose a request priority class")
	for _, tc := range []struct {
		name, fields, broken string
		claims               auth.Claims
		status               int
		want                 benchmarkRefusal
		reads                []string
	}{
		{"a member of a target not serving", class + `,"instance_uuid":"asleep"`, "", defaultMember, 409, targetRefusal("BENCHMARK_LEADER_NOT_RUNNING", instanceNotServing), []string{"deployments", "models", "instances"}},
		{"a member of a direct run", class + direct, "", defaultMember, 403, administrator, []string{"deployments", "models", "instances", "nodes"}},
		{"a member", class, "", defaultMember, 403, administrator, []string{"deployments", "models", "instances", "nodes"}},
		{"a direct run", class + direct, "", platformAdmin, 400, targetRefusal("BENCHMARK_PRIORITY_CLASS_GATEWAY", gatewayOnly), []string{"deployments", "models", "instances", "nodes"}},
		{"unread classes", class, "priority_classes", platformAdmin, 500, targetRefusal("INTERNAL_ERROR", "injected read of priority_classes failure"), []string{"deployments", "models", "instances", "nodes", "priority_classes"}},
		{"no such class", class, "", platformAdmin, 400, targetRefusal("PRIORITY_CLASS_NOT_FOUND", "no request priority class is named platinum"), []string{"deployments", "models", "instances", "nodes", "priority_classes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.broken, f.reads = tc.broken, nil
			defer func() { f.broken = "" }()
			wantBenchmarkRefusal(t, f.aimAs(tc.claims, tc.fields), tc.status, tc.want)
			if !slices.Equal(f.reads, tc.reads) {
				t.Fatalf("read %q, want %q", f.reads, tc.reads)
			}
		})
	}
	wantNoBenchmarkRun(t, f.store)
}
