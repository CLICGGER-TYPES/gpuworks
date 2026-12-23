package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestTenantEvaluation' ./internal/server/api/

const nodeOriginRefused = `{"code":"BENCHMARK_NODE_ORIGIN_NOT_ALLOWED","error":"this account runs evaluations from the server only, not from a node"}`

// evaluationOrigins is a router over a store with a running deployment in
// each tenant, an endpoint that lists one model, and a node that answers a
// probe as an agent does, counting every call.
type evaluationOrigins struct {
	*tokenRig
	endpoint     string
	artifacts    string
	calls        atomic.Int32
	mine, theirs *store.Deployment
	admin        string // an administrator of tenant 2
	member       string // a member of tenant 2
}

func newEvaluationOrigins(t *testing.T) *evaluationOrigins {
	t.Helper()
	a := newBenchmarkAdmission(t, "evaluation_origins")
	e := &evaluationOrigins{artifacts: a.handlers.d.Benchmarks.ArtifactDir}
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m","object":"model"}]}`))
	}))
	t.Cleanup(endpoint.Close)
	e.endpoint = endpoint.URL
	e.tokenRig = tenantRig(t, a.store, func(d *Deps) {
		signer := d.AuthSigner
		*d = a.handlers.d
		d.AuthSigner = signer
		d.Server = StaticServerSettings{Loopback: "http://127.0.0.1:1"}
		d.CallNode = func(_ context.Context, _ string, method string, _ any) (json.RawMessage, error) {
			e.calls.Add(1)
			if method != proto.RPCBenchProbe {
				return nil, proto.ErrRPCUnknownMethod
			}
			return json.RawMessage(`{"object":"list","data":[{"id":"m","object":"model"}]}`), nil
		}
	})
	e.admin = tenantSession(t, e.tokenRig, 2, "t2-admin", auth.RoleAdmin)
	e.member = tenantSession(t, e.tokenRig, 2, "t2-member", "user")
	e.mine, _ = a.managedTarget(t, "mine")
	node, err := a.store.NodeByUUID("mine")
	if err != nil {
		t.Fatal(err)
	}
	owner, err := a.store.InTenant(2).UserByUsernameContext(t.Context(), "t2-member")
	if err != nil {
		t.Fatal(err)
	}
	if e.theirs, err = createDeployment(a.store, &store.Deployment{TenantID: 2, OwnerAccountID: owner.ID, Name: "theirs", ModelID: benchmarkChatModel(t, a.store, "theirs").ID, ServedName: "theirs", State: store.DeployActive}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.store.CreateInstance(&store.Instance{UUID: "theirs-leader", DeploymentID: e.theirs.ID, NodeID: node.ID, State: proto.InstRunning, APIPort: 31001, GPUIndexes: `[1]`}); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *evaluationOrigins) post(bearer, path, body string) (int, string) {
	rec := e.do(bearer, http.MethodPost, path, body)
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

const evaluationLoad = `"dataset":{"kind":"random","input_tokens":8,"output_tokens":4},"mode":"grid","search":{"concurrency":[1],"isl":[8],"osl":[4],"requests_per_point_multiplier":1},"conflict_policy":"start"`

func (e *evaluationOrigins) external(origin, tokenizer string) string {
	return fmt.Sprintf(`{"name":"run","target_kind":"external","base_url":%q,"model":"m","load_origin":%q,"tokenizer_ref":%q,%s}`, e.endpoint, origin, tokenizer, evaluationLoad)
}

func managedEvaluation(deployment uint, origin, instance string) string {
	return fmt.Sprintf(`{"name":"run","target_kind":"instance","deployment_id":%d,"load_origin":%q,"instance_uuid":%q,"tokenizer_ref":"hf://org/model",%s}`, deployment, origin, instance, evaluationLoad)
}

// An account outside the default tenant, administrator or member, names no
// node as a load origin: creating a run of an external or a managed target,
// probing one and listing its models answer 403 alike for a node that exists
// and one that does not, and no node is called. A single instance is
// measured from its own node, so naming one is refused the same way.
func TestTenantEvaluationFromANodeIsRefused(t *testing.T) {
	e := newEvaluationOrigins(t)
	requests := map[string][2]string{
		"managed, one instance":       {"/api/v1/benchmarks", managedEvaluation(e.theirs.ID, "", "theirs-leader")},
		"managed, one instance, auto": {"/api/v1/benchmarks", managedEvaluation(e.theirs.ID, "auto", "theirs-leader")},
	}
	for _, node := range []string{"mine", "missing", " mine "} {
		requests["external from "+node] = [2]string{"/api/v1/benchmarks", e.external(node, "hf://org/model")}
		requests["managed from "+node] = [2]string{"/api/v1/benchmarks", managedEvaluation(e.theirs.ID, node, "")}
		probe := fmt.Sprintf(`{"node_uuid":%q,"url":%q}`, node, e.endpoint)
		requests["probe from "+node] = [2]string{"/api/v1/benchmarks/probe", probe}
		requests["models from "+node] = [2]string{"/api/v1/benchmarks/models", probe}
	}
	for name, request := range requests {
		for role, bearer := range map[string]string{"administrator": e.admin, "member": e.member} {
			if code, got := e.post(bearer, request[0], request[1]); code != http.StatusForbidden || got != nodeOriginRefused {
				t.Errorf("%s, tenant 2 %s: %d %s, want 403 %s", name, role, code, got, nodeOriginRefused)
			}
		}
	}
	if n := e.calls.Load(); n != 0 {
		t.Errorf("the refused evaluations called a node %d times, want 0", n)
	}
	if runs, err := e.st.ActiveBenchmarkRuns(); err != nil || len(runs) != 0 {
		t.Errorf("runs after the refusals = %+v (%v), want none", runs, err)
	}
}

// "auto", "server" and no origin are the server for an account of another
// tenant, on every route: the run is stored with the server as its origin,
// the probe and the model list are read by the server, and no node is
// called.
func TestTenantEvaluationRunsFromTheServer(t *testing.T) {
	e := newEvaluationOrigins(t)
	for _, origin := range []string{"", "auto", "server"} {
		for target, body := range map[string]string{
			"external": e.external(origin, "hf://org/model"),
			"managed":  managedEvaluation(e.theirs.ID, origin, ""),
		} {
			code, got := e.post(e.member, "/api/v1/benchmarks", body)
			var run benchmarkDTO
			if err := json.Unmarshal([]byte(got), &run); err != nil || code != http.StatusAccepted || run.LoadOrigin != "server" {
				t.Errorf("%s from %q: %d %s (%v), want 202 from the server", target, origin, code, got, err)
			}
		}
		probe := fmt.Sprintf(`{"node_uuid":%q,"url":%q}`, origin, e.endpoint+"/v1")
		if code, got := e.post(e.member, "/api/v1/benchmarks/probe", probe); code != http.StatusOK || got != `{"data":[{"id":"m"}]}` {
			t.Errorf("probe from %q: %d %s, want the endpoint's model", origin, code, got)
		}
		if code, got := e.post(e.member, "/api/v1/benchmarks/models", probe); code != http.StatusOK || !strings.Contains(got, `"models":["m"]`) {
			t.Errorf("models from %q: %d %s, want the endpoint's model", origin, code, got)
		}
	}
	if code, got := e.post(e.member, "/api/v1/benchmarks/probe", `{"node_uuid":"server","url":" "}`); code != http.StatusBadRequest || !strings.Contains(got, `"code":"BENCHMARK_URL_REQUIRED"`) {
		t.Errorf("probe without a url: %d %s, want 400 BENCHMARK_URL_REQUIRED", code, got)
	}
	if n := e.calls.Load(); n != 0 {
		t.Errorf("evaluations from the server called a node %d times, want 0", n)
	}
	// The dictionary tells the form there is no node to offer.
	for bearer, want := range map[string]bool{e.member: true, e.session: false} {
		if rec := e.do(bearer, http.MethodGet, "/api/v1/benchmarks/meta", ""); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"server_origin_only":true`) != want {
			t.Errorf("meta = %d, server_origin_only want %v", rec.Code, want)
		}
	}
}

// The default tenant's evaluations from a node answer as before: the node is
// asked, and the run keeps it as its origin.
func TestTenantEvaluationRuleLeavesTheDefaultTenantAlone(t *testing.T) {
	e := newEvaluationOrigins(t)
	probe := fmt.Sprintf(`{"node_uuid":"mine","url":%q}`, e.endpoint)
	if code, got := e.post(e.session, "/api/v1/benchmarks/probe", probe); code != http.StatusOK || got != `{"object":"list","data":[{"id":"m","object":"model"}]}` {
		t.Errorf("probe = %d %s, want the node's answer", code, got)
	}
	if code, got := e.post(e.session, "/api/v1/benchmarks/models", probe); code != http.StatusOK || !strings.Contains(got, `"models":["m"]`) {
		t.Errorf("models = %d %s", code, got)
	}
	for name, body := range map[string]string{
		"external":     e.external("mine", "hf://org/model"),
		"managed":      managedEvaluation(e.mine.ID, "mine", ""),
		"one instance": managedEvaluation(e.mine.ID, "", "mine-leader"),
	} {
		code, got := e.post(e.session, "/api/v1/benchmarks", body)
		var run benchmarkDTO
		if err := json.Unmarshal([]byte(got), &run); err != nil || code != http.StatusAccepted || run.LoadOrigin != "mine" {
			t.Errorf("%s: %d %s (%v), want 202 from the node", name, code, got, err)
		}
	}
	if n := e.calls.Load(); n != 3 {
		t.Errorf("the node was called %d times, want 3 (probe, models, external create)", n)
	}
}

// A tokenizer reference of another tenant's run names no file but a
// tokenizer the server keeps: any other path, another file of the artifact
// directory and a link out of it are refused, and no node is asked.
func TestTenantEvaluationTokenizerNamesNoOtherFile(t *testing.T) {
	e := newEvaluationOrigins(t)
	outside := filepath.Join(t.TempDir(), "tokenizer-outside.json")
	for path, content := range map[string]string{
		outside: `{"model":{}}`,
		filepath.Join(e.artifacts, "detail.json"): `{"model":{}}`,
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(e.artifacts, "tokenizer-link.json")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	for _, reference := range []string{
		outside, link, "/etc/passwd", "file:///etc/passwd", "../tokenizer-x.json",
		filepath.Join(e.artifacts, "detail.json"), e.artifacts + "/../tokenizer-outside.json",
		"artifact://detail.json", "artifact://tokenizer-link.json", "artifact://../tokenizer-outside.json", "artifact://" + outside,
		"engine:/etc/passwd",
	} {
		code, got := e.post(e.member, "/api/v1/benchmarks", e.external("server", reference))
		if code != http.StatusBadRequest || !strings.Contains(got, `"code":"BENCHMARK_TOKENIZER_NOT_MANAGED"`) {
			t.Errorf("tokenizer %q: %d %s, want 400 BENCHMARK_TOKENIZER_NOT_MANAGED", reference, code, got)
		}
	}
	if code, got := e.post(e.member, "/api/v1/benchmarks", e.external("server", benchmarkArtifactTokenizer(t, e.artifacts))); code != http.StatusAccepted {
		t.Errorf("a tokenizer the server keeps: %d %s, want 202", code, got)
	}
	if n := e.calls.Load(); n != 0 {
		t.Errorf("the tokenizer checks called a node %d times, want 0", n)
	}
}
