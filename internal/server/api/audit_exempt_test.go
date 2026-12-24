package api

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/agentupgrade"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	clusteridentity "gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// exemptRequest is a request that makes an exempt route succeed.
type exemptRequest struct {
	h            http.Handler
	bearer, body string
	path         string
	// done, when set, checks the answer beyond its status.
	done func(body string) bool
}

// Every exempt route of the API but the mounts and the retired ones is sent a
// request it answers 2xx. Its handler, and the work it leaves running, writes
// nothing, or only what its entry says, sends no request of any kind and,
// except for inference, calls no node, not even to read. The retired routes
// answer 410.
//
// Known limits:
//   - The gateway and the console's files are stand-ins, so their entries rest
//     on review. So are the assistant behind ai/ask and mcp, and the notices
//     behind updates/prefetch, whose one write TestRefreshingNoticesWritesOnlyReadMarks
//     of the app package shows.
//   - The recover route of the cluster has a case of its own.
//   - Work handed to a timer or to a goroutine that already ran is not waited for.
//   - A handler that only reads a stored credential, without using it, is not
//     seen.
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
		for _, problem := range auditExemptionProblems(e) {
			t.Errorf("%s: %s", route, problem)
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
			var rec *httptest.ResponseRecorder
			watch.during(t, func() { rec = req.send(method) })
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
	watch.during(t, func() {
		rec = send("/api/v1/cluster/enrollment/certificate/recover", "", dto.ClusterCertificateRecoveryRequest{ClusterID: cluster,
			Protocol: store.ClusterProtocolVersion, CSRPEM: string(csr)})
	})
	if rec.Code != http.StatusOK {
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
	// later runs do after the handler has answered.
	later := func(do func(*http.Request)) func(*http.Request) {
		return func(r *http.Request) {
			r = r.WithContext(context.WithoutCancel(r.Context()))
			go func() { time.Sleep(50 * time.Millisecond); do(r) }()
		}
	}
	callNode := func(r *http.Request) { _, _ = rig.deps.CallNode(r.Context(), "node", proto.RPCImageInspect, nil) }
	for name, c := range map[string]struct {
		exemption auditExemption
		handler   func(*http.Request)
		want      string
	}{
		"a read-only node call":          {compute, callNode, "it called a node: CallNode"},
		"a node call by a probe":         {auditExemption{category: auditProbeOrHealth}, callNode, "it called a node: CallNode"},
		"telemetry reaching a node":      {auditExemption{category: auditAgentTelemetry}, callNode, "it called a node: CallNode"},
		"a row written after the answer": {compute, later(func(*http.Request) { _ = rig.st.SetSetting(store.SettingMCPEnabled, "true") }), "it wrote settings"},
		"a node called after the answer": {compute, later(callNode), "it called a node: CallNode"},
		"a GET sent after the answer":    {compute, later(get(&http.Client{})), "it sent a request: dial "},
		"a node sync":                    {compute, func(*http.Request) { rig.deps.NodeSync.RequestSync("node") }, "it called a node: NodeSync"},
		"an outbound GET":                {compute, get(&http.Client{Transport: rpccontext.MarkingTransport{Next: &http.Transport{}}}), "it sent a request: GET "},
		"a plain GET":                    {compute, get(&http.Client{}), "it sent a request: dial "},
		"a changing call":                {compute, func(r *http.Request) { rpccontext.Sending(r.Context(), rpccontext.CallSend) }, "it sent a request"},
		"a name looked up":               {compute, func(r *http.Request) { _, _ = net.DefaultResolver.LookupHost(r.Context(), "sweep.invalid") }, "it asked DNS"},
		"a row written":                  {compute, func(*http.Request) { _ = rig.st.SetSetting(store.SettingMCPEnabled, "true") }, "it wrote settings"},
		"raw SQL":                        {compute, func(*http.Request) { rig.st.DB().Exec("DELETE FROM settings WHERE key = 'none'") }, "it wrote DELETE FROM settings"},
		"another table":                  {auditExemption{category: auditAgentTelemetry, writes: []string{"slurm_gpu_nodes"}}, func(*http.Request) { _ = rig.st.SetSetting(store.SettingMCPEnabled, "false") }, "it wrote settings"},
		"telemetry sending":              {auditExemption{category: auditAgentTelemetry}, get(&http.Client{}), "it sent a request"},
	} {
		t.Run(name, func(t *testing.T) {
			watch.during(t, func() {
				openLedger(http.MethodPost, "/fixture", http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { c.handler(r) })).
					ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/fixture", nil))
			})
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

	for name, c := range map[string]struct {
		exemption auditExemption
		want      string
	}{
		"a computation that may write": {auditExemption{category: auditReadOnlyCompute, reason: "why", writes: []string{"nodes"}}, "writes nothing"},
		"a computation that may fetch": {auditExemption{category: auditReadOnlyCompute, reason: "why", fetches: true}, "reads nothing outside"},
		"a skip that may write":        {auditExemption{category: auditNarrowSkip, reason: "why", writes: []string{"nodes"}}, "writes nothing"},
		"another category":             {auditExemption{category: "called often", reason: "why"}, "closed set"},
		"no reason":                    {auditExemption{category: auditReadOnlyCompute, reason: " "}, "no reason"},
	} {
		t.Run(name, func(t *testing.T) { expectProblem(t, auditExemptionProblems(c.exemption), c.want) })
	}
}

// An exempt route that succeeds is no gap: it raises no counter and logs
// nothing, for the exact route and for a mount of every method. Without its
// exemption it would be one.
func TestAnExemptRouteIsNotCountedAsUnreported(t *testing.T) {
	st, memory := auditedStore(t)
	log := captureLog(t)
	// Both pass through the mark; the gateway's own mounts never reach it.
	paths := map[string]string{
		"POST /api/v1/auth/activity": "/api/v1/auth/activity",
		"* /api/v1/playground/v1/*":  "/api/v1/playground/v1/chat/completions",
	}
	send := func(rig *tokenRig, path string) {
		t.Helper()
		if rec := rig.do(rig.session, http.MethodPost, path, ""); rec.Code != http.StatusNoContent {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body)
		}
	}
	rig := newTokenRigOn(t, st, withEveryCoreMount)
	for _, path := range paths {
		send(rig, path)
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

	for route, path := range paths {
		entry := auditExemptRoutes[route]
		delete(auditExemptRoutes, route)
		without := Router(rig.deps)
		auditExemptRoutes[route] = entry
		before := unreported(st)
		rec := exemptRequest{h: without, bearer: rig.session, path: path}.send(http.MethodPost)
		if n := unreported(st) - before; rec.Code != http.StatusNoContent || n != 1 {
			t.Errorf("%s without its exemption = %d, counted %d times, want 1", route, rec.Code, n)
		}
	}
}
