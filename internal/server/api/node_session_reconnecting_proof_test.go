package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/webterm"
)

type reconnectingRuntimeStub struct {
	NodeRuntimeHooks
}

func (reconnectingRuntimeStub) SessionReconnecting(string) bool { return true }

type reconnectingStreamsStub struct {
	NodeStreams
}

func (reconnectingStreamsStub) OpenLogtail(_ context.Context, nodeUUID, _ string) (net.Conn, error) {
	return nil, messages.NodeSessionReconnectingRefusal(nodeUUID)
}

func (reconnectingStreamsStub) DataLaneAttached(string) bool { return false }

type reconnectingDoctorStub struct{}

func (reconnectingDoctorStub) Diagnose(_ context.Context, uuid string, _ bool) (diagnostics.DoctorReport, error) {
	return diagnostics.DoctorReport{}, messages.NodeSessionReconnectingRefusal(uuid)
}

type reconnectingModelTransfersStub struct {
	ModelTransfers
}

func (reconnectingModelTransfersStub) Probe(_ context.Context, _ uint, targetUUID, _ string) error {
	return messages.NodeSessionReconnectingRefusal(targetUUID)
}

// Proves every (route, NODE_SESSION_RECONNECTING) pair in refusalsBeforeWork
// (ADR 0147 decision 2): each route answers 503 with Retry-After: 1 and
// NODE_SESSION_RECONNECTING while its handler's ledger stays empty.
func TestNodeSessionReconnectingIsARefusalBeforeWork(t *testing.T) {
	var st *store.Store
	rig := newRefusalRig(t, func(d *Deps) {
		st = d.Store
		// Node "1" is offline during session migration grace; "online-race"
		// simulates a node that passes the initial Online check and then hits
		// NODE_SESSION_RECONNECTING at CallNode.
		d.Online = func(uuid string) bool { return uuid == "online-race" }
		d.CallNode = func(_ context.Context, uuid, _ string, _ any) (json.RawMessage, error) {
			return nil, messages.NodeSessionReconnectingRefusal(uuid)
		}
		d.CardHealth = &fakeCardHealth{}
		d.NodeRuntime = reconnectingRuntimeStub{}
		d.NodeStreams = reconnectingStreamsStub{}
		d.NodeDoctor = reconnectingDoctorStub{}
		d.ModelTransfers = reconnectingModelTransfersStub{}
		d.PeerSync.ProbeImage = func(_ context.Context, _ uint, targetUUID, _ string) error {
			return messages.NodeSessionReconnectingRefusal(targetUUID)
		}
		d.NodeCaps = func(string) []string {
			return []string{proto.CapStorageFiles, proto.CapCardChecks, proto.CapWebterm}
		}
		d.OpenTerminal = func(nodeUUID, _, _ string, _, _ uint16, _ int) (net.Conn, error) {
			return nil, messages.NodeSessionReconnectingRefusal(nodeUUID)
		}
		d.Terminal = webterm.New(d.Store.WebTermRepo())
	})

	// Seed an instance, a local storage, and a shared NFS storage on an
	// online-race node so every route reaches its node-session check or
	// CallNode refusal path.
	node, err := st.NodeByUUID("1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetNodeState(node.UUID, store.NodeStateOnline); err != nil {
		t.Fatal(err)
	}
	raceNode, err := st.RegisterNode("online-race", store.HashToken("token-2"), "online-race")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetNodeState(raceNode.UUID, store.NodeStateOnline); err != nil {
		t.Fatal(err)
	}
	inst := &store.Instance{
		TenantID:     store.DefaultTenantID,
		UUID:         "inst-reconnect-1",
		DeploymentID: 1,
		NodeID:       node.ID,
		State:        proto.InstRunning,
	}
	if err := st.DB().Create(inst).Error; err != nil {
		t.Fatal(err)
	}
	stor, err := st.CreateStorage(&store.Storage{
		Name:     "local-reconnect",
		Type:     proto.StorageLocal,
		Enabled:  true,
		AllNodes: true,
		Path:     "/models",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyStorageStatus(node.ID, proto.StorageStatusReport{Storages: []proto.StorageStatus{
		{ID: stor.ID, State: proto.StorageStateReady, Path: stor.Path, Writable: true},
	}}); err != nil {
		t.Fatal(err)
	}
	sharedStor, err := st.CreateStorage(&store.Storage{
		Name:     "shared-reconnect",
		Type:     proto.StorageNFS,
		Enabled:  true,
		AllNodes: true,
		Export:   "10.0.0.1:/shared",
		Path:     "/mnt/shared-reconnect",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyStorageStatus(raceNode.ID, proto.StorageStatusReport{Storages: []proto.StorageStatus{
		{ID: sharedStor.ID, State: proto.StorageStateReady, Path: sharedStor.Path, Writable: true},
	}}); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		route  string
		method string
		path   string
		body   string
	}{
		{"POST /api/v1/benchmarks/models", http.MethodPost, "/api/v1/benchmarks/models", `{"url":"http://127.0.0.1:8000/v1","node_uuid":"1"}`},
		{"POST /api/v1/benchmarks/probe", http.MethodPost, "/api/v1/benchmarks/probe", `{"url":"http://127.0.0.1:8000/v1","node_uuid":"1"}`},
		{"GET /api/v1/instances/{uuid}/logs", http.MethodGet, "/api/v1/instances/inst-reconnect-1/logs", ""},
		{"POST /api/v1/images/{id}/nodes/{uuid}/sync/probe", http.MethodPost, "/api/v1/images/1/nodes/1/sync/probe", `{"source_node":"online-race"}`},
		{"POST /api/v1/models/local", http.MethodPost, "/api/v1/models/local", `{"node_uuid":"1","path":"/models/demo"}`},
		{"POST /api/v1/models/local/preview", http.MethodPost, "/api/v1/models/local/preview", `{"node_uuid":"1","path":"/models/demo"}`},
		{"POST /api/v1/models/{id}/nodes/{uuid}/sync/probe", http.MethodPost, "/api/v1/models/1/nodes/1/sync/probe", `{"source_node":"online-race"}`},
		{"POST /api/v1/models/{id}/register-path", http.MethodPost, "/api/v1/models/1/register-path", `{"node_uuid":"1","path":"/models/demo"}`},
		{"PATCH /api/v1/nodes/{uuid}/accelerator", http.MethodPatch, "/api/v1/nodes/1/accelerator", `{"accelerator":"auto"}`},
		{"POST /api/v1/nodes/{uuid}/doctor", http.MethodPost, "/api/v1/nodes/1/doctor", `{}`},
		{"GET /api/v1/nodes/{uuid}/fs", http.MethodGet, "/api/v1/nodes/1/fs?path=/models", ""},
		{"POST /api/v1/nodes/{uuid}/gpus/recheck", http.MethodPost, "/api/v1/nodes/1/gpus/recheck", `{"uuid":"GPU-1"}`},
		{"GET /api/v1/nodes/{uuid}/health-checks/detail", http.MethodGet, "/api/v1/nodes/1/health-checks/detail?pcie_bdf=0000:01:00.0&check=runtime", ""},
		{"PATCH /api/v1/nodes/{uuid}/runtime", http.MethodPatch, "/api/v1/nodes/1/runtime", `{"runtime":"auto"}`},
		{"GET /api/v1/nodes/{uuid}/terminal", http.MethodGet, "/api/v1/nodes/1/terminal", ""},
		{"POST /api/v1/nodes/{uuid}/upgrade", http.MethodPost, "/api/v1/nodes/1/upgrade", `{}`},
		{"POST /api/v1/storages", http.MethodPost, "/api/v1/storages", `{"name":"nfs-create-probe","type":"nfs","export":"10.0.0.1:/models","all_nodes":true,"probe_node":"1"}`},
		{"POST /api/v1/storages/probe", http.MethodPost, "/api/v1/storages/probe", `{"name":"nfs-probe","type":"nfs","export":"10.0.0.1:/models","node_uuid":"1"}`},
		{"POST /api/v1/storages/probe", http.MethodPost, "/api/v1/storages/probe", `{"name":"nfs-probe","type":"nfs","export":"10.0.0.1:/models","node_uuid":"online-race"}`},
		{"DELETE /api/v1/storages/{id}/files", http.MethodDelete, fmt.Sprintf("/api/v1/storages/%d/files?node_uuid=1&path=files/demo", stor.ID), ""},
		{"GET /api/v1/storages/{id}/files", http.MethodGet, fmt.Sprintf("/api/v1/storages/%d/files?node_uuid=1", stor.ID), ""},
		{"POST /api/v1/storages/{id}/files/mkdir", http.MethodPost, fmt.Sprintf("/api/v1/storages/%d/files/mkdir", stor.ID), `{"node_uuid":"1","path":"files/sub"}`},
		{"POST /api/v1/storages/{id}/files/rename", http.MethodPost, fmt.Sprintf("/api/v1/storages/%d/files/rename", stor.ID), `{"node_uuid":"1","from":"files/a","to":"files/b"}`},
		{"POST /api/v1/storages/{id}/scan", http.MethodPost, fmt.Sprintf("/api/v1/storages/%d/scan", sharedStor.ID), `{}`},
	}

	// Re-arm the ledger watcher after seeding rows.
	watch := watchLedgers(t)
	for _, tc := range cases {
		watch.reset()
		rec := rig.send(tc.method, tc.path, tc.body)
		var answer refusalAnswerBody
		_ = json.Unmarshal(rec.Body.Bytes(), &answer)
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" || answer.Code != messages.ErrorNodeSessionReconnecting || answer.Retry == nil || !*answer.Retry {
			t.Errorf("%s: got %d Retry-After=%q body=%s, want 503 Retry-After=1 %s retry=true", tc.route, rec.Code, rec.Header().Get("Retry-After"), rec.Body.String(), messages.ErrorNodeSessionReconnecting)
			continue
		}
		expectRefusalBeforeWork(t, watch, tc.route, messages.ErrorNodeSessionReconnecting)
	}
}
