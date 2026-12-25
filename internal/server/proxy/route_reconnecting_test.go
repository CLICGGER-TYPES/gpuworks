package proxy

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/proxy/plane"
	"gpuworks.ai/gpuworks/internal/server/proxy/storeplane"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// reconnectingHub behaves as the hub does while a node's agent reconnects:
// the node has no session (Online is false) but was seen recently
// (Reconnecting), and OpenTunnel waits for its next session for a bounded
// budget. When the session registers in time the tunnel opens on it; when it
// does not, OpenTunnel answers the hub's data-lane error.
type reconnectingHub struct {
	engine string // host:port the agent bridges the tunnel to
	budget time.Duration

	mu           sync.Mutex
	online       map[string]bool
	reconnecting map[string]bool
	registered   chan struct{} // closed when the node's next session registers
	opens        []string
	reconnectAsk int
}

func (h *reconnectingHub) Online(uuid string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.online[uuid]
}

func (h *reconnectingHub) Reconnecting(uuid string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reconnectAsk++
	return !h.online[uuid] && h.reconnecting[uuid]
}

func (h *reconnectingHub) register(uuid string) {
	h.mu.Lock()
	h.online[uuid] = true
	h.reconnecting[uuid] = false
	h.mu.Unlock()
	close(h.registered)
}

func (h *reconnectingHub) OpenTunnel(ctx context.Context, uuid, _ string) (net.Conn, error) {
	h.mu.Lock()
	h.opens = append(h.opens, uuid)
	online, waits := h.online[uuid], h.reconnecting[uuid]
	h.mu.Unlock()
	if !online {
		if !waits {
			return nil, fmt.Errorf("node not connected: %s", uuid)
		}
		select {
		case <-h.registered:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(h.budget):
			return nil, fmt.Errorf("%w: node %s has no live agent session", plane.ErrDataLaneUnavailable, uuid)
		}
	}
	return net.Dial("tcp", h.engine)
}

func (h *reconnectingHub) seen() ([]string, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.opens...), h.reconnectAsk
}

// reconnectFixture is one plain deployment with a running replica on each of
// nodes, an engine answering every chat, and a gateway over hub.
func reconnectFixture(t *testing.T, hub *reconnectingHub, nodes ...string) (*Proxy, string) {
	p, key, _ := reconnectFixtureStore(t, hub, nodes...)
	return p, key
}

func reconnectFixtureStore(t *testing.T, hub *reconnectingHub, nodes ...string) (*Proxy, string, *store.Deployment) {
	return reconnectFixtureVia(t, hub, hub, nodes...)
}

// reconnectFixtureVia is reconnectFixtureStore with the gateway built over
// tunnels, a hub that may wrap hub.
func reconnectFixtureVia(t *testing.T, hub *reconnectingHub, tunnels storeplane.AgentTunnels, nodes ...string) (*Proxy, string, *store.Deployment) {
	t.Helper()
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	t.Cleanup(engine.Close)
	hub.engine = strings.TrimPrefix(engine.URL, "http://")
	st, err := store.Open(memdb.DSN(t, "proxy_reconnect_"+strings.ReplaceAll(t.Name(), "/", "_")), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/reconnect", Revision: "main", Name: "reconnect"})
	if err != nil {
		t.Fatal(err)
	}
	var dep *store.Deployment
	for i, uuid := range nodes {
		node, err := st.RegisterNode(uuid, store.HashToken(uuid), uuid)
		if err != nil {
			t.Fatal(err)
		}
		if dep == nil {
			if dep, err = createDeployment(st, &store.Deployment{ModelID: model.ID, NodeID: node.ID, ServedName: "reconnect", Engine: "vllm", State: "active"}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := st.CreateInstance(&store.Instance{UUID: uuid + "-replica", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning, APIPort: 30001 + i}); err != nil {
			t.Fatal(err)
		}
	}
	key, err := st.InTenant(store.DefaultTenantID).CreateAPIKey("reconnect", 0)
	if err != nil {
		t.Fatal(err)
	}
	dep, err = st.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Through the production wrapper: the gateway gets storeplane.Tunnels(hub),
	// as app.go builds it, never the hub itself.
	p := New(storeplane.New(st), storeNetworks(st), storeplane.Tunnels(tunnels), slog.New(slog.NewTextHandler(io.Discard, nil)), 0)
	t.Cleanup(p.Close)
	return p, key, dep
}

func chatThrough(p *Proxy, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"reconnect"}`))
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	p.Handler()(rec, req)
	return rec
}

// A deployment whose only replica is on a node whose agent is reconnecting is
// routed there, and the request rides the hub's wait onto the node's next
// session, instead of being refused at once as offline: the refusal the soak
// counted 106 times in 7 s of one agent reconnect.
func TestRequestRidesTheReconnectOfTheOnlyReplicasNode(t *testing.T) {
	hub := &reconnectingHub{budget: 5 * time.Second, online: map[string]bool{}, reconnecting: map[string]bool{"solo": true}, registered: make(chan struct{})}
	p, key := reconnectFixture(t, hub, "solo")
	go func() {
		time.Sleep(300 * time.Millisecond)
		hub.register("solo")
	}()
	start := time.Now()
	rec := chatThrough(p, key)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body %s, want the request served once the agent reconnected", rec.Code, rec.Body.String())
	}
	if took := time.Since(start); took < 250*time.Millisecond || took > 4*time.Second {
		t.Fatalf("served after %s; want it to have waited for the reconnect and no longer than the budget", took)
	}
	if opens, _ := hub.seen(); len(opens) == 0 || opens[0] != "solo" {
		t.Fatalf("tunnel opens = %v, want the reconnecting node", opens)
	}
}

// When the agent does not come back within the hub's budget the client gets
// the retryable data-lane 503 with its Retry-After, after one budget, not the
// offline refusal and not a second wait.
func TestRequestToAReconnectingNodeThatDoesNotComeBackGetsTheRetryable503(t *testing.T) {
	hub := &reconnectingHub{budget: 300 * time.Millisecond, online: map[string]bool{}, reconnecting: map[string]bool{"solo": true}, registered: make(chan struct{})}
	p, key := reconnectFixture(t, hub, "solo")
	start := time.Now()
	rec := chatThrough(p, key)
	took := time.Since(start)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"DATA_LANE_UNAVAILABLE"`) {
		t.Fatalf("status = %d body %s, want 503 DATA_LANE_UNAVAILABLE", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("the 503 carries no Retry-After")
	}
	if got := rec.Header().Get(proto.RefusalHeader); got != "data_lane_unavailable" {
		t.Fatalf("%s = %q, want data_lane_unavailable", proto.RefusalHeader, got)
	}
	if opens, _ := hub.seen(); len(opens) != 1 {
		t.Fatalf("tunnel opens = %v, want one wait, not a resend after the budget was spent", opens)
	}
	if took > 3*hub.budget {
		t.Fatalf("answered after %s, want about one %s budget", took, hub.budget)
	}
}

// A replica on a connected node is always preferred: a deployment with one
// keeps sending requests there and never waits on the reconnecting node.
func TestAConnectedReplicaIsPreferredOverAReconnectingOne(t *testing.T) {
	hub := &reconnectingHub{budget: 5 * time.Second, online: map[string]bool{"live": true}, reconnecting: map[string]bool{"back": true}, registered: make(chan struct{})}
	p, key := reconnectFixture(t, hub, "back", "live")
	for i := 0; i < 8; i++ {
		if rec := chatThrough(p, key); rec.Code != http.StatusOK {
			t.Fatalf("request %d: status = %d body %s", i, rec.Code, rec.Body.String())
		}
	}
	opens, asked := hub.seen()
	for _, uuid := range opens {
		if uuid != "live" {
			t.Fatalf("tunnel opens = %v, want every request on the connected replica", opens)
		}
	}
	if asked != 0 {
		t.Fatalf("asked %d time(s) whether a node is reconnecting while a connected replica could serve", asked)
	}
}

// A node gone longer than the hub waits for (not reconnecting) is refused as
// offline at once, as before.
func TestANodeGoneLongerThanTheWaitIsStillRefusedAsOffline(t *testing.T) {
	hub := &reconnectingHub{budget: 5 * time.Second, online: map[string]bool{}, reconnecting: map[string]bool{}, registered: make(chan struct{})}
	p, key := reconnectFixture(t, hub, "gone")
	start := time.Now()
	rec := chatThrough(p, key)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"MODEL_NODE_OFFLINE"`) {
		t.Fatalf("status = %d body %s, want 503 MODEL_NODE_OFFLINE", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") != "" || rec.Header().Get(proto.RefusalHeader) != "" {
		t.Fatalf("offline node carried Retry-After=%q refusal=%q, want neither", rec.Header().Get("Retry-After"), rec.Header().Get(proto.RefusalHeader))
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("refused after %s, want at once", took)
	}
	if opens, _ := hub.seen(); len(opens) != 0 {
		t.Fatalf("tunnel opens = %v, want none for a node not waited for", opens)
	}
}

// The same holds where route selection reads the rows itself (no route
// snapshot yet, or one an instance change has passed): the only replica's
// reconnecting node is the target.
func TestRowsReadForTheRequestAlsoRouteToAReconnectingNode(t *testing.T) {
	hub := &reconnectingHub{budget: 5 * time.Second, online: map[string]bool{}, reconnecting: map[string]bool{"solo": true}, registered: make(chan struct{})}
	p, _, dep := reconnectFixtureStore(t, hub, "solo")
	tgt, rejection, _ := p.selectDeploymentInstances(testPlaneDeployment(dep), "reconnect", "", admission{})
	if rejection != nil {
		t.Fatalf("refused %d %q, want the reconnecting node as the target", rejection.status(), rejection.message())
	}
	if tgt.nodeUUID != "solo" {
		t.Fatalf("target node = %q, want the reconnecting one", tgt.nodeUUID)
	}
	tgt.lease.release(outcomeCanceled)
}

// Where the rows are read, a deployment with a replica on a connected node
// routes there and never asks whether the other node is reconnecting: that
// question costs a read of the node's row.
func TestRowsReadForTheRequestNeverAskWhileAConnectedReplicaServes(t *testing.T) {
	hub := &reconnectingHub{budget: 5 * time.Second, online: map[string]bool{"live": true}, reconnecting: map[string]bool{"back": true}, registered: make(chan struct{})}
	p, _, dep := reconnectFixtureStore(t, hub, "back", "live")
	tgt, rejection, _ := p.selectDeploymentInstances(testPlaneDeployment(dep), "reconnect", "", admission{})
	if rejection != nil {
		t.Fatalf("refused %d %q", rejection.status(), rejection.message())
	}
	tgt.lease.release(outcomeCanceled)
	if tgt.nodeUUID != "live" {
		t.Fatalf("target node = %q, want the connected replica", tgt.nodeUUID)
	}
	if _, asked := hub.seen(); asked != 0 {
		t.Fatalf("asked %d time(s) whether a node is reconnecting while a connected replica could serve", asked)
	}
}

// reconnectingPDHub is the PD harness's hub with its node's agent
// reconnecting: no session, Reconnecting true.
type reconnectingPDHub struct {
	*portHub
	mu    sync.Mutex
	opens int
}

func (h *reconnectingPDHub) Online(string) bool       { return false }
func (h *reconnectingPDHub) Reconnecting(string) bool { return true }
func (h *reconnectingPDHub) OpenTunnel(ctx context.Context, node, dst string) (net.Conn, error) {
	h.mu.Lock()
	h.opens++
	h.mu.Unlock()
	return h.portHub.OpenTunnel(ctx, node, dst)
}

// A PD deployment picks its prefill and decode roles on connected nodes: its
// node's agent reconnecting does not route either role there. Routing the
// decode alone would skip the prefill (sequential mode) or refuse for want of
// one (concurrent mode); the request is refused as offline, as before.
func TestPDDeploymentDoesNotRouteToAReconnectingNode(t *testing.T) {
	for _, mode := range []string{"vllm-nixl", "sglang-mooncake"} {
		t.Run(mode, func(t *testing.T) {
			h := newPDHarnessMode(t, mode, 1, "")
			hub := &reconnectingPDHub{portHub: h.hub}
			p := New(storeplane.New(h.st), storeNetworks(h.st), storeplane.Tunnels(hub), slog.New(slog.NewTextHandler(io.Discard, nil)), 0)
			t.Cleanup(p.Close)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(pdChat))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+h.key)
			p.Handler()(rec, req)
			if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"MODEL_NODE_OFFLINE"`) {
				t.Fatalf("status = %d body %s, want 503 MODEL_NODE_OFFLINE", rec.Code, rec.Body.String())
			}
			if rec.Header().Get("Retry-After") != "2" || rec.Header().Get(proto.RefusalHeader) != "model_node_reconnecting" {
				t.Fatalf("PD reconnecting refusal headers: Retry-After=%q refusal=%q, want 2 and model_node_reconnecting",
					rec.Header().Get("Retry-After"), rec.Header().Get(proto.RefusalHeader))
			}
			hub.mu.Lock()
			opens := hub.opens
			hub.mu.Unlock()
			if opens != 0 {
				t.Fatalf("opened %d tunnel(s) to a PD node whose agent is reconnecting", opens)
			}
		})
	}
}

// lockProbeHub is a reconnectingHub whose Reconnecting checks whether the
// gateway's balancer lock is free while it runs: the real one reads the
// node's row, and that lock is what every pick and release of every
// deployment takes.
type lockProbeHub struct {
	*reconnectingHub
	p        *Proxy
	heldOnce bool
}

func (h *lockProbeHub) Reconnecting(uuid string) bool {
	if h.p != nil && !h.p.balancer.mu.TryLock() {
		h.heldOnce = true
	} else if h.p != nil {
		h.p.balancer.mu.Unlock()
	}
	return h.reconnectingHub.Reconnecting(uuid)
}

// Asking whether a node is reconnecting never happens under the balancer's
// lock, on either route path: the question may read a row, and while it did
// under the lock every other deployment's picks and request completions
// waited for it.
func TestReconnectingIsNeverAskedUnderTheBalancerLock(t *testing.T) {
	inner := &reconnectingHub{budget: 5 * time.Second, online: map[string]bool{}, reconnecting: map[string]bool{"solo": true}, registered: make(chan struct{})}
	probe := &lockProbeHub{reconnectingHub: inner}
	q, _, dep := reconnectFixtureVia(t, inner, probe, "solo")
	probe.p = q
	tgt, rejection, _ := q.selectDeploymentInstances(testPlaneDeployment(dep), "reconnect", "", admission{})
	if rejection != nil {
		t.Fatalf("refused %d %q, want the reconnecting node", rejection.status(), rejection.message())
	}
	tgt.lease.release(outcomeCanceled)
	if _, asked := inner.seen(); asked == 0 {
		t.Fatal("never asked whether the node is reconnecting")
	}
	if probe.heldOnce {
		t.Fatal("Reconnecting was asked while the balancer lock was held")
	}
}

// A draining replica is not routed to whatever its node's state: when the
// only replica drains on a reconnecting node, the request gets the answer a
// draining replica on a connected node gets (held as if the deployment slept),
// not the offline refusal and not a tunnel to the node.
func TestADrainingReplicaOnAReconnectingNodeIsAnsweredAsDraining(t *testing.T) {
	answer := func(t *testing.T, online, reconnecting map[string]bool) (int, string, int) {
		hub := &reconnectingHub{budget: 5 * time.Second, online: online, reconnecting: reconnecting, registered: make(chan struct{})}
		p, _, dep := reconnectFixtureStore(t, hub, "solo")
		p.SetDraining(dep.ID, []string{"solo-replica"}, true)
		_, rejection, _ := p.selectDeploymentInstances(testPlaneDeployment(dep), "reconnect", "", admission{})
		opens, _ := hub.seen()
		if rejection == nil {
			return 0, "", len(opens)
		}
		return rejection.status(), rejection.message(), len(opens)
	}
	var wantStatus int
	var wantMsg string
	t.Run("connected", func(t *testing.T) {
		wantStatus, wantMsg, _ = answer(t, map[string]bool{"solo": true}, map[string]bool{})
		if wantStatus == 0 {
			t.Fatal("a draining only replica on a connected node was routed to")
		}
	})
	t.Run("reconnecting", func(t *testing.T) {
		status, msg, opens := answer(t, map[string]bool{}, map[string]bool{"solo": true})
		if status != wantStatus || msg != wantMsg {
			t.Fatalf("got %d %q, want what a draining replica on a connected node gets: %d %q", status, msg, wantStatus, wantMsg)
		}
		if opens != 0 {
			t.Fatalf("opened %d tunnel(s) to a draining replica", opens)
		}
	})
}

// A pinned instance request (playground X-GPUWorks-Instance) on a reconnecting
// node rides OpenTunnel's bounded wait instead of immediately refusing as
// offline, while a genuinely offline node stays 503 INSTANCE_OFFLINE without
// Retry-After (GWKS-988).
func TestPinnedInstanceRidesReconnectAndOfflineStaysNonRetryable(t *testing.T) {
	t.Run("reconnecting succeeds once agent returns", func(t *testing.T) {
		hub := &reconnectingHub{budget: 5 * time.Second, online: map[string]bool{}, reconnecting: map[string]bool{"solo": true}, registered: make(chan struct{})}
		p, _, dep := reconnectFixtureStore(t, hub, "solo")
		if _, err := storeOf(p.store).SetModelInferenceConfig(dep.ModelID, `[{"type":"openai.chat"}]`, `["text"]`); err != nil {
			t.Fatal(err)
		}
		go func() {
			time.Sleep(150 * time.Millisecond)
			hub.register("solo")
		}()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/playground/v1/chat/completions", strings.NewReader(`{"model":"reconnect"}`))
		req.Header.Set(instanceHeader, "solo-replica")
		rec := httptest.NewRecorder()
		p.PlaygroundHandler(nil)(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body = %s, want 200 once agent reconnected", rec.Code, rec.Body.String())
		}
	})
	t.Run("genuinely offline stays non-retryable INSTANCE_OFFLINE", func(t *testing.T) {
		hub := &reconnectingHub{budget: 5 * time.Second, online: map[string]bool{}, reconnecting: map[string]bool{}, registered: make(chan struct{})}
		p, _, _ := reconnectFixtureStore(t, hub, "gone")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/playground/v1/chat/completions", strings.NewReader(`{"model":"reconnect"}`))
		req.Header.Set(instanceHeader, "gone-replica")
		rec := httptest.NewRecorder()
		p.PlaygroundHandler(nil)(rec, req)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"INSTANCE_OFFLINE"`) {
			t.Fatalf("status = %d body = %s, want 503 INSTANCE_OFFLINE", rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Retry-After") != "" || rec.Header().Get(proto.RefusalHeader) != "" {
			t.Fatalf("offline instance carried Retry-After=%q refusal=%q, want neither", rec.Header().Get("Retry-After"), rec.Header().Get(proto.RefusalHeader))
		}
	})
}

// A distributed deployment whose running rank's node is still reconnecting
// answers retryable 503 DISTRIBUTED_NOT_READY with Retry-After and refusal
// header, whereas a genuinely offline rank answers without Retry-After (GWKS-988).
func TestDistributedReconnectingRankAnswersRetryableRefusal(t *testing.T) {
	for _, reconnecting := range []bool{true, false} {
		name := "offline"
		if reconnecting {
			name = "reconnecting"
		}
		t.Run(name, func(t *testing.T) {
			st, err := store.Open(memdb.DSN(t, "proxy_dist_reconnect_"+name), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/dist", Revision: "main", Name: "dist"})
			if err != nil {
				t.Fatal(err)
			}
			n1, err := st.RegisterNode("dist-1", store.HashToken("dist-1"), "dist-1")
			if err != nil {
				t.Fatal(err)
			}
			n2, err := st.RegisterNode("dist-2", store.HashToken("dist-2"), "dist-2")
			if err != nil {
				t.Fatal(err)
			}
			dep, err := createDeployment(st, &store.Deployment{ModelID: model.ID, NodeID: n1.ID, ServedName: "dist-model", Engine: "vllm", State: "active", NNodes: 2})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.CreateInstance(&store.Instance{UUID: "leader", DeploymentID: dep.ID, NodeID: n1.ID, State: proto.InstRunning, APIPort: 30001, NNodes: 2, DistGroup: "g1"}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.CreateInstance(&store.Instance{UUID: "follower", DeploymentID: dep.ID, NodeID: n2.ID, State: proto.InstRunning, Headless: true, NNodes: 2, DistGroup: "g1"}); err != nil {
				t.Fatal(err)
			}
			key, err := st.InTenant(store.DefaultTenantID).CreateAPIKey("dist", 0)
			if err != nil {
				t.Fatal(err)
			}
			hub := &reconnectingHub{
				budget:       time.Second,
				online:       map[string]bool{"dist-1": true},
				reconnecting: map[string]bool{"dist-2": reconnecting},
				registered:   make(chan struct{}),
			}
			p := New(storeplane.New(st), storeNetworks(st), storeplane.Tunnels(hub), slog.New(slog.NewTextHandler(io.Discard, nil)), 0)
			t.Cleanup(p.Close)
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"dist-model"}`))
			req.Header.Set("Authorization", "Bearer "+key)
			rec := httptest.NewRecorder()
			p.Handler()(rec, req)
			if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"DISTRIBUTED_NOT_READY"`) {
				t.Fatalf("status = %d body = %s, want 503 DISTRIBUTED_NOT_READY", rec.Code, rec.Body.String())
			}
			if reconnecting {
				if rec.Header().Get("Retry-After") != "2" || rec.Header().Get(proto.RefusalHeader) != "model_node_reconnecting" {
					t.Fatalf("reconnecting headers: Retry-After=%q refusal=%q", rec.Header().Get("Retry-After"), rec.Header().Get(proto.RefusalHeader))
				}
			} else if rec.Header().Get("Retry-After") != "" || rec.Header().Get(proto.RefusalHeader) != "" {
				t.Fatalf("offline headers: Retry-After=%q refusal=%q, want neither", rec.Header().Get("Retry-After"), rec.Header().Get(proto.RefusalHeader))
			}
		})
	}
	t.Run("incomplete generation stays non-retryable even when rank node is reconnecting", func(t *testing.T) {
		st, err := store.Open(memdb.DSN(t, "proxy_dist_incomplete_reconnect"), bus.New())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/dist-inc", Revision: "main", Name: "dist-inc"})
		if err != nil {
			t.Fatal(err)
		}
		n1, err := st.RegisterNode("dist-inc-1", store.HashToken("dist-inc-1"), "dist-inc-1")
		if err != nil {
			t.Fatal(err)
		}
		n2, err := st.RegisterNode("dist-inc-2", store.HashToken("dist-inc-2"), "dist-inc-2")
		if err != nil {
			t.Fatal(err)
		}
		dep, err := createDeployment(st, &store.Deployment{ModelID: model.ID, NodeID: n1.ID, ServedName: "dist-inc-model", Engine: "vllm", State: "active", NNodes: 2})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.CreateInstance(&store.Instance{UUID: "leader-inc", DeploymentID: dep.ID, NodeID: n1.ID, State: proto.InstRunning, APIPort: 30001, NNodes: 2, DistGroup: "g1"}); err != nil {
			t.Fatal(err)
		}
		// Follower is still starting, so the generation is incomplete even if leader's node is reconnecting.
		if _, err := st.CreateInstance(&store.Instance{UUID: "follower-inc", DeploymentID: dep.ID, NodeID: n2.ID, State: proto.InstStarting, Headless: true, NNodes: 2, DistGroup: "g1"}); err != nil {
			t.Fatal(err)
		}
		key, err := st.InTenant(store.DefaultTenantID).CreateAPIKey("dist-inc", 0)
		if err != nil {
			t.Fatal(err)
		}
		hub := &reconnectingHub{
			budget:       time.Second,
			online:       map[string]bool{},
			reconnecting: map[string]bool{"dist-inc-1": true, "dist-inc-2": true},
			registered:   make(chan struct{}),
		}
		p := New(storeplane.New(st), storeNetworks(st), storeplane.Tunnels(hub), slog.New(slog.NewTextHandler(io.Discard, nil)), 0)
		t.Cleanup(p.Close)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"dist-inc-model"}`))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		p.Handler()(rec, req)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"DISTRIBUTED_NOT_READY"`) {
			t.Fatalf("status = %d body = %s, want 503 DISTRIBUTED_NOT_READY", rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Retry-After") != "" || rec.Header().Get(proto.RefusalHeader) != "" {
			t.Fatalf("incomplete generation headers: Retry-After=%q refusal=%q, want neither", rec.Header().Get("Retry-After"), rec.Header().Get(proto.RefusalHeader))
		}
	})
}
