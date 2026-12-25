package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/webterm"
)

// sweepRig is a router with every core mount over a store holding one row of
// each kind the read routes look up, so that a route reaches its store reads
// and answers from a row rather than 404 at its first lookup. Its node calls
// are counted as the hub counts them (TestAChangingRPCIsMarkedBeforeItIsSent)
// and fail: the rig has no agent.
type sweepRig struct {
	*tokenRig
	auths  []ledgerAuth
	params map[string]string
	// requests are the query and body a route needs to reach its reads
	// (read_route_sweep_rows_test.go).
	requests    map[string]sweepRequest
	marketClock *atomic.Int64
	// reached counts the calls into the recording fakes
	// (read_route_sweep_fakes_test.go).
	reached *sweepReached
	// stubbed counts the requests a stand-in mount served (the gateway,
	// the playground's proxy, the agent connect, the install script, the
	// console): a route it serves ran none of the server's code.
	stubbed *atomic.Int64
}

// with changes the dependencies last.
func newSweepRig(t *testing.T, with ...func(*Deps)) *sweepRig {
	t.Helper()
	files := newSweepFiles(t)
	// A distribution source the server reads its channel from: a local
	// signed index that publishes the embedded template catalog again, so
	// the channel's routes answer from it and the sweep asks no public
	// source.
	channel := newTestChannel(t)
	catalog, catalogDigest := republishedCatalog(t)
	channel.publishTemplateCatalog(catalog, catalogDigest, inferencecatalog.PackageSchemaVersion)
	var reached *sweepReached
	stubbed := new(atomic.Int64)
	marketClock := new(atomic.Int64)
	rig, auths := ledgerRig(t, store.PlatformTokenRead, append([]func(*Deps){withEveryCoreMount, func(d *Deps) {
		stub := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			stubbed.Add(1)
			w.WriteHeader(http.StatusNoContent)
		})
		d.AgentConnect, d.InstallSh, d.ProxyV1, d.PlaygroundV1, d.UIHandler = stub, stub, stub, stub, stub
		files.wire(d)
		wireSweepMarket(t, d, marketClock)
		d.Outside.Channel = channel.sources().Channel
		reached = wireRecordingDeps(t, d, d.Store)
		d.Bus = d.Store.Bus
		d.Log = slog.New(slog.DiscardHandler)
		// The web terminal as the server wires it, over the rig's store:
		// admitting a session writes its audit record.
		d.Terminal = webterm.New(d.Store.WebTermRepo())
		d.OpenTerminal = func(string, string, string, uint16, uint16, int) (net.Conn, error) {
			return nil, errors.New("node not connected")
		}
		d.CallNode = func(ctx context.Context, _, method string, _ any) (json.RawMessage, error) {
			if !proto.ReadOnlyRPC(method) {
				rpccontext.Sending(ctx, rpccontext.RPCSend)
			}
			return nil, errors.New("node not connected")
		}
	}}, with...)...)
	st := rig.st
	node, err := st.RegisterNode("sweep-node", store.HashToken("sweep-token"), "sweep-node")
	if err != nil {
		t.Fatal(err)
	}
	// The model declares an inference operation and has a logo on the
	// server's disk; the deployment serves it.
	model, err := st.UpsertModel(&store.Model{Source: "modelscope", SourceID: "org/sweep", Revision: "master", Name: "Sweep", WeightBytes: 1 << 30,
		Operations: `[{"type":"openai.chat"}]`, LogoPath: sweepLogo})
	if err != nil {
		t.Fatal(err)
	}
	dep, err := createDeployment(st, &store.Deployment{Name: "sweep-deployment", ModelID: model.ID})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := st.CreateInstance(&store.Instance{UUID: "sweep-instance", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning, APIPort: 31000})
	if err != nil {
		t.Fatal(err)
	}
	storage, err := st.CreateStorage(&store.Storage{Name: "sweep-storage", Type: proto.StorageLocal, Enabled: true, AllNodes: true, Path: "/sweep"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	image, err := st.UpsertImage(&store.Image{Engine: "vllm", EngineVersion: "0.30.0", Framework: "cuda", FrameworkVersion: "13.0", Arch: "multi",
		ImageRef: "example.invalid/sweep/runner:cuda13.0-vllm0.30.0-r1", Source: "official", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{Name: "sweep", State: "done", Mode: "grid", Model: "sweep-model", KeepDetail: true, DetailCapMB: 1}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	admin, ok := st.VerifyUser("admin", "gpuworks-test-password-2026")
	if !ok {
		t.Fatal("no admin")
	}
	sweep := &sweepRig{tokenRig: rig, auths: auths, params: map[string]string{
		"/deployments/{id}": fmt.Sprintf("/deployments/%d", dep.ID),
		"/models/{id}":      fmt.Sprintf("/models/%d", model.ID),
		"/nodes/{uuid}":     "/nodes/" + node.UUID,
		"/instances/{uuid}": "/instances/" + inst.UUID,
		"/storages/{id}":    fmt.Sprintf("/storages/%d", storage.ID),
		"/images/{id}":      fmt.Sprintf("/images/%d", image.ID),
		"/benchmarks/{id}":  fmt.Sprintf("/benchmarks/%d", run.ID),
		"/users/{id}":       fmt.Sprintf("/users/%d", admin.ID),
		"/tenants/{id}":     fmt.Sprintf("/tenants/%d", store.DefaultTenantID),
	}, requests: map[string]sweepRequest{}, reached: reached, stubbed: stubbed}
	sweep.seedRows(t, files, node, model, run)
	sweep.marketClock = marketClock
	sweep.seedMarketRequests()
	sweep.seedOnlineCatalog(t, catalogDigest)
	return sweep
}

// path is pattern with the rig's rows in place of its parameters, and the
// values no row has (pathParamValues) for the rest.
func (r *sweepRig) path(t *testing.T, pattern string) string {
	path := pattern
	for param, row := range r.params {
		path = strings.ReplaceAll(path, param, row)
	}
	return routePath(t, path)
}

// sweepAnswer is what one request showed: its status, whether its handler
// opened a ledger, and the sends that may change something while it ran.
type sweepAnswer struct {
	status int
	opened int
	sends  []watchedSend
	hung   bool
	// stubbed: a stand-in mount served the request.
	stubbed bool
}

func (r *sweepRig) send(t *testing.T, watch *ledgerWatch, a ledgerAuth, method, pattern string) sweepAnswer {
	t.Helper()
	asked := r.requests[method+" "+pattern]
	if strings.HasPrefix(pattern, "/api/v1/community/") {
		// Make the persisted verification checkpoint due for each request.
		r.marketClock.Add(6 * 60)
	}
	body := asked.body
	if body == "" && !rpccontext.ReadMethod(method) {
		body = "{}"
	}
	path := asked.path
	if path == "" {
		path = r.path(t, pattern)
	}
	if asked.query != "" {
		path += "?" + asked.query
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if a.cookie != nil {
		req.AddCookie(a.cookie)
	}
	if a.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+a.bearer)
	}
	watch.reset()
	stubbedBefore := r.stubbed.Load()
	rec := &streamRecorder{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
	done := make(chan struct{})
	go func() { defer close(done); r.h.ServeHTTP(rec, req) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		return sweepAnswer{hung: true}
	}
	opened, _, _, inside, _ := watch.seen()
	return sweepAnswer{status: rec.Code, opened: opened, sends: inside, stubbed: r.stubbed.Load() != stubbedBefore}
}

// streamRecorder ends a stream the sweep opened: once the handler flushes
// its first frame, the client stays for a little more than one of the
// stream's sign-in re-checks (streamAuthRecheck), so the sweep counts what
// the stream sends while it is open, and then leaves.
type streamRecorder struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
	once   sync.Once
}

func (s *streamRecorder) Flush() {
	s.ResponseRecorder.Flush()
	s.once.Do(func() { time.AfterFunc(streamAuthRecheck+streamAuthRecheck/2, s.cancel) })
}

// Every route whose effect is read (route_effects.go) is a read route or
// excluded with its reason; a new one fails here until it is one or the
// other. A read route is sent with a login session and with a platform
// token over rows of every kind it looks up: with the session its handler
// runs to a 2xx answer, and with either it sends no COMMIT, no node RPC that
// is not read-only and no outbound call that is not a read while its
// handler runs (ADR 0147 decision 3 B). A token a route does not take is
// refused before the handler.
//
// Known limit: only sends made while the handler runs are counted. A
// goroutine the handler starts that sends after the handler returns is not
// seen here; review catches that.
func TestReadRoutesSendNothing(t *testing.T) {
	rig := newSweepRig(t)
	watch := watchLedgers(t)
	readEffect := map[string]bool{}
	for _, route := range inventoryRoutes(t, rig.h) {
		method, pattern := route[0], route[1]
		if routeEffect(method, pattern, nil) != effectRead {
			continue
		}
		key := method + " " + pattern
		readEffect[key] = true
		_, read := readRoutes[key]
		_, excluded := readRouteExclusions[key]
		// GPUWORKS_SWEEP_CLASSIFY=1 logs every route's answers instead of
		// judging them, to move a route between the two lists.
		if os.Getenv("GPUWORKS_SWEEP_CLASSIFY") == "1" {
			var line []string
			for _, a := range rig.auths {
				got := rig.send(t, watch, a, method, pattern)
				var kinds []string
				for _, s := range got.sends {
					kinds = append(kinds, fmt.Sprintf("%s/%v", s.kind, s.carried))
				}
				line = append(line, fmt.Sprintf("%s=%d o%d hung=%v sends[%s]", a.name, got.status, got.opened, got.hung, strings.Join(kinds, ",")))
			}
			t.Logf("CLASSIFY\t%s\t%s", key, strings.Join(line, "\t"))
			continue
		}
		switch {
		case read && excluded:
			t.Errorf("%s is both a read route and excluded", key)
			continue
		case excluded:
			// Where a reason is a fact the sweep sees, it is held to it.
			reason := readRouteExclusions[key]
			if reason == exNoLedger || reason == exWrites || reason == exChangingRPC {
				got := rig.send(t, watch, rig.auths[0], method, pattern)
				if reason == exNoLedger && got.opened != 0 {
					t.Errorf("%s is excluded for opening no ledger, but its handler opened one", key)
				}
				if reason != exNoLedger && len(got.sends) == 0 {
					t.Errorf("%s is excluded for sending, but the sweep saw no send: it may be a read route", key)
				}
			}
			continue
		case !read:
			t.Errorf("%s has effect read but is neither a read route (route_ledger.go) nor excluded with a reason (readRouteExclusions)", key)
			continue
		}
		for _, a := range rig.auths {
			got := rig.send(t, watch, a, method, pattern)
			if got.hung {
				t.Errorf("%s with a %s: no answer within 10s", key, a.name)
				continue
			}
			if a.cookie == nil && got.opened == 0 && (got.status == http.StatusUnauthorized || got.status == http.StatusForbidden) {
				continue // the token is refused before the handler
			}
			if got.stubbed {
				t.Errorf("%s with a %s: a stand-in mount answered; the server's own code did not run", key, a.name)
				continue
			}
			if got.opened != 1 || got.status < 200 || got.status > 299 {
				t.Errorf("%s with a %s: status %d, ledgers opened %d: the handler did not run to its answer", key, a.name, got.status, got.opened)
				continue
			}
			if len(got.sends) != 0 {
				t.Errorf("%s with a %s: the handler sent %v; a read route sends nothing that may change something", key, a.name, got.sends)
			}
		}
	}
	// A dependency a handler would answer 2xx without is a recording fake
	// here; one no read route called means the routes that need it did not
	// run their real path.
	if os.Getenv("GPUWORKS_SWEEP_CLASSIFY") != "1" {
		for _, field := range rig.reached.unreached() {
			t.Errorf("no read route reached Deps.%s: the handlers that need it stopped before it", field)
		}
	}
	var stale []string
	for key := range readRoutes {
		if !readEffect[key] {
			stale = append(stale, "read route "+key)
		}
	}
	for key := range readRouteExclusions {
		if !readEffect[key] {
			stale = append(stale, "exclusion "+key)
		}
	}
	sort.Strings(stale)
	for _, s := range stale {
		t.Errorf("%s is not a route of effect read", s)
	}
}
