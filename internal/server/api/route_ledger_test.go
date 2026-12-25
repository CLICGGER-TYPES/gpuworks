package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ledgerWatch sees what the route tables are pinned by (ADR 0147 decision 3
// B): each handler's write ledger as it opens and closes, and every COMMIT
// the store's commit point counts, every node RPC that may change something
// and every outbound call that is not a read, with whether the context it
// went out on carries the handler's ledger. A send while no handler runs is
// counted apart: the session renewal of a login session's non-GET request,
// for one, happens before the handler.
type ledgerWatch struct {
	mu      sync.Mutex
	opened  int
	closed  int
	current *rpccontext.Ledger
	last    *rpccontext.Ledger
	before  map[rpccontext.Send]int
	inside  []watchedSend
}

type watchedSend struct {
	kind    rpccontext.Send
	carried bool
}

func watchLedgers(t *testing.T) *ledgerWatch {
	t.Helper()
	w := &ledgerWatch{before: map[rpccontext.Send]int{}}
	stop := rpccontext.ObserveLedgers(rpccontext.LedgerObserver{
		Opened: func(l *rpccontext.Ledger) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.opened++
			w.current, w.last = l, l
		},
		Closed: func(l *rpccontext.Ledger) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.closed++
			if w.current == l {
				w.current = nil
			}
		},
		Sent: func(ctx context.Context, s rpccontext.Send) {
			w.mu.Lock()
			defer w.mu.Unlock()
			if w.current == nil {
				w.before[s]++
				return
			}
			w.inside = append(w.inside, watchedSend{kind: s, carried: rpccontext.LedgerFrom(ctx) == w.current})
		},
	})
	t.Cleanup(stop)
	return w
}

// reset forgets what was seen before the next request.
func (w *ledgerWatch) reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.opened, w.closed, w.current, w.last = 0, 0, nil, nil
	w.before, w.inside = map[rpccontext.Send]int{}, nil
}

// seen is what the last request showed: handlers opened and closed, sends
// while no handler ran, and the sends while its handler ran.
func (w *ledgerWatch) seen() (opened, closed int, before map[rpccontext.Send]int, inside []watchedSend, ledger *rpccontext.Ledger) {
	w.mu.Lock()
	defer w.mu.Unlock()
	before = make(map[rpccontext.Send]int, len(w.before))
	for k, v := range w.before {
		before[k] = v
	}
	return w.opened, w.closed, before, append([]watchedSend(nil), w.inside...), w.last
}

// ledgerAuth is how a counted request authenticates: a login session's
// cookie, as the console sends it, or a platform token.
type ledgerAuth struct {
	name   string
	cookie *http.Cookie
	bearer string
}

func (a ledgerAuth) send(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if a.cookie != nil {
		req.AddCookie(a.cookie)
	}
	if a.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+a.bearer)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// ledgerRig is a router over a real store with a login session's cookie
// and a platform token of scope for its admin.
func ledgerRig(t *testing.T, scope string, with ...func(*Deps)) (*tokenRig, []ledgerAuth) {
	t.Helper()
	rig := newTokenRig(t, with...)
	cookie, _ := sessionLogin(t, rig.h, "gpuworks-test-password-2026")
	return rig, []ledgerAuth{{name: "cookie", cookie: cookie}, {name: "platform token", bearer: rig.mint(scope)}}
}

// A ledger-complete route marks every send that may change something on
// the request's own ledger: each COMMIT the store's commit point counts
// goes out on a context that carries the handler's ledger (where the
// replicated store's connection layer marks it), and every node RPC and
// outbound call counted is marked (ADR 0147 decision 3 B). A route only a
// login session reaches refuses a platform token before its handler.
func TestLedgerCompleteRoutesMarkEverySend(t *testing.T) {
	type row struct {
		name, method, pattern, path, body string
		// commits says the row must send at least one COMMIT, and rpcs at
		// least one node push, so a row that stopped reaching its write or
		// its push fails instead of passing empty.
		commits, rpcs bool
	}
	covered := map[string]bool{}
	for _, scenario := range []struct {
		name  string
		setup func(t *testing.T, rig *tokenRig, artifacts string) []row
	}{
		{"deployment delete", func(t *testing.T, rig *tokenRig, _ string) []row {
			// Each deployment runs an instance on a node and declares a
			// managed directory, so a force delete re-syncs the node and
			// releases the directory: two pushes after its COMMIT.
			node, err := rig.st.RegisterNode("ledger-delete-node", store.HashToken("ledger-delete-token"), "ledger-delete-node")
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := deploy.CatalogSelection{Dirs: []deploy.ManagedDir{{Name: "ledger-state", MountPath: "/ledger", LimitBytes: 1 << 20}}}.Encode()
			if err != nil {
				t.Fatal(err)
			}
			var rows []row
			for _, force := range []string{"", "?force=true"} {
				name := "ledger-delete" + strings.TrimPrefix(force, "?force=")
				dep, err := createDeployment(rig.st, &store.Deployment{Name: name, CatalogSelectionSnapshot: string(snapshot)})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := rig.st.CreateInstance(&store.Instance{UUID: name + "-instance", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning, APIPort: 31000}); err != nil {
					t.Fatal(err)
				}
				rows = append(rows, row{"delete" + force, http.MethodDelete, "/api/v1/deployments/{id}", fmt.Sprintf("/api/v1/deployments/%d%s", dep.ID, force), "", true, force != ""})
			}
			return rows
		}},
		{"platform token create and delete", func(t *testing.T, rig *tokenRig, _ string) []row {
			bearer := rig.mint(store.PlatformTokenRead)
			id := platformTokenID(t, rig, bearer)
			return []row{
				{"create", http.MethodPost, "/api/v1/platform-tokens", "/api/v1/platform-tokens", `{"name":"ledger-tok","scope":"read"}`, true, false},
				{"delete", http.MethodDelete, "/api/v1/platform-tokens/{id}", fmt.Sprintf("/api/v1/platform-tokens/%d", id), "", true, false},
			}
		}},
		{"deployment draft", func(t *testing.T, rig *tokenRig, _ string) []row {
			w := addLaunchSecrets(t, rig)
			return []row{{"draft", http.MethodGet, "/api/v1/deployments/{id}/draft", fmt.Sprintf("/api/v1/deployments/%d/draft", w.deployment), "", false, false}}
		}},
		{"benchmark create", func(t *testing.T, rig *tokenRig, artifacts string) []row {
			// A node load origin probes the endpoint from the node (a
			// node RPC that is not read-only) and pushes the admitted run
			// to it; an instance target is measured from the instance's
			// own node and pushed there too (benchmarks.go).
			node, err := rig.st.RegisterNode("ledger-bench-node", store.HashToken("ledger-bench-token"), "ledger-bench-node")
			if err != nil {
				t.Fatal(err)
			}
			model, err := rig.st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/ledger-bench", Revision: "main", Name: "ledger-bench", WeightBytes: 1 << 30, Operations: `[{"type":"openai.chat"}]`})
			if err != nil {
				t.Fatal(err)
			}
			// The instance runs on a node of its own: a run admitted from
			// the first node holds that node as a load origin.
			instanceNode, err := rig.st.RegisterNode("ledger-bench-instance-node", store.HashToken("ledger-bench-instance-token"), "ledger-bench-instance-node")
			if err != nil {
				t.Fatal(err)
			}
			dep, err := createDeployment(rig.st, &store.Deployment{Name: "ledger-bench", ServedName: "ledger-bench", ModelID: model.ID, NodeID: instanceNode.ID, State: store.DeployActive})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := rig.st.CreateInstance(&store.Instance{UUID: "ledger-bench-instance", DeploymentID: dep.ID, NodeID: instanceNode.ID, State: proto.InstRunning, APIPort: 31001}); err != nil {
				t.Fatal(err)
			}
			nodeOrigin := strings.Replace(ledgerBenchmarkBody(t, artifacts), `"load_origin":"server"`, `"load_origin":"`+node.UUID+`"`, 1)
			nodeOrigin = strings.Replace(nodeOrigin, `"tokenizer_ref":"`+benchmarkArtifactTokenizer(t, artifacts)+`"`, `"tokenizer_source":"huggingface","tokenizer_ref":"org/ledger-bench"`, 1)
			instance := fmt.Sprintf(`{"name":"ledger-instance","target_kind":"instance","deployment_id":%d,"instance_uuid":"ledger-bench-instance","tokenizer_source":"huggingface","tokenizer_ref":"org/ledger-bench","dataset":{"kind":"random","input_tokens":8,"output_tokens":4}}`, dep.ID)
			return []row{
				{"external, server origin", http.MethodPost, "/api/v1/benchmarks", "/api/v1/benchmarks", ledgerBenchmarkBody(t, artifacts), true, false},
				{"external, node origin", http.MethodPost, "/api/v1/benchmarks", "/api/v1/benchmarks", nodeOrigin, true, true},
				{"instance target", http.MethodPost, "/api/v1/benchmarks", "/api/v1/benchmarks", instance, true, true},
			}
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			for _, authName := range []string{"cookie", "platform token"} {
				// Each with a store of its own: one run per server at a time.
				t.Run(authName, func(t *testing.T) {
					artifacts := benchmarkArtifactDir(t)
					rig, auths := ledgerRig(t, store.PlatformTokenWrite, func(d *Deps) {
						d.Outside = OutsideSources{AllowPrivateHosts: []string{"127.0.0.1"}}
						d.Benchmarks = BenchmarkHooks{ArtifactDir: artifacts}
						d.NodeSync = ledgerNodeSync{nodeSyncCallbacks{full: func(string) error { return nil }}}
						d.CallNode = ledgerCallNode
					})
					var a ledgerAuth
					for _, candidate := range auths {
						if candidate.name == authName {
							a = candidate
						}
					}
					watch := watchLedgers(t)
					for _, r := range scenario.setup(t, rig, artifacts) {
						key := r.method + " " + r.pattern
						covered[key] = true
						if !ledgerCompleteRoutes[key] {
							t.Errorf("%s is counted here but is not a ledger-complete route", key)
						}
						watch.reset()
						rec := a.send(rig.h, r.method, r.path, r.body)
						opened, closed, _, inside, ledger := watch.seen()
						if sessionOnlyRoute(key) && a.cookie == nil {
							if rec.Code != http.StatusForbidden || opened != 0 {
								t.Errorf("%s (%s) with a %s: status %d, ledgers opened %d; a login-session route refuses a token before its handler", key, r.name, a.name, rec.Code, opened)
							}
							continue
						}
						if rec.Code < 200 || rec.Code > 299 {
							t.Errorf("%s (%s) with a %s: status %d %s: the handler did not run to its answer", key, r.name, a.name, rec.Code, rec.Body)
							continue
						}
						if opened != 1 || closed != 1 {
							t.Errorf("%s (%s) with a %s: ledgers opened %d and closed %d, want one handler", key, r.name, a.name, opened, closed)
						}
						counted := map[rpccontext.Send]int64{}
						for _, s := range inside {
							if !s.carried {
								t.Errorf("%s (%s) with a %s: a %s went out on a context without the request's ledger: nothing marks it", key, r.name, a.name, s.kind)
							}
							counted[s.kind]++
						}
						for _, kind := range []rpccontext.Send{rpccontext.RPCSend, rpccontext.CallSend} {
							if ledger.Marks(kind) != counted[kind] {
								t.Errorf("%s (%s) with a %s: %s marked %d, sent %d", key, r.name, a.name, kind, ledger.Marks(kind), counted[kind])
							}
						}
						if r.method == http.MethodGet && len(inside) != 0 {
							t.Errorf("%s (%s) with a %s: a GET sent %v", key, r.name, a.name, inside)
						}
						if r.commits && counted[rpccontext.CommitSend] == 0 {
							t.Errorf("%s (%s) with a %s: no COMMIT counted; the row no longer reaches its write", key, r.name, a.name)
						}
						if r.rpcs && counted[rpccontext.RPCSend] == 0 {
							t.Errorf("%s (%s) with a %s: no node push counted; the row no longer reaches its pushes", key, r.name, a.name)
						}
					}
				})
			}
		})
	}
	for key := range ledgerCompleteRoutes {
		if !covered[key] {
			t.Errorf("ledger-complete route %s is not counted by this test", key)
		}
	}
}

// ledgerNodeSync is the hub's desired-state pushes as the counting tests see
// them: a request's replay and its managed-directory release are marked and
// counted on the request's context, as the hub does
// (TestARequestsDesiredStatePushesAreMarkedBeforeTheyAreSent); the push
// without a request is counted on a context with no ledger.
type ledgerNodeSync struct{ nodeSyncCallbacks }

func (ledgerNodeSync) ReleaseDeploymentDirsContext(ctx context.Context, _ uint) int {
	rpccontext.Sending(ctx, rpccontext.RPCSend)
	return 1
}

// ledgerCallNode is a node's RPCs as the counting tests see them: a call
// that is not in proto's read-only table is marked on the request's context
// before it is sent, as the hub does (TestAChangingRPCIsMarkedBeforeItIsSent).
// The node answers the benchmark probe with the one model its endpoint
// serves, and refuses any other method as an agent that does not know it.
func ledgerCallNode(ctx context.Context, _, method string, _ any) (json.RawMessage, error) {
	if !proto.ReadOnlyRPC(method) {
		rpccontext.Sending(ctx, rpccontext.RPCSend)
	}
	if method == proto.RPCBenchProbe {
		return json.RawMessage(`{"data":[{"id":"m"}]}`), nil
	}
	return nil, fmt.Errorf("%w: %s", proto.ErrRPCUnknownMethod, method)
}

// sessionOnlyRoute is a route only a login session reaches (sessionOnly).
func sessionOnlyRoute(key string) bool {
	return strings.Contains(key, " /api/v1/platform-tokens")
}

func platformTokenID(t *testing.T, rig *tokenRig, bearer string) uint {
	t.Helper()
	rec := rig.do(rig.session, http.MethodGet, "/api/v1/platform-tokens", "")
	var list struct {
		Items []struct {
			ID     uint   `json:"id"`
			Prefix string `json:"prefix"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	for _, row := range list.Items {
		if row.Prefix != "" && strings.HasPrefix(bearer, row.Prefix) {
			return row.ID
		}
	}
	t.Fatalf("the minted token is not listed: %s", rec.Body)
	return 0
}

// ledgerBenchmarkBody is an external benchmark from the server, its
// endpoint an answering fixture: the probe is a GET (a read) and the run is
// inserted pending, with no executor to start it.
func ledgerBenchmarkBody(t *testing.T, artifacts string) string {
	t.Helper()
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
	}))
	t.Cleanup(fixture.Close)
	return fmt.Sprintf(`{"name":"ledger","target_kind":"external","base_url":%q,"tokenizer_ref":%q,"model":"m","load_origin":"server","dataset":{"kind":"random","input_tokens":8,"output_tokens":4}}`, fixture.URL, benchmarkArtifactTokenizer(t, artifacts))
}
