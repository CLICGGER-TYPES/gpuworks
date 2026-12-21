//go:build linux && dqlite

package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	agentconn "gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/proxy"
	"gpuworks.ai/gpuworks/internal/server/proxy/storeplane"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/webterm"
)

// An agent's session used to be visible only on the member it
// connected to, so a node operation sent through the entry point failed
// whenever it landed on another member, and the node read online on one
// member and connecting on the others.
//
// Three members, each on its own member of a real three-voter database (the
// database helper), each with the production member handler around a real
// API router, hub and inference gateway, joined by the real mutual-TLS
// member route. Each member observes the leader from its own database. The
// agent's own connection code dials a follower, F. Every operation that
// needs the agent's session is then sent to every member's public listener:
// the node read, an RPC the agent answers and one it refuses (ctrl), a host
// terminal (a stream the server opens on ctrl, through an upgrade), an
// instance's log tail and an inference request (streams on the data lane).
// Each is answered by the leader's router and reaches the agent; the node
// reads online on every member throughout.
//
// What stands in for production: the agent's runtime side (Handlers: the
// RPC answers and the container logs) and the engine behind the tunnel are
// the test's. Each member's leader observation reads its own database's
// leader (cluster.Database.Leader) instead of store.ObservedActionLeader,
// which reads the same database through the store. Each member's business
// App is assembled by hand (store, hub, logger and its member runtime) rather
// than by assemble, so no enrollment, material proof or business admission
// gate stands in front of the router, and the router gets only the
// dependencies the operations above use. The member route's certificates
// come from a test authority and every member is admitted.
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestNodeOperationsThroughEveryMemberReachAnAgentOnAFollower$'
func TestNodeOperationsThroughEveryMemberReachAnAgentOnAFollower(t *testing.T) {
	requireChainDatabaseHelper(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	databases := removalDatabases(t, ctx)
	leaderID := opsLeader(t, ctx, databases)
	stores := map[uint64]*store.Store{}
	for _, db := range databases {
		st, err := store.OpenReplicated(ctx, db.SQL, db.Scheduling, bus.New(), store.ReplicatedBackend())
		if err != nil {
			t.Fatal(err)
		}
		stores[db.ID] = st
	}
	leaderStore := stores[leaderID]
	if err := leaderStore.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	signer, token := memberAdminSession(t, leaderStore, "member-node-operations")
	node, nodeToken, err := leaderStore.CreateNodePending("gwks-460")
	if err != nil {
		t.Fatal(err)
	}
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"chat.completion","engine":"behind the agent"}`)
	}))
	t.Cleanup(engine.Close)
	_, instance, apiKey := opsDeployment(t, leaderStore, node.ID, engine.Listener.Addr().(*net.TCPAddr).Port)

	c := newOpsCluster(t, ctx, databases, stores, signer, slog.New(slog.DiscardHandler))
	var follower uint64
	for _, db := range databases {
		if db.ID != leaderID {
			follower = db.ID
			break
		}
	}
	agent := &opsAgentHandlers{}
	runOpsAgent(t, c.members[follower].public.URL, node.UUID, nodeToken, agent)

	// The agent's session is the leader's, relayed by F; no other hub holds it.
	leader := c.members[leaderID]
	opsEventually(t, "the agent's session and data lane on the leader", func() bool {
		return leader.hub.Online(node.UUID) && leader.hub.DataLaneState(node.UUID) == "attached" && agent.synced.Load() > 0
	})
	for id, m := range c.members {
		if id != leaderID && m.hub.Online(node.UUID) {
			t.Fatalf("member %d's hub holds the agent's session; only leader %d may", id, leaderID)
		}
		want := 0
		if id == follower {
			want = 1
		}
		if n := m.runtime.forward.agents.relay.Count(); n != want {
			t.Fatalf("member %d relays %d agent connections, want %d", id, n, want)
		}
	}

	// A spontaneous election under load moves the leader; a failure then
	// says so, rather than reading as a forwarding failure.
	leaderNote := func(t *testing.T) {
		if !t.Failed() {
			return
		}
		if now := opsLeader(t, ctx, databases); now != leaderID {
			t.Logf("the database leader moved from %d to %d during the test: an election, not a forwarding failure", leaderID, now)
		} else {
			t.Logf("the database leader is still %d", leaderID)
		}
	}
	for _, id := range c.order {
		m := c.members[id]
		t.Run(fmt.Sprintf("member %d (%s)", id, c.role(id, follower)), func(t *testing.T) {
			defer leaderNote(t)
			url := m.public.URL
			t.Run("node read", func(t *testing.T) {
				status, body, servedBy := opsGet(t, url+"/api/v1/nodes/"+node.UUID, token)
				var view struct {
					State string `json:"state"`
				}
				if status != http.StatusOK || json.Unmarshal([]byte(body), &view) != nil || view.State != store.NodeStateOnline {
					t.Fatalf("node read = %d %s", status, body)
				}
				opsServedBy(t, servedBy, leaderID)
			})
			t.Run("rpc", func(t *testing.T) {
				status, body, servedBy := opsGet(t, url+"/api/v1/nodes/"+node.UUID+"/fs?path=/data", token)
				if status != http.StatusOK || !strings.Contains(body, `"name":"gwks-460-marker"`) {
					t.Fatalf("fs list = %d %s", status, body)
				}
				opsServedBy(t, servedBy, leaderID)
				// The agent's refusal comes back as the agent said it.
				status, body, _ = opsGet(t, url+"/api/v1/nodes/"+node.UUID+"/fs?path=/denied", token)
				if status != http.StatusConflict || !strings.Contains(body, "permission denied: /denied") {
					t.Fatalf("refused fs list = %d %s", status, body)
				}
			})
			t.Run("terminal", func(t *testing.T) { opsTerminal(t, url, node.UUID, token) })
			t.Run("log tail", func(t *testing.T) {
				status, body, servedBy := opsGet(t, url+"/api/v1/instances/"+instance+"/logs", token)
				if status != http.StatusOK || !strings.Contains(body, "data: log line of "+instance) {
					t.Fatalf("log tail = %d %q", status, body)
				}
				opsServedBy(t, servedBy, leaderID)
			})
			t.Run("inference", func(t *testing.T) {
				req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, url+"/v1/chat/completions", strings.NewReader(`{"model":"gwks-460","messages":[]}`))
				req.Header.Set("Authorization", "Bearer "+apiKey)
				req.Header.Set("Content-Type", "application/json")
				resp, err := chainClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "behind the agent") {
					t.Fatalf("inference = %d %s", resp.StatusCode, body)
				}
			})
		})
	}

	// The node reads online on every member, over several leader
	// observations, and none of the operations above moved the session.
	deadline := time.Now().Add(3 * time.Second)
	for reads := 0; time.Now().Before(deadline); reads++ {
		for _, id := range c.order {
			status, body, _ := opsGet(t, c.members[id].public.URL+"/api/v1/nodes", token)
			if status != http.StatusOK || !strings.Contains(body, `"uuid":"`+node.UUID+`"`) || strings.Count(body, `"state":"online"`) != 1 {
				t.Fatalf("read %d of the node list through member %d = %d %s", reads, id, status, body)
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got := opsLeader(t, ctx, databases); got != leaderID {
		t.Fatalf("the database leader moved from %d to %d during the test; the reads above do not say what they should", leaderID, got)
	}
	if !leader.hub.Online(node.UUID) || agent.connects.Load() != 1 {
		t.Fatalf("leader holds the session %t; the agent connected %d times, want once", leader.hub.Online(node.UUID), agent.connects.Load())
	}
}

type opsCluster struct {
	members map[uint64]*opsMember
	order   []uint64
	leader  uint64
}

type opsMember struct {
	hub     *hub.Hub
	runtime *memberRuntime
	public  *httptest.Server
	route   net.Listener
	// databaseCut makes the member's leader lookups go unanswered, as when
	// its packets to the other members' database ports are dropped.
	databaseCut atomic.Bool
}

func (c *opsCluster) role(id, follower uint64) string {
	switch id {
	case c.leader:
		return "leader"
	case follower:
		return "follower the agent dials"
	}
	return "other follower"
}

// newOpsCluster assembles one member per database, as a business generation
// does: memberHandler around the router builds the member forward and its
// agent relay; the leader is what the member's own database says. log is
// every member's.
func newOpsCluster(t *testing.T, ctx context.Context, databases []*cluster.Database, stores map[uint64]*store.Store, signer *auth.TokenSigner, log *slog.Logger) *opsCluster {
	t.Helper()
	return newOpsClusterWith(t, ctx, databases, stores, signer, log, nil)
}

// newOpsClusterWith is newOpsCluster with extend given each member's
// business App and router dependencies before its router and member
// handler are built; nil extends nothing.
func newOpsClusterWith(t *testing.T, ctx context.Context, databases []*cluster.Database, stores map[uint64]*store.Store, signer *auth.TokenSigner, log *slog.Logger, extend func(id uint64, business *App, deps *api.Deps)) *opsCluster {
	t.Helper()
	authority := newForwardCluster(t)
	c := &opsCluster{members: map[uint64]*opsMember{}}
	generation, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	for index, db := range databases {
		id, st := db.ID, stores[db.ID]
		h := hub.New(st, log.With("member", id))
		px := proxy.New(storeplane.New(st), network.New(st, network.StoreCatalog{Store: st}), storeplane.Tunnels(h), log, 0)
		px.Start()
		refusals := newBusinessRefusals()
		refusals.log.Store(log)
		business := &App{store: st, hub: h, log: log}
		m := &opsMember{hub: h, runtime: &memberRuntime{business: business, borrowed: true, refusals: refusals}}
		business.ha = m.runtime
		deps := api.Deps{
			Store: st, Bus: st.Bus, AuthSigner: signer, AgentConnect: h.ServeWS,
			Online: h.Online, CallNode: h.CallNode, OpenTerminal: h.OpenTerminal, NodeCaps: h.NodeCaps,
			Terminal: webterm.New(st.WebTermRepo()), NodeStreams: peerTransferStreams{h}, ProxyV1: px.Handler(),
		}
		if extend != nil {
			extend(id, business, &deps)
		}
		router := api.Router(deps)
		handler := business.memberHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(chainServedByHeader, fmt.Sprint(id))
			router.ServeHTTP(w, r)
		}))
		forward := m.runtime.forward
		if forward == nil || forward.agents == nil {
			t.Fatal("the member handler built no member forward or agent relay")
		}
		forward.leader = func(ctx context.Context) (uint64, error) {
			if m.databaseCut.Load() {
				<-ctx.Done()
				return 0, ctx.Err()
			}
			leader, err := db.Leader(ctx)
			return leader.ID, err
		}
		// A database member id is a random uint64; the serial is the index.
		cert := authority.certificate(fmt.Sprintf("member-%d", id), int64(index)+10)
		serverTLS := &tls.Config{Certificates: []tls.Certificate{cert}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: authority.pool, MinVersion: tls.VersionTLS13}
		peerTLS := func(context.Context, uint64, string) (*tls.Config, error) {
			return &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: authority.pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS13}, nil
		}
		if err := forward.SetMemberSecureTransport(id, serverTLS, peerTLS, func(context.Context, *x509.Certificate) error { return nil }); err != nil {
			t.Fatal(err)
		}
		route, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		m.route = route
		m.public = httptest.NewServer(withinGeneration(generation, handler))
		c.members[id] = m
		c.order = append(c.order, id)
		t.Cleanup(func() {
			_ = forward.CloseMemberSessions(context.Background())
			m.public.Close()
			h.StopSessions()
			px.Close()
		})
	}
	for _, m := range c.members {
		for peer, other := range c.members {
			m.runtime.forward.SetMemberRoute(peer, other.route.Addr().String())
		}
		go func() { _ = m.runtime.forward.ServeMemberSessions(m.route) }()
	}
	c.leader = opsLeader(t, ctx, databases)
	opsEventually(t, "every member observing the leader", func() bool {
		for _, m := range c.members {
			if observed, known := m.runtime.forward.observedLeader(); !known || observed != c.leader {
				return false
			}
		}
		return true
	})
	return c
}

// opsDeployment is a deployment with one running instance on the node,
// served as "gwks-460" on enginePort, and an API key that may call it.
func opsDeployment(t *testing.T, st *store.Store, nodeID uint, enginePort int) (uint, string, string) {
	t.Helper()
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/gwks-460", Revision: "main", Name: "gwks-460"})
	if err != nil {
		t.Fatal(err)
	}
	dep, err := createDeployment(st, &store.Deployment{ModelID: model.ID, NodeID: nodeID, ServedName: "gwks-460", Engine: "vllm", State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	ports := fmt.Sprintf("[%d]", enginePort)
	inst, err := st.CreateInstance(&store.Instance{UUID: "gwks-460-instance", DeploymentID: dep.ID, NodeID: nodeID, State: proto.InstRunning, APIPort: enginePort, Ports: ports})
	if err != nil {
		t.Fatal(err)
	}
	key, err := st.InTenant(store.DefaultTenantID).CreateAPIKey("gwks-460", 0)
	if err != nil {
		t.Fatal(err)
	}
	return dep.ID, inst.UUID, key
}

func opsLeader(t *testing.T, ctx context.Context, databases []*cluster.Database) uint64 {
	t.Helper()
	var id uint64
	removalWait(t, ctx, "a database leader", func() bool {
		leader, err := databases[0].Leader(ctx)
		id = leader.ID
		return err == nil && id != 0
	})
	return id
}

// runOpsAgent runs the agent's own connection code against url until the
// test ends, dialing again as an agent does.
func runOpsAgent(t *testing.T, url, nodeUUID, token string, handlers *opsAgentHandlers) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			a := agentconn.New(agentconn.Credentials{ServerURL: url, NodeUUID: nodeUUID, NodeToken: token, DataLane: true}, nil, handlers, gpu.NoAccelerator{}, slog.New(slog.DiscardHandler))
			_ = a.Run(ctx)
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
}

// opsAgentHandlers is the agent's runtime side: it lists a directory with one
// file, refuses /denied, and has one log line per container. connects counts
// the connections the agent was bound to.
type opsAgentHandlers struct {
	synced   atomic.Int64
	connects atomic.Int64
}

func (h *opsAgentHandlers) Bind(agentconn.SendFunc) { h.connects.Add(1) }
func (h *opsAgentHandlers) Unbind()                 {}
func (h *opsAgentHandlers) OnStateSync(context.Context, proto.DesiredState) {
	h.synced.Add(1)
}
func (h *opsAgentHandlers) OnStateUpdate(context.Context, proto.StateUpdate) bool { return false }
func (h *opsAgentHandlers) OnRPC(_ context.Context, method string, params json.RawMessage) (any, error) {
	var p struct {
		Path string `json:"path"`
	}
	if method != proto.RPCFSList || json.Unmarshal(params, &p) != nil {
		return nil, fmt.Errorf("unsupported method %s", method)
	}
	if p.Path == "/denied" {
		return nil, errors.New("permission denied: /denied")
	}
	return map[string]any{"path": p.Path, "entries": []map[string]any{{"name": "gwks-460-marker", "is_dir": false, "size": 1}}}, nil
}
func (h *opsAgentHandlers) RuntimeDriverName() string { return "docker" }
func (h *opsAgentHandlers) StreamLogs(_ context.Context, ref string, _ bool, w io.Writer) error {
	_, err := io.WriteString(w, "log line of "+ref+"\n")
	return err
}

var errOpsUnused = errors.New("not used by this test")

func (h *opsAgentHandlers) StreamModelArchive(context.Context, string, io.Writer) error {
	return errOpsUnused
}
func (h *opsAgentHandlers) ReceiveModelArchive(context.Context, string, io.Reader) error {
	return errOpsUnused
}
func (h *opsAgentHandlers) StreamImage(context.Context, string, string, io.ReadWriter, bool) error {
	return errOpsUnused
}
func (h *opsAgentHandlers) StreamLargeFile(context.Context, string, io.Writer) error {
	return errOpsUnused
}
func (h *opsAgentHandlers) ReceiveStorageUpload(context.Context, proto.StreamHeader, io.ReadWriter) error {
	return errOpsUnused
}
func (h *opsAgentHandlers) SendStorageDownload(context.Context, proto.StreamHeader, io.Writer) error {
	return errOpsUnused
}

func opsGet(t *testing.T, url, token string) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := chainClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), resp.Header.Get(chainServedByHeader)
}

func opsServedBy(t *testing.T, got string, leader uint64) {
	t.Helper()
	if got != fmt.Sprint(leader) {
		t.Fatalf("answered by member %q, want the leader %d", got, leader)
	}
}

// opsTerminal opens a host terminal through url, runs one command in the
// agent's shell and reads its output: the input is spelled so that only the
// shell's answer contains the marker, not its echo.
func opsTerminal(t *testing.T, url, nodeUUID, token string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	ws := "ws" + strings.TrimPrefix(url, "http") + "/api/v1/nodes/" + nodeUUID + "/terminal?rows=24&cols=80"
	//nolint:bodyclose // coder/websocket.Dial owns the handshake body.
	c, _, err := websocket.Dial(ctx, ws, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	typ, info, err := c.Read(ctx)
	if err != nil || typ != websocket.MessageText || !strings.Contains(string(info), `"type":"info"`) {
		t.Fatalf("terminal info = %v %s %v", typ, info, err)
	}
	if err := c.Write(ctx, websocket.MessageBinary, []byte("echo gwks-$((400+60))-answered\n")); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for !strings.Contains(out.String(), "gwks-460-answered") {
		typ, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("terminal output %q: %v", out.String(), err)
		}
		if typ == websocket.MessageBinary {
			out.Write(data)
		}
	}
	_ = c.Write(ctx, websocket.MessageBinary, []byte("exit\n"))
	for {
		typ, data, err := c.Read(ctx)
		if err != nil || (typ == websocket.MessageText && strings.Contains(string(data), `"type":"exit"`)) {
			return
		}
	}
}

func opsEventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
