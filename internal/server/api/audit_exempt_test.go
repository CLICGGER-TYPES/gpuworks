package api

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/agentupgrade"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	clusteridentity "gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// effectWatch records what the server does while a route's handler runs (its
// write ledger is open): the caller's session is renewed before that.
type effectWatch struct {
	mu   sync.Mutex
	open int
	ran  bool

	writes   []string // tables written, or the statement when it is raw SQL
	commits  int
	nodes    []string // calls to a node, by the dependency that made them
	requests []string // outbound requests and connections
	lookups  []string // DNS servers asked
}

func (w *effectWatch) record(into *[]string, what string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.open > 0 {
		*into = append(*into, what)
	}
}

func (w *effectWatch) reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ran, w.commits = false, 0
	w.writes, w.nodes, w.requests, w.lookups = nil, nil, nil, nil
}

// watchEffects watches the ledgers and the process's own ways out: the default
// transport, which the outbound clients clone, and the default resolver. A
// store and the calls to nodes are watched apart (watchStore, watchNodes).
func watchEffects(t *testing.T) *effectWatch {
	t.Helper()
	w := &effectWatch{}
	t.Cleanup(rpccontext.ObserveLedgers(rpccontext.LedgerObserver{
		Opened: func(*rpccontext.Ledger) { w.mu.Lock(); w.open++; w.ran = true; w.mu.Unlock() },
		Closed: func(*rpccontext.Ledger) { w.mu.Lock(); w.open--; w.mu.Unlock() },
		Sent: func(_ context.Context, s rpccontext.Send) {
			switch s {
			case rpccontext.CommitSend:
				w.mu.Lock()
				if w.open > 0 {
					w.commits++
				}
				w.mu.Unlock()
			case rpccontext.RPCSend:
				w.record(&w.nodes, "a call counted as changing a node")
			default:
				w.record(&w.requests, "a request counted as a call")
			}
		},
		Requested: func(req *http.Request) { w.record(&w.requests, req.Method+" "+req.URL.Host) },
	}))
	transport, resolver := http.DefaultTransport, net.DefaultResolver
	counting := transport.(*http.Transport).Clone()
	counting.DisableKeepAlives = true // each request dials, so each is seen
	dialer := &net.Dialer{}
	counting.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		w.record(&w.requests, "dial "+address)
		return dialer.DialContext(ctx, network, address)
	}
	http.DefaultTransport = counting
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(_ context.Context, _, address string) (net.Conn, error) {
		w.record(&w.lookups, address)
		return nil, errors.New("no DNS in this test")
	}}
	t.Cleanup(func() { http.DefaultTransport, net.DefaultResolver = transport, resolver })
	return w
}

// watchStore records every statement of st that writes.
func (w *effectWatch) watchStore(t *testing.T, st *store.Store) {
	t.Helper()
	db := st.DB()
	name := "audit-exempt:" + t.Name()
	table := func(tx *gorm.DB) { w.record(&w.writes, tx.Statement.Table) }
	statement := func(tx *gorm.DB) {
		sql := strings.TrimSpace(tx.Statement.SQL.String())
		switch verb, _, _ := strings.Cut(strings.ToUpper(sql), " "); verb {
		case "", "SELECT", "PRAGMA", "EXPLAIN", "SAVEPOINT", "RELEASE", "ROLLBACK":
		case "WITH":
			for _, change := range []string{"INSERT ", "UPDATE ", "DELETE ", "REPLACE "} {
				if strings.Contains(strings.ToUpper(sql), change) {
					w.record(&w.writes, sql)
					return
				}
			}
		default:
			w.record(&w.writes, sql)
		}
	}
	for _, err := range []error{
		db.Callback().Create().Before("gorm:create").Register(name, table),
		db.Callback().Update().Before("gorm:update").Register(name, table),
		db.Callback().Delete().Before("gorm:delete").Register(name, table),
		db.Callback().Raw().After("gorm:raw").Register(name, statement),
		db.Callback().Query().After("gorm:query").Register(name, statement),
		db.Callback().Row().After("gorm:row").Register(name, statement),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
}

// watchNodes records every call to a node made through a function of d, a read
// included, and supplies the functions and the sync and streams d lacks, so a
// handler that skips a missing one is caught too. The other interfaces that
// reach a node are covered by the route's class (route_sessions.go), which
// make check-architecture proves from the source.
func (w *effectWatch) watchNodes(d *Deps) {
	for key, group := range depsMemberGroups {
		if group != memberCall || key == "AgentConnect" {
			continue
		}
		field, ok := depsFunc(d, key)
		if !ok {
			continue
		}
		next := reflect.ValueOf(field.Interface())
		field.Set(reflect.MakeFunc(field.Type(), func(args []reflect.Value) []reflect.Value {
			w.record(&w.nodes, key)
			if !next.IsNil() {
				return next.Call(args)
			}
			out := make([]reflect.Value, field.Type().NumOut())
			for i := range out {
				out[i] = reflect.New(field.Type().Out(i)).Elem()
				if out[i].Type() == reflect.TypeFor[error]() {
					out[i].Set(reflect.ValueOf(errNoNode))
				}
			}
			return out
		}))
	}
	call := func(string) { w.record(&w.nodes, "NodeSync") }
	d.NodeSync = nodeSyncCallbacks{
		full: func(uuid string) error { call(uuid); return errNoNode }, request: call, network: call, redial: call,
		kube: func(uint) { call("") },
	}
	d.NodeStreams = watchedStreams{w}
}

var errNoNode = errors.New("node not connected")

// depsFunc is the function field of d named by a key of depsMemberGroups, one
// level of hook struct deep.
func depsFunc(d *Deps, key string) (reflect.Value, bool) {
	at := reflect.ValueOf(d).Elem()
	for _, name := range strings.Split(key, ".") {
		if at.Kind() != reflect.Struct {
			return at, false
		}
		if at = at.FieldByName(name); !at.IsValid() {
			return at, false
		}
	}
	return at, at.Kind() == reflect.Func && at.CanSet()
}

type watchedStreams struct{ w *effectWatch }

func (s watchedStreams) opened() error {
	s.w.record(&s.w.nodes, "NodeStreams")
	return errNoNode
}
func (s watchedStreams) OpenLogtail(context.Context, string, string) (net.Conn, error) {
	return nil, s.opened()
}
func (s watchedStreams) OpenLargeFileRead(context.Context, string, string) (net.Conn, error) {
	return nil, s.opened()
}
func (s watchedStreams) DataLaneAttached(string) bool                { return false }
func (s watchedStreams) AwaitDataLane(context.Context, string) error { return s.opened() }
func (s watchedStreams) UploadStorageFile(context.Context, string, proto.StreamHeader, io.Reader) (proto.StorageFilesStatus, error) {
	return proto.StorageFilesStatus{}, s.opened()
}
func (s watchedStreams) OpenStorageDownload(context.Context, string, proto.StreamHeader) (proto.StorageDownloadHead, io.ReadCloser, error) {
	return proto.StorageDownloadHead{}, nil, s.opened()
}

// problems is what the handler did that e does not allow. Only a read-only
// computation may reach no node and send nothing; the others are held to their
// writes.
func (w *effectWatch) problems(e auditExemption) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	if !w.ran {
		out = append(out, "the handler did not run")
	}
	for _, written := range w.writes {
		if !slices.Contains(e.writes, written) {
			out = append(out, "it wrote "+written)
		}
	}
	if w.commits != 0 && len(e.writes) == 0 {
		out = append(out, fmt.Sprintf("it committed %d times", w.commits))
	}
	if e.category == auditReadOnlyCompute {
		for _, node := range w.nodes {
			out = append(out, "it called a node: "+node)
		}
	}
	if e.category == auditReadOnlyCompute || !e.fetches {
		for _, request := range w.requests {
			out = append(out, "it sent a request: "+request)
		}
	}
	if !e.resolves && !e.fetches && len(w.lookups) != 0 {
		out = append(out, fmt.Sprintf("it asked DNS %d times", len(w.lookups)))
	}
	return out
}

// exemptRequest is a request that makes an exempt route succeed.
type exemptRequest struct {
	h            http.Handler
	bearer, body string
	path         string
	// done, when set, checks the answer beyond its status.
	done func(body string) bool
}

// Every exempt route of the API but the mounts and the retired ones is sent a
// request it answers 2xx. Its handler writes nothing, or only what its entry
// says. A read-only computation also calls no node, not even to read, and
// sends no request of any kind, except what its entry says. The retired routes
// answer 410.
//
// Known limits: the gateway and the console's files are stand-ins here, so
// their entries rest on review; the recover route of the cluster has a case of
// its own; and a handler that only reads a stored credential, without using it,
// is not seen.
func TestAuditExemptRoutesChangeNothing(t *testing.T) {
	watch := watchEffects(t)
	requests := exemptRequests(t, watch)
	// Answered elsewhere, each with its reason.
	apart := map[string]string{
		"* /v1/*":                   "a mount",
		"* /serve/*":                "a mount",
		"* /api/v1/playground/v1/*": "a mount",
		"* /*":                      "a mount",
		"POST /api/v1/cluster/enrollment/certificate/recover": "TestRecoveringACertificateWritesNothing",
	}
	var routes []string
	for route := range auditExemptRoutes {
		routes = append(routes, route)
	}
	sort.Strings(routes)
	for _, route := range routes {
		e := auditExemptRoutes[route]
		if strings.TrimSpace(e.reason) == "" || !slices.Contains([]auditExemptCategory{auditProbeOrHealth, auditReadOnlyCompute, auditDataPlane,
			auditSessionChunk, auditAgentTelemetry, auditSessionKeepAlive, auditRetiredRoute, auditNarrowSkip}, e.category) {
			t.Errorf("%s needs a reason and one of the closed categories: %+v", route, e)
		}
		if apart[route] != "" {
			continue
		}
		t.Run(route, func(t *testing.T) {
			method, pattern, _ := strings.Cut(route, " ")
			req, ok := requests[route]
			if e.category == auditRetiredRoute {
				req, ok = requests[""], true
				req.path, req.body = routePath(t, pattern), "{}"
			}
			if !ok {
				t.Fatal("no request in exemptRequests makes this route succeed")
			}
			if req.path == "" {
				req.path = pattern
			}
			watch.reset()
			rec := req.send(method)
			switch {
			case e.category == auditRetiredRoute:
				if rec.Code != http.StatusGone {
					t.Errorf("a retired route answers %d %s, want 410", rec.Code, rec.Body)
				}
			case rec.Code < 200 || rec.Code > 299 || req.done != nil && !req.done(rec.Body.String()):
				t.Fatalf("the request did not succeed: %d %s", rec.Code, rec.Body)
			}
			for _, problem := range watch.problems(e) {
				t.Error(problem)
			}
			// The class proves by the source that no handler path calls a
			// node. MCP reaches one only through the requests it makes.
			if class := routeSessionClasses[route]; e.category == auditReadOnlyCompute && class != routeControlPlane && class != routeSessionDisplay && route != "POST /api/v1/mcp" {
				t.Errorf("a read-only computation has the session class %q, which may call a node", class)
			}
		})
	}
}

func (r exemptRequest) send(method string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, r.path, strings.NewReader(r.body))
	req.Header.Set("Content-Type", "application/json")
	if r.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+r.bearer)
	}
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	return rec
}

// exemptRequests prepares, by route, a request that succeeds; "" is the
// administrator's on the common rig.
func exemptRequests(t *testing.T, watch *effectWatch) map[string]exemptRequest {
	t.Helper()
	rig := newSweepRig(t, watch.watchNodes)
	if rec := rig.do(rig.session, http.MethodPut, "/api/v1/mcp/settings", `{"enabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("turn MCP on = %d %s", rec.Code, rec.Body)
	}
	kube, err := rig.st.CreateKubeCluster(store.KubeCluster{Name: "exempt", Namespace: "gpuworks-system", ServerURL: "https://gpuworks.example"})
	if err != nil {
		t.Fatal(err)
	}
	kubeBody, err := json.Marshal(map[string]string{"token": kube.Token, "node_name": "gpu-1", "reason": "host_agent_conf"})
	if err != nil {
		t.Fatal(err)
	}
	_, slurm := enrolledSlurmNode(t, rig.tokenRig, "gpu-1")
	watch.watchStore(t, rig.st)

	upgrades, svc := newAgentUpgradeAPIRig(t)
	upgrades.useChannel(newTestChannel(t))
	watch.watchNodes(&upgrades.deps)
	upgrades.router = Router(upgrades.deps)
	preview, err := svc.Preview(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	run, err := svc.Create(t.Context(), agentupgrade.CreateRequest{NodeUUIDs: preview.NodeUUIDs, ExpectedTargetVersion: preview.TargetVersion,
		ExpectedManifestFingerprint: preview.ManifestFingerprint, IdempotencyKey: "exempt", RequestedBy: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	if err := upgrades.store.PauseAgentUpgrade(run.Record.ID, "artifact_unavailable"); err != nil {
		t.Fatal(err)
	}
	watch.watchStore(t, upgrades.store)

	admin := exemptRequest{h: rig.h, bearer: rig.session}
	as := func(r exemptRequest, path, body string) exemptRequest {
		r.path, r.body = path, body
		return r
	}
	sweep := func(route string) exemptRequest {
		_, pattern, _ := strings.Cut(route, " ")
		asked := rig.requests[route]
		if asked.path == "" {
			asked.path = rig.path(t, pattern)
		}
		return as(admin, asked.path, asked.body)
	}
	mcp := as(exemptRequest{h: rig.h, bearer: rig.auths[1].bearer}, "",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"call_api","arguments":{"path":"/api/v1/priority-classes"}}}`)
	mcp.done = func(body string) bool {
		return strings.Contains(body, `"result"`) && !strings.Contains(body, `"isError":true`)
	}
	upgrade := exemptRequest{h: upgrades.router, bearer: upgrades.admin}
	return map[string]exemptRequest{
		"":                                    admin,
		"POST /api/v1/updates/prefetch":       {h: rig.h},
		"POST /api/v1/agent-upgrades/preview": as(upgrade, "", `{"scope":"all"}`),
		"POST /api/v1/agent-upgrades/{id}/continue-preview": as(upgrade, fmt.Sprintf("/api/v1/agent-upgrades/%d/continue-preview", run.Record.ID), `{}`),
		"POST /api/v1/deployments/{id}/units/suggest":       sweep("POST /api/v1/deployments/{id}/units/suggest"),
		"POST /api/v1/inference-templates/evaluate":         as(admin, "", evaluateCallableNoAPI),
		"POST /api/v1/kube/precheck":                        sweep("POST /api/v1/kube/precheck"),
		"POST /api/v1/networks/{id}/tests/estimate":         sweep("POST /api/v1/networks/{id}/tests/estimate"),
		"POST /api/v1/server/outbound-policy/check":         as(admin, "", `{"hosts":["127.0.0.1","sweep.invalid"]}`),
		"POST /api/v1/mcp":                                  mcp,
		"POST /api/v1/ai/ask":                               as(admin, "", `{"task":"ask","question":"what is running?"}`),
		"POST /api/v1/kube/conflict":                        {h: rig.h, body: string(kubeBody)},
		"POST /api/v1/slurm/gpu-nodes": {h: rig.h, bearer: slurm["gpu-1"],
			body: `{"digest":"d1","nodes":[{"name":"gpu-1","state":"idle","gpus":1}]}`},
		"POST /api/v1/auth/activity": as(admin, "", ""),
	}
}

// The cluster's recover route answers an admitted key its certificate again and
// writes nothing: the admission, which its bearer paid for, is what changed.
func TestRecoveringACertificateWritesNothing(t *testing.T) {
	rig := newMembershipRig(t, &fakeMembership{})
	send := func(path, bearer string, body any) *httptest.ResponseRecorder {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(raw)))
		req.TLS = &tls.ConnectionState{HandshakeComplete: true}
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		rig.h.ServeHTTP(rec, req)
		return rec
	}
	key, err := clusteridentity.NewMemberKey()
	if err != nil {
		t.Fatal(err)
	}
	csr, err := clusteridentity.NewMemberCSR(key)
	if err != nil {
		t.Fatal(err)
	}
	var invitation dto.ClusterInvitationResponse
	rec := send("/api/v1/cluster/invitations", rig.session, struct{}{})
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &invitation) != nil {
		t.Fatalf("invitation = %d %s", rec.Code, rec.Body)
	}
	cluster := strings.Repeat("c", 32)
	if rec := send("/api/v1/cluster/enrollment/certificate", invitation.Token, dto.ClusterCertificateRequest{ClusterID: cluster,
		Protocol: store.ClusterProtocolVersion, Address: "192.0.2.10:9001", CSRPEM: string(csr)}); rec.Code < 200 || rec.Code > 299 {
		t.Fatalf("certificate = %d %s", rec.Code, rec.Body)
	}
	watch := watchEffects(t)
	watch.watchStore(t, rig.st)
	if rec := send("/api/v1/cluster/enrollment/certificate/recover", "", dto.ClusterCertificateRecoveryRequest{ClusterID: cluster,
		Protocol: store.ClusterProtocolVersion, CSRPEM: string(csr)}); rec.Code != http.StatusOK {
		t.Fatalf("recover = %d %s", rec.Code, rec.Body)
	}
	// It reads in transactions, whose COMMIT is counted too; no statement in
	// them writes.
	watch.commits = 0
	for _, problem := range watch.problems(auditExemptRoutes["POST /api/v1/cluster/enrollment/certificate/recover"]) {
		t.Error(problem)
	}
}

// The proof fails a computation that reads a node, that asks another system or
// DNS, or that writes, and a route that writes past its entry.
func TestAuditExemptionProofFailsAnEffect(t *testing.T) {
	watch := watchEffects(t)
	outside := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer outside.Close()
	rig := newTokenRig(t, watch.watchNodes)
	watch.watchStore(t, rig.st)
	get := func(client *http.Client) func(*http.Request) {
		return func(r *http.Request) {
			req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, outside.URL, nil)
			resp, err := client.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			_ = resp.Body.Close()
		}
	}
	compute := auditExemption{category: auditReadOnlyCompute}
	for name, c := range map[string]struct {
		exemption auditExemption
		handler   func(*http.Request)
		want      string
	}{
		"a read-only node call": {compute, func(r *http.Request) {
			_, _ = rig.deps.CallNode(r.Context(), "node", proto.RPCImageInspect, nil)
		}, "it called a node: CallNode"},
		"a node sync":       {compute, func(*http.Request) { rig.deps.NodeSync.RequestSync("node") }, "it called a node: NodeSync"},
		"an outbound GET":   {compute, get(&http.Client{Transport: rpccontext.MarkingTransport{Next: &http.Transport{}}}), "it sent a request: GET "},
		"a plain GET":       {compute, get(&http.Client{}), "it sent a request: dial "},
		"a changing call":   {compute, func(r *http.Request) { rpccontext.Sending(r.Context(), rpccontext.CallSend) }, "it sent a request"},
		"a name looked up":  {compute, func(r *http.Request) { _, _ = net.DefaultResolver.LookupHost(r.Context(), "sweep.invalid") }, "it asked DNS"},
		"a row written":     {compute, func(*http.Request) { _ = rig.st.SetSetting(store.SettingMCPEnabled, "true") }, "it wrote settings"},
		"raw SQL":           {compute, func(*http.Request) { rig.st.DB().Exec("DELETE FROM settings WHERE key = 'none'") }, "it wrote DELETE FROM settings"},
		"another table":     {auditExemption{category: auditAgentTelemetry, writes: []string{"slurm_gpu_nodes"}}, func(*http.Request) { _ = rig.st.SetSetting(store.SettingMCPEnabled, "false") }, "it wrote settings"},
		"telemetry sending": {auditExemption{category: auditAgentTelemetry}, get(&http.Client{}), "it sent a request"},
	} {
		t.Run(name, func(t *testing.T) {
			watch.reset()
			openLedger(http.MethodPost, "/fixture", http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { c.handler(r) })).
				ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/fixture", nil))
			expectProblem(t, watch.problems(c.exemption), c.want)
		})
	}
	watch.reset()
	openLedger(http.MethodPost, "/fixture", http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = rig.st.LookupSettingContext(r.Context(), store.SettingMCPEnabled)
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/fixture", nil))
	if problems := watch.problems(compute); len(problems) != 0 {
		t.Errorf("a handler that only reads has problems: %q", problems)
	}
}

// An exempt route that succeeds is no gap: it raises no counter and logs
// nothing, for the exact route and for a mount of every method.
func TestAnExemptRouteIsNotCountedAsUnreported(t *testing.T) {
	st, memory := auditedStore(t)
	log := captureLog(t)
	rig := newTokenRigOn(t, st, withEveryCoreMount)
	for _, path := range []string{"/api/v1/auth/activity", "/v1/chat/completions"} {
		if rec := rig.do(rig.session, http.MethodPost, path, ""); rec.Code != http.StatusNoContent {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body)
		}
	}
	if n := unreported(st); n != 0 || strings.Contains(log.String(), "audit") {
		t.Errorf("unreported = %d, log = %s", n, log)
	}
	if events := memory.Events(); len(events) != 0 {
		t.Errorf("events = %+v", events)
	}
	if !auditExempts("*", "/v1/*") || !auditExempts(http.MethodPost, "/v1/*") || auditExempts(http.MethodPost, "/api/v1/auth/logout") {
		t.Error("auditExempts does not follow auditExemptRoutes")
	}
}
