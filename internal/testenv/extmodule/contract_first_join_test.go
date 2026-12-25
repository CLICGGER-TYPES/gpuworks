package extmodule

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"testing"
	"time"

	agentapp "gpuworks.ai/gpuworks/internal/agent/app"
	agentconn "gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
	"gpuworks.ai/gpuworks/internal/testenv/testport"
)

// While an extension refuses growth (ADR 0131), a node that has never joined
// is growth: its agent's first connection is refused, a GPU node's and a
// CPU-only node's alike, whether the agent dials the server or the server
// dials the agent, and the node says why. A node that joined before keeps
// reconnecting. Once the extension lifts the limit, the refused nodes join.
//
//	go test ./internal/testenv/extmodule -run '^TestAFirstConnectionIsRefusedWhileGrowthIsRefused$' -count=1 -v
func TestAFirstConnectionIsRefusedWhileGrowthIsRefused(t *testing.T) {
	limiter := newFakeLimiter(featuregate.Full)
	e := testenv.NewWithExtensions(t, app.Extensions{Modules: []app.Module{&fakeModule{name: "fake", limiter: limiter}}}, nil)
	client := e.API(t)
	st := e.Store()
	e.AddNode("joined", testenv.WithGPUs(2, testenv.GPUSpec{}))
	e.WaitNodeOnline(t, "joined")

	limiter.set(api.PlatformLimit{Access: featuregate.Full, Growth: messages.NewProductError("FAKE_OVER_QUOTA", "over the capacity", map[string]any{"over": 2})})
	// The rows stand for nodes registered, and handed their tokens, before
	// the limit: they are written to the store, past the refusal that
	// POST /api/v1/nodes now answers.
	gpu := e.AddNode("fresh-gpu", testenv.WithGPUs(4, testenv.GPUSpec{}))
	cpu := e.AddNode("fresh-cpu")
	dialed, dialToken, err := st.CreateNodePending("fresh-dialed", "server_dial")
	if err != nil {
		t.Fatal(err)
	}
	listen := testport.Address(t)
	dialedAgent := agentapp.New(agentapp.Config{
		NodeLogs: agentapp.NoNodeLogs, ServerURL: e.URL(), Token: dialToken, StateDir: t.TempDir(),
		ConnectMode: "server_dial", ListenAddr: listen,
		Driver: testenv.NewFakeDriver(runtime.DriverDocker), ForceDriver: runtime.DriverDocker, Prober: testenv.NewFakeProber(nil),
	}, slog.New(slog.DiscardHandler))
	// The agent writes its state directory until Run returns; wait for it
	// before TempDir's cleanup (registered earlier, so run later) removes it.
	agentDone := make(chan struct{})
	go func() { defer close(agentDone); _ = dialedAgent.Run(t.Context()) }()
	t.Cleanup(func() {
		select {
		case <-agentDone:
		case <-time.After(30 * time.Second):
			t.Error("server_dial agent did not stop within 30s of the test ending")
		}
	})
	dial := func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		return e.DialServerAgent(ctx, listen, dialToken)
	}

	refused := func(uuid string, attempt func()) {
		t.Helper()
		e.Eventually(t, time.Minute, func() bool {
			if attempt != nil {
				attempt()
			}
			n, err := st.NodeByUUID(uuid)
			return err == nil && n.LastRejectReason == proto.RejectGrowthRefused
		})
		n, err := st.NodeByUUID(uuid)
		if err != nil {
			t.Fatal(err)
		}
		if n.State != store.NodeStateConnecting || n.LastSeenAt != nil || n.AgentVersion != "" || e.Hub().Online(uuid) {
			t.Fatalf("refused node %s: state %s, last seen %v, agent %q, online %v; want a node that never joined",
				uuid, n.State, n.LastSeenAt, n.AgentVersion, e.Hub().Online(uuid))
		}
		status, out := send(t, client, http.MethodGet, "/api/v1/nodes/"+uuid, "")
		var shown struct {
			State            string `json:"state"`
			LastRejectReason string `json:"last_reject_reason"`
		}
		if status != http.StatusOK || json.Unmarshal(out, &shown) != nil || shown.LastRejectReason != proto.RejectGrowthRefused || shown.State != store.NodeStateConnecting {
			t.Fatalf("GET node %s = %d %s; want it connecting with last_reject_reason %s", uuid, status, out, proto.RejectGrowthRefused)
		}
	}
	refused(gpu.UUID, nil)
	refused(cpu.UUID, nil)
	refused(dialed.UUID, func() { _ = dial() })

	// A node that joined before reconnects under the same limit.
	e.RestartNode(t, "joined")
	e.WaitNodeOnline(t, "joined")

	// Lifted, the refused nodes join: the agents connect again (their
	// own wait after a refusal is minutes; agent/app pins it) and the server
	// dials again.
	limiter.set(api.PlatformLimit{Access: featuregate.Full})
	for _, name := range []string{"fresh-gpu", "fresh-cpu"} {
		e.StopAgent(t, name)
		e.StartNode(t, name)
		e.WaitNodeOnline(t, name)
	}
	e.WaitNodeGPUs(t, "fresh-gpu", 4)
	if err := dial(); err != nil {
		t.Fatalf("server_dial after the limit lifted: %v", err)
	}
	e.WaitNodeOnlineUUID(t, dialed.UUID)
	for _, uuid := range []string{gpu.UUID, cpu.UUID, dialed.UUID} {
		if n, err := st.NodeByUUID(uuid); err != nil || n.LastRejectReason != "" || n.LastSeenAt == nil {
			t.Fatalf("joined node %s = %+v, %v; want the refusal cleared and a last-seen time", uuid, n, err)
		}
	}
}

// Read-only and locked already refuse adding a node and handing out what
// brings one in, so a node that has never joined is refused its first
// connection under each as well, with that limit's own code (ADR 0131,
// 2026-12-11 amendment, decision 3); a node that joined before keeps
// reconnecting under both.
//
//	go test ./internal/testenv/extmodule -run '^TestAFirstConnectionIsRefusedWhileReadOnlyOrLocked$' -count=1 -v
func TestAFirstConnectionIsRefusedWhileReadOnlyOrLocked(t *testing.T) {
	limiter := newFakeLimiter(featuregate.Full)
	e := testenv.NewWithExtensions(t, app.Extensions{Modules: []app.Module{&fakeModule{name: "fake", limiter: limiter}}}, nil)
	st := e.Store()
	e.AddNode("joined", testenv.WithGPUs(1, testenv.GPUSpec{}))
	e.WaitNodeOnline(t, "joined")
	for _, tc := range []struct {
		name   string
		access featuregate.Access
		code   string
	}{
		{"read-only", featuregate.ReadOnly, messages.ErrorPlatformReadOnly},
		{"locked", featuregate.Locked, messages.ErrorPlatformLocked},
	} {
		limiter.set(api.PlatformLimit{Access: tc.access})
		fresh, token, err := st.CreateNodePending("fresh-" + tc.name)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		c := agentconn.New(agentconn.Credentials{ServerURL: e.URL(), NodeToken: token}, nil, nil, gpu.NoAccelerator{}, slog.New(slog.DiscardHandler))
		err = c.Run(ctx)
		cancel()
		var rejected *agentconn.RejectError
		if !errors.As(err, &rejected) || rejected.Reason != proto.RejectGrowthRefused || rejected.Code != tc.code {
			t.Fatalf("%s: first connection = %v, want a %s rejection with code %s", tc.name, err, proto.RejectGrowthRefused, tc.code)
		}
		if n, err := st.NodeByUUID(fresh.UUID); err != nil || n.HasJoined() || n.LastRejectReason != proto.RejectGrowthRefused || e.Hub().Online(fresh.UUID) {
			t.Fatalf("%s: refused node = %+v, %v; want it never joined, with the refusal kept", tc.name, n, err)
		}
		e.RestartNode(t, "joined")
		e.WaitNodeOnline(t, "joined")
	}
}
