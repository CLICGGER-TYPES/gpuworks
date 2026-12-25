package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/debuglog"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// refusalRig is the write routes' probe fixture (TestNoWriteRouteTakesABodyKeyItDoesNotDeclare)
// with the ledger watched: a store with one node, model and deployment, and
// none of the services a route may need, so a route that needs one refuses.
type refusalRig struct {
	h     http.Handler
	token string
	watch *ledgerWatch
}

func newRefusalRig(t *testing.T, tweak func(*Deps)) refusalRig {
	t.Helper()
	st, signer, token := monitorTestToken(t)
	useDefaultImage(t, "vllm", "example/vllm:test")
	// The event bus and the agent connect handler are what every server
	// wires (app.go); without them GET /api/v1/events and GET
	// /api/v1/agent/connect would only show the router's panic recovery.
	d := Deps{Store: st, Bus: st.Bus, AuthSigner: signer, Monitor: &fakeMonitorService{},
		AgentConnect: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }}
	if tweak != nil {
		tweak(&d)
	}
	// The release channel is a local one (the update routes read it); a
	// public source the rig has no stand-in for is refused under this
	// test's name (publicSourceRecorder.forTest), as in tokenRig.
	if d.Outside.Channel == nil {
		d.Outside.Channel = newTestChannel(t).sources().Channel
	}
	if d.Outside.Community == nil {
		d.Outside.Community = publicSources.forTest(t).browser()
	}
	h := Router(d)
	if _, err := st.RegisterNode("1", store.HashToken("token"), "1"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateNodeStatus("1", proto.NodeStatus{
		Sys:  proto.SysInfo{Hostname: "1", Arch: "amd64", GPUVendor: "nvidia", Framework: "cuda", FrameworkVersion: "12.4"},
		GPUs: []proto.GPUInfo{{Index: 0, Name: "NVIDIA H100", Vendor: "nvidia", ArchID: "sm_90", ComputeCapability: "9.0", MemoryTotalBytes: 80 << 30, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/strict", Revision: "main", Name: "strict", WeightBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	rig := refusalRig{h: h, token: token}
	if rec := rig.send(http.MethodPost, "/api/v1/deployments", fmt.Sprintf(`{"name":"strict","model_id":%d,"engine":"vllm","node_uuid":"1","quick_params":{}}`, model.ID)); rec.Code != http.StatusCreated {
		t.Fatalf("seed deployment = %d %s", rec.Code, rec.Body)
	}
	rig.watch = watchLedgers(t)
	return rig
}

func (r refusalRig) send(method, path, body string) *httptest.ResponseRecorder {
	// Bounded: a stream that opens instead of refusing ends here.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+r.token)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	return rec
}

var refusalRouteParam = regexp.MustCompile(`\{[^}]+\}`)

// refusalProofRequest is the request that reaches a registered refusal: the
// route's pattern with every parameter "1", and the write routes' probe body
// for a route that refuses before it reads one, or the body listed here.
var refusalProofBodies = map[string]string{
	// Past the body's checks, to the node RPC the fixture lacks.
	"POST /api/v1/nodes/{uuid}/gpus/recheck": `{"uuid":"GPU-1"}`,
	// Past dry_run, to the cloud accounts the fixture lacks.
	"POST /api/v1/kube/clusters/{uuid}/apply":  `{"dry_run":true}`,
	"POST /api/v1/kube/clusters/{uuid}/remove": `{"dry_run":true}`,
	// A retry of a peer transfer, to the direct retry the fixture lacks.
	"POST /api/v1/images/{id}/nodes/{uuid}/sync/retry": `{"source_node":"1"}`,
	// The last hour, everything: a collection the member is asked for.
	"POST /api/v1/diagnostics/bundles": `{}`,
	// A pull through the pull source rules, to the acquisition the fixture
	// lacks.
	"POST /api/v1/images/{id}/nodes/{uuid}/sync": `{}`,
}

// refusalProofPairBodies are the pairs a route reaches with another body
// than its own in refusalProofBodies.
var refusalProofPairBodies = map[refusalPair]string{
	// A retry with nothing named pulls again, to the acquisition the
	// fixture lacks.
	{"POST /api/v1/images/{id}/nodes/{uuid}/sync/retry", "IMAGE_SYNC_UNAVAILABLE"}: `{}`,
}

// refusalPair is a (route, code) pair of refusalsBeforeWork.
type refusalPair struct{ route, code string }

// refusalsProvenElsewhere are the pairs whose refusal needs a state this
// fixture does not hold (an instance with a log stream, a
// collection kept on another member, a server without its sign-in, a
// member's enrollment listener, a plugin's routes), each proven, ledger
// watched, by the named test.
var refusalsProvenElsewhere = map[refusalPair]string{
	{"GET /api/v1/instances/{uuid}/logs", "SERVICE_UNAVAILABLE"}:                               "TestInstanceLogsAgentAwayAnswersRetryAfter",
	{"GET /api/v1/diagnostics/bundles/{id}", "DIAGNOSTICS_BUNDLE_MEMBER_UNAVAILABLE"}:          "TestDiagnosticsBundlesAcrossClusterMembers",
	{"GET /api/v1/diagnostics/bundles/{id}/download", "DIAGNOSTICS_BUNDLE_MEMBER_UNAVAILABLE"}: "TestDiagnosticsBundlesAcrossClusterMembers",
	{"POST /api/v1/auth/login", "AUTH_NOT_CONFIGURED"}:                                         "TestSignInWithoutAuthIsARefusalBeforeWork",
	{"POST /api/v1/auth/logout", "AUTH_NOT_CONFIGURED"}:                                        "TestSignInWithoutAuthIsARefusalBeforeWork",
	{"POST /api/v1/auth/login/mfa", "AUTH_NOT_CONFIGURED"}:                                     "TestSignInWithoutAuthIsARefusalBeforeWork",
	{"POST /api/v1/auth/login/mfa", "MFA_UNAVAILABLE"}:                                         "TestSecondFactorsWithoutTheKeyAreRefusalsBeforeWork",
	{"POST /api/v1/auth/mfa/totp", "MFA_UNAVAILABLE"}:                                          "TestSecondFactorsWithoutTheKeyAreRefusalsBeforeWork",
	{"POST /api/v1/auth/mfa/{method}/remove", "MFA_UNAVAILABLE"}:                               "TestSecondFactorsWithoutTheKeyAreRefusalsBeforeWork",
	{"GET /api/v1/storages/{id}/files", "STORAGE_FILE_DATA_LANE_UNAVAILABLE"}:                  "TestSharedStorageFilesNodeSelection",
	{"GET /api/v1/storages/{id}/files/download", "STORAGE_FILE_DATA_LANE_UNAVAILABLE"}:         "TestDownloadStorageFileRefusals",
	{"PUT /api/v1/storages/{id}/files/upload", "STORAGE_FILE_DATA_LANE_UNAVAILABLE"}:           "TestUploadStorageFilePrechecksBeforeReadingTheBody",
	{"POST /api/v1/storages/{id}/remount", "NODE_RPC_UNAVAILABLE"}:                             "TestRemountStorageWithoutNodeRPCIsUnavailable",
	{"POST /api/v1/tenants", "TENANT_CAPACITY_NOT_READ"}:                                       "TestTenantCreationBeforeTheCapacityIsReadIsARefusalBeforeWork",
	{"POST /api/v1/cluster/invitations", "CLUSTER_UNAVAILABLE"}:                                "TestEnrollmentIdentityRefusalComesBeforeWork",
	{"POST /api/v1/cluster/enrollment/certificate", "CLUSTER_UNAVAILABLE"}:                     "TestEnrollmentIdentityRefusalComesBeforeWork",
	{"POST /api/v1/cluster/enrollment/certificate/recover", "CLUSTER_UNAVAILABLE"}:             "TestEnrollmentIdentityRefusalComesBeforeWork",
	{"GET /api/v1/cluster/members", "CLUSTER_MEMBERSHIP_UNAVAILABLE"}:                          "TestClusterMembershipUnavailableIsARefusalOnlyBeforeTheChange",
	{"POST /api/v1/cluster/members/remove", "CLUSTER_MEMBERSHIP_UNAVAILABLE"}:                  "TestClusterMembershipUnavailableIsARefusalOnlyBeforeTheChange",
	{"POST /api/v1/cluster/members/replace", "CLUSTER_MEMBERSHIP_UNAVAILABLE"}:                 "TestClusterMembershipUnavailableIsARefusalOnlyBeforeTheChange",
	{"POST /api/v1/deployments", "MATERIAL_NOT_ON_THIS_MEMBER"}:                                "TestDeploymentCreateMissingCatalogPackageIsRefusalBeforeWork",
	{"POST /api/v1/deployments/{id}/catalog-template", "MATERIAL_NOT_ON_THIS_MEMBER"}:          "TestDeploymentCatalogTemplateExportMissingAssetIsRefusalBeforeWork",
	{"POST /api/v1/deployments/{id}/sleep", "SLEEP_TERM_NOT_READY"}:                            "TestRegainedLeaderAPISleepWaitsForTermResetBeforeCrossingFreshWake",
	{"POST /api/v1/deployments/{id}/wake", "SLEEP_TERM_NOT_READY"}:                             "TestRegainedLeaderAPISleepWaitsForTermResetBeforeCrossingFreshWake",
	{"POST /api/v1/instances/{uuid}/sleep", "SLEEP_TERM_NOT_READY"}:                            "TestRegainedLeaderAPISleepWaitsForTermResetBeforeCrossingFreshWake",
	{"POST /api/v1/instances/{uuid}/wake", "SLEEP_TERM_NOT_READY"}:                             "TestRegainedLeaderAPISleepWaitsForTermResetBeforeCrossingFreshWake",
	{"POST /api/v1/inference-templates/clone", "MATERIAL_NOT_ON_THIS_MEMBER"}:                  "TestTemplateCloneMissingCatalogPackageIsRefusalBeforeWork",
	{"POST /api/v1/inference-templates/import", "MATERIAL_NOT_ON_THIS_MEMBER"}:                 "TestTemplateImportOverwriteMissingCatalogPackageIsRefusalBeforeWork",
	{"DELETE /api/v1/x/{plugin}/*", "PLUGIN_BUSY"}:                                             "TestAPluginRouteRefusalStandsOnlyBeforeTheCallIsSent",
	{"DELETE /api/v1/x/{plugin}/*", "PLUGIN_UNAVAILABLE"}:                                      "TestAPluginRouteRefusalStandsOnlyBeforeTheCallIsSent",
	{"GET /api/v1/x/{plugin}/*", "PLUGIN_BUSY"}:                                                "TestAPluginRouteRefusalStandsOnlyBeforeTheCallIsSent",
	{"GET /api/v1/x/{plugin}/*", "PLUGIN_UNAVAILABLE"}:                                         "TestAPluginRouteRefusalStandsOnlyBeforeTheCallIsSent",
	{"PATCH /api/v1/x/{plugin}/*", "PLUGIN_BUSY"}:                                              "TestAPluginRouteRefusalStandsOnlyBeforeTheCallIsSent",
	{"PATCH /api/v1/x/{plugin}/*", "PLUGIN_UNAVAILABLE"}:                                       "TestAPluginRouteRefusalStandsOnlyBeforeTheCallIsSent",
	{"POST /api/v1/x/{plugin}/*", "PLUGIN_BUSY"}:                                               "TestAPluginRouteRefusalStandsOnlyBeforeTheCallIsSent",
	{"POST /api/v1/x/{plugin}/*", "PLUGIN_UNAVAILABLE"}:                                        "TestAPluginRouteRefusalStandsOnlyBeforeTheCallIsSent",
	{"PUT /api/v1/x/{plugin}/*", "PLUGIN_BUSY"}:                                                "TestAPluginRouteRefusalStandsOnlyBeforeTheCallIsSent",
	{"PUT /api/v1/x/{plugin}/*", "PLUGIN_UNAVAILABLE"}:                                         "TestAPluginRouteRefusalStandsOnlyBeforeTheCallIsSent",
	{"POST /api/v1/benchmarks/models", "NODE_SESSION_RECONNECTING"}:                            "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"POST /api/v1/benchmarks/probe", "NODE_SESSION_RECONNECTING"}:                             "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"GET /api/v1/instances/{uuid}/logs", "NODE_SESSION_RECONNECTING"}:                         "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"POST /api/v1/images/{id}/nodes/{uuid}/sync/probe", "NODE_SESSION_RECONNECTING"}:          "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"POST /api/v1/models/local", "NODE_SESSION_RECONNECTING"}:                                 "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"POST /api/v1/models/local/preview", "NODE_SESSION_RECONNECTING"}:                         "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"POST /api/v1/models/{id}/nodes/{uuid}/sync/probe", "NODE_SESSION_RECONNECTING"}:          "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"POST /api/v1/models/{id}/register-path", "NODE_SESSION_RECONNECTING"}:                    "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"PATCH /api/v1/nodes/{uuid}/accelerator", "NODE_SESSION_RECONNECTING"}:                    "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"POST /api/v1/nodes/{uuid}/doctor", "NODE_SESSION_RECONNECTING"}:                          "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"GET /api/v1/nodes/{uuid}/fs", "NODE_SESSION_RECONNECTING"}:                               "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"POST /api/v1/nodes/{uuid}/gpus/recheck", "NODE_SESSION_RECONNECTING"}:                    "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"GET /api/v1/nodes/{uuid}/health-checks/detail", "NODE_SESSION_RECONNECTING"}:             "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"PATCH /api/v1/nodes/{uuid}/runtime", "NODE_SESSION_RECONNECTING"}:                        "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"GET /api/v1/nodes/{uuid}/terminal", "NODE_SESSION_RECONNECTING"}:                         "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"POST /api/v1/nodes/{uuid}/upgrade", "NODE_SESSION_RECONNECTING"}:                         "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"POST /api/v1/storages", "NODE_SESSION_RECONNECTING"}:                                     "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"POST /api/v1/storages/probe", "NODE_SESSION_RECONNECTING"}:                               "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"DELETE /api/v1/storages/{id}/files", "NODE_SESSION_RECONNECTING"}:                        "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"GET /api/v1/storages/{id}/files", "NODE_SESSION_RECONNECTING"}:                           "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"POST /api/v1/storages/{id}/files/mkdir", "NODE_SESSION_RECONNECTING"}:                    "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"POST /api/v1/storages/{id}/files/rename", "NODE_SESSION_RECONNECTING"}:                   "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"POST /api/v1/storages/{id}/scan", "NODE_SESSION_RECONNECTING"}:                           "TestNodeSessionReconnectingIsARefusalBeforeWork",
	{"GET /api/v1/nodes/{uuid}/fs", "NODE_RECONNECTING"}:                                       "TestNodeReadRPCReconnectingIsARefusalBeforeWork",
	{"GET /api/v1/images/nodes/{uuid}/runtime-images", "NODE_RECONNECTING"}:                    "TestNodeReadRPCReconnectingIsARefusalBeforeWork",
	{"POST /api/v1/images/nodes/{uuid}/runtime-images/inspect", "NODE_RECONNECTING"}:           "TestNodeReadRPCReconnectingIsARefusalBeforeWork",
	{"POST /api/v1/images/{id}/nodes/{uuid}/inspect", "NODE_RECONNECTING"}:                     "TestNodeReadRPCReconnectingIsARefusalBeforeWork",
	{"GET /api/v1/storages/{id}/files", "NODE_RECONNECTING"}:                                   "TestNodeReadRPCReconnectingIsARefusalBeforeWork",
	{"POST /api/v1/models/local/preview", "NODE_RECONNECTING"}:                                 "TestNodeReadRPCReconnectingIsARefusalBeforeWork",
	{"POST /api/v1/models/local", "NODE_RECONNECTING"}:                                         "TestNodeReadRPCReconnectingIsARefusalBeforeWork",
	{"POST /api/v1/models/{id}/register-path", "NODE_RECONNECTING"}:                            "TestNodeReadRPCReconnectingIsARefusalBeforeWork",
	{"DELETE /api/v1/models/{id}/nodes/{uuid}", "NODE_RECONNECTING"}:                           "TestNodeReadRPCReconnectingIsARefusalBeforeWork",
	{"DELETE /api/v1/models/{id}/nodes/{uuid}", "NODE_RPC_UNAVAILABLE"}:                        "TestNodeEvictWithoutNodeRPCIsARefusalBeforeWork",
}

// refusalProofDeps are the routes whose registered refusal comes from a
// service the fixture does not have: the route is proven on a fixture with
// that service, as the server wires it, answering the refusal.
var refusalProofDeps = map[string]func(*testing.T, *Deps){
	// The console's batch service over a member whose file's holders do not
	// answer (batch.memberUnavailable, through the app's console adapter).
	"GET /api/v1/batches/{id}/files/{kind}": func(_ *testing.T, d *Deps) {
		d.Batches = &fakeBatches{err: memberUnavailableBatchError()}
	},
	// The real diagnostics over a member that holds no leadership term: a
	// collection is not begun.
	"POST /api/v1/diagnostics/bundles": func(t *testing.T, d *Deps) {
		d.Diagnostics = diagnostics.NewManager(t.TempDir(), debuglog.New(slog.NewTextHandler(io.Discard, nil)), offlineNodes{}, testScope{d.Store}, slog.New(slog.DiscardHandler))
	},
}

// refusalProofPaths are the routes whose parameter must be one of a few
// values to reach the handler's refusal, with the path that has it.
var refusalProofPaths = map[string]string{
	"GET /api/v1/batches/{id}/files/{kind}": "/api/v1/batches/1/files/output",
}

func refusalProofRequest(route string) (method, path, body string) {
	method, pattern, _ := strings.Cut(route, " ")
	path = refusalRouteParam.ReplaceAllString(strings.TrimSuffix(pattern, "/*"), "1")
	if p, ok := refusalProofPaths[route]; ok {
		path = p
	}
	if b, ok := refusalProofBodies[route]; ok {
		return method, path, b
	}
	if _, probed := writeRoutesThatDoNotReadTheProbe[route]; probed {
		return method, path, `{"gwks_unknown_probe":1}`
	}
	return method, path, ""
}

type refusalAnswerBody struct {
	Code  string `json:"code"`
	Retry *bool  `json:"retry"`
}

// Every (route, code) registered as a refusal before work is proven by its
// route: sent with the request that reaches it, the route answers 503 in the
// refusal's shape with that code, its handler's ledger opened and nothing
// sent inside it — no COMMIT, no node RPC that may change something, no
// outbound call (ADR 0147 decision 2).
func TestRefusalsBeforeWorkAreProvenPairs(t *testing.T) {
	shared := newRefusalRig(t, nil)
	tweaked := map[string]refusalRig{}
	for route, tweak := range refusalProofDeps {
		tweaked[route] = newRefusalRig(t, func(d *Deps) { tweak(t, d) })
	}
	// One observer at a time (rpccontext.ObserveLedgers): every rig is
	// built before it, and all are watched by it.
	watch := watchLedgers(t)
	var pairs []string
	for route, codes := range refusalsBeforeWork {
		if enrollmentRoute(route) {
			// Served on the enrollment listener, not by this rig: each
			// pair is proven there by the test refusalsProvenElsewhere
			// names.
			for code := range codes {
				if _, elsewhere := refusalsProvenElsewhere[refusalPair{route, code}]; !elsewhere {
					t.Errorf("(%s, %s) is on the enrollment listener and no test is named to prove it", route, code)
				}
			}
			continue
		}
		rig := shared
		if r, ok := tweaked[route]; ok {
			rig = r
		}
		if readRoutes[route] || ledgerCompleteRoutes[route] {
			t.Errorf("%s is a read or ledger-complete route: any refusal with an empty ledger already stands there", route)
		}
		for code := range codes {
			if _, elsewhere := refusalsProvenElsewhere[refusalPair{route, code}]; elsewhere {
				continue
			}
			pairs = append(pairs, route+" "+code)
			watch.reset()
			method, path, body := refusalProofRequest(route)
			if b, ok := refusalProofPairBodies[refusalPair{route, code}]; ok {
				body = b
			}
			rec := rig.send(method, path, body)
			var answer refusalAnswerBody
			_ = json.Unmarshal(rec.Body.Bytes(), &answer)
			if rec.Code != http.StatusServiceUnavailable || answer.Code != code || answer.Retry == nil {
				t.Errorf("(%s, %s): the route answered %d %s, not the refusal", route, code, rec.Code, rec.Body)
				continue
			}
			opened, _, _, inside, _ := watch.seen()
			if opened != 1 || len(inside) != 0 {
				t.Errorf("(%s, %s): ledgers opened %d, sent %v before the refusal; want one handler that sent nothing", route, code, opened, inside)
			}
		}
	}
	for route := range refusalProofDeps {
		if len(refusalsBeforeWork[route]) == 0 {
			t.Errorf("refusalProofDeps wires %s, which registers no refusal", route)
		}
	}
	for pair := range refusalsProvenElsewhere {
		if !refusalsBeforeWork[pair.route][pair.code] {
			t.Errorf("refusalsProvenElsewhere names (%s, %s), which is not registered", pair.route, pair.code)
		}
	}
	sort.Strings(pairs)
	t.Logf("%d registered pairs proven: %v", len(pairs), pairs)
}

// A refusal this fixture drives a route to before any work is registered,
// unless the route is a read or ledger-complete route where it stands
// anyway: an unregistered one is rewritten to 500
// CLUSTER_WRITE_OUTCOME_UNKNOWN, as if it may have run (ADR 0147 decision
// 2). Every route the router serves is sent once with the request
// refusalProofRequest makes; a refusal that comes before the handler sent
// anything and is answered as an unknown outcome is a pair missing here.
func TestEveryRefusalTheFixtureReachesBeforeWorkIsRegistered(t *testing.T) {
	rig := newRefusalRig(t, nil)
	refused := 0
	_ = chi.Walk(rig.h.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if !strings.HasPrefix(route, "/api/v1/") || route == "/api/v1/auth/logout" || route == "/api/v1/server/restart" || strings.HasPrefix(route, "/api/v1/users/") {
			return nil
		}
		key := method + " " + route
		_, path, body := refusalProofRequest(key)
		rig.watch.reset()
		rec := rig.send(method, path, body)
		var answer struct {
			Code   string         `json:"code"`
			Retry  *bool          `json:"retry"`
			Params map[string]any `json:"params"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &answer)
		_, _, _, inside, _ := rig.watch.seen()
		switch {
		case rec.Code == http.StatusInternalServerError && rec.Body.Len() == 0:
			// The router's panic recovery answers an empty 500: the
			// route reached nothing it answers with.
			t.Errorf("%s panicked: the rig lacks a dependency every server wires, or the handler dereferences nil", key)
		case rec.Code == http.StatusServiceUnavailable:
			refused++
			if answer.Retry == nil {
				t.Errorf("%s answered a 503 that is not a refusal: %s", key, rec.Body)
			}
		case answer.Code == messages.ErrorClusterWriteOutcomeUnknown && answer.Params["refused_code"] != nil && len(inside) == 0:
			t.Errorf("%s refuses with %v before it sent anything, and is answered as an unknown outcome: register (route, code) in refusalsBeforeWork", key, answer.Params["refused_code"])
		}
		return nil
	})
	t.Logf("%d routes answered a refusal", refused)
}

// expectRefusalBeforeWork is the proof of a pair refusalsProvenElsewhere
// names, after the request that answered the refusal: (route, code) is
// registered, and the request opened one handler's ledger and sent nothing
// inside it (ADR 0147 decision 2).
func expectRefusalBeforeWork(t *testing.T, watch *ledgerWatch, route, code string) {
	t.Helper()
	if !refusalsBeforeWork[route][code] {
		t.Errorf("(%s, %s) is not registered", route, code)
	}
	if _, elsewhere := refusalsProvenElsewhere[refusalPair{route, code}]; !elsewhere {
		t.Errorf("(%s, %s) is not in refusalsProvenElsewhere", route, code)
	}
	if opened, _, _, inside, _ := watch.seen(); opened != 1 || len(inside) != 0 {
		t.Errorf("(%s, %s): ledgers opened %d, sent %v before the refusal; want one handler that sent nothing", route, code, opened, inside)
	}
	watch.reset()
}

func enrollmentRoute(route string) bool {
	return strings.Contains(route, " /api/v1/cluster/")
}

// servedOn serves h as the router serves route's handler: inside the
// request's scope, with the write ledger opened where the handler begins,
// so a refusal it answers stands or not as it does on the server (ADR 0147
// decision 3 B).
func servedOn(route string, h http.HandlerFunc) http.HandlerFunc {
	method, pattern, _ := strings.Cut(route, " ")
	return answerScope(openLedger(method, pattern, h)).ServeHTTP
}
