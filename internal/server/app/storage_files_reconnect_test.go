package app

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
	"gpuworks.ai/gpuworks/internal/wsconn"
)

// dialTestCtrlLane opens a real ?lane=ctrl WebSocket, performs the agent
// handshake advertising proto.CapStorageFiles, and returns the issued
// session_id and a cleanup closer.
func dialTestCtrlLane(t *testing.T, baseURL, token string) (sessionID string, closeFn func()) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/api/v1/agent/connect?lane=ctrl"
	ws, _, err := websocket.Dial(t.Context(), wsURL, nil)
	if err != nil {
		t.Fatalf("dial ctrl: %v", err)
	}
	ws.SetReadLimit(-1)
	nc := wsconn.Wrap(websocket.NetConn(context.Background(), ws, websocket.MessageBinary))
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	ysess, err := yamux.Client(nc, cfg, nil)
	if err != nil {
		_ = nc.Close()
		t.Fatalf("ctrl yamux: %v", err)
	}
	ctrl, err := ysess.OpenStream(t.Context())
	if err != nil {
		_ = ysess.Close()
		t.Fatalf("open ctrl stream: %v", err)
	}
	hdrLine, _ := json.Marshal(proto.StreamHeader{Kind: proto.StreamCtrl})
	if _, err := ctrl.Write(append(hdrLine, '\n')); err != nil {
		_ = ysess.Close()
		t.Fatalf("write ctrl header: %v", err)
	}
	helloPayload, _ := json.Marshal(proto.Hello{
		ProtoMin:  proto.ProtoMin,
		ProtoMax:  proto.ProtoMax,
		Version:   "test",
		NodeToken: token,
		Hostname:  "gpu1",
		Caps:      []string{proto.CapStorageFiles},
	})
	envLine, _ := json.Marshal(proto.Envelope{T: proto.THello, D: helloPayload})
	if _, err := ctrl.Write(append(envLine, '\n')); err != nil {
		_ = ysess.Close()
		t.Fatalf("write hello: %v", err)
	}
	dec := json.NewDecoder(bufio.NewReader(ctrl))
	var env proto.Envelope
	if err := dec.Decode(&env); err != nil || env.T != proto.TRegistered {
		_ = ysess.Close()
		t.Fatalf("registered reply = (%+v, %v)", env, err)
	}
	var reg proto.Registered
	if err := json.Unmarshal(env.D, &reg); err != nil || reg.SessionID == "" {
		_ = ysess.Close()
		t.Fatalf("registered payload = (%+v, %v)", reg, err)
	}
	// Drain server hello and any subsequent control frames so the session stays healthy.
	go func() {
		var discard proto.Envelope
		for dec.Decode(&discard) == nil {
		}
	}()
	return reg.SessionID, func() {
		_ = ysess.Close()
		_ = nc.Close()
	}
}

// dialTestDataLane opens a real ?lane=data WebSocket bound to sessionID and
// serves one storage.download stream returning content.
func dialTestDataLane(t *testing.T, baseURL, token, sessionID, content string) (served <-chan struct{}, closeFn func()) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/api/v1/agent/connect?lane=data"
	ws, _, err := websocket.Dial(t.Context(), wsURL, nil)
	if err != nil {
		t.Fatalf("dial data: %v", err)
	}
	ws.SetReadLimit(-1)
	nc := wsconn.Wrap(websocket.NetConn(context.Background(), ws, websocket.MessageBinary))
	helloLine, _ := json.Marshal(proto.DataHello{NodeToken: token, SessionID: sessionID})
	if _, err := nc.Write(append(helloLine, '\n')); err != nil {
		_ = nc.Close()
		t.Fatalf("write data hello: %v", err)
	}
	br := bufio.NewReader(nc)
	ackLine, err := br.ReadBytes('\n')
	if err != nil {
		_ = nc.Close()
		t.Fatalf("read data ack: %v", err)
	}
	var env proto.Envelope
	if err := json.Unmarshal(ackLine, &env); err != nil || env.T != proto.TDataAck {
		_ = nc.Close()
		t.Fatalf("data ack = %q (%v)", ackLine, err)
	}
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	dataSess, err := yamux.Client(nc, cfg, nil)
	if err != nil {
		_ = nc.Close()
		t.Fatalf("data yamux: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		stream, err := dataSess.AcceptStream()
		if err != nil {
			return
		}
		defer stream.Close()
		r := bufio.NewReader(stream)
		if _, err := r.ReadBytes('\n'); err != nil {
			return
		}
		head, _ := json.Marshal(proto.StorageDownloadHead{Size: int64(len(content)), Name: "weights.bin"})
		_, _ = stream.Write(append(head, '\n'))
		_, _ = io.WriteString(stream, content)
	}()
	return done, func() {
		_ = dataSess.Close()
		_ = nc.Close()
	}
}

// End-to-end verification with the real hub.Hub and api.Router:
//  1. GWKS-1211: ctrl session online, data lane attaches 150ms after the
//     download request starts -> HTTP 200 with exact bytes.
//  2. GWKS-1213: after a 2-minute outage (online node in store with 2-min-old
//     last_seen_at) followed by StartSessions/NoteObservationStart, download
//     waits while the agent reconnects ctrl + data lane -> HTTP 200 instead of
//     immediate 409 NODE_OFFLINE.
//  3. An offline node with 2-min-old last_seen_at still returns immediate 409
//     NODE_OFFLINE.
func TestStorageFileDownloadRealHubWaitsForDataLaneAndOutageReconnect(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "storage_download_real_hub"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	signer, err := auth.NewTokenSigner("storage-real-hub-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := st.EnsureAdmin("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	user, err := st.AuthenticateUser("admin", "gpuworks-test-password-2026")
	if err != nil {
		t.Fatal(err)
	}
	_, sessRow, err := st.CreateManagementSession(user, time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	adminToken, err := signer.Sign(auth.Claims{UserID: user.ID, Username: user.Username, Role: user.Role, SessionID: sessRow.TokenHash})
	if err != nil {
		t.Fatal(err)
	}

	h := hub.New(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	h.StartSessions()
	t.Cleanup(h.StopSessions)

	onlineNode, nodeToken, err := st.CreateNodePending("gpu1")
	if err != nil {
		t.Fatal(err)
	}
	offlineNode, _, err := st.CreateNodePending("gpu2")
	if err != nil {
		t.Fatal(err)
	}
	storage, err := st.CreateStorage(&store.Storage{Name: "shelf", Type: proto.StorageLocal, Enabled: true, AllNodes: true, Path: "/data/shelf"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []*store.Node{onlineNode, offlineNode} {
		if err := st.ApplyStorageStatus(n.ID, proto.StorageStatusReport{Storages: []proto.StorageStatus{
			{ID: storage.ID, State: proto.StorageStateReady, Path: storage.Path, Writable: true},
		}}); err != nil {
			t.Fatal(err)
		}
	}

	router := api.Router(api.Deps{
		Store:        st,
		AuthSigner:   signer,
		AgentConnect: h.ServeWS,
		Online:       h.Online,
		NodeCaps:     h.NodeCaps,
		CallNode:     h.CallNode,
		NodeStreams:  peerTransferStreams{h},
	})
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	download := func(nodeUUID string) (*http.Response, string) {
		t.Helper()
		u := fmt.Sprintf("%s/api/v1/storages/%d/files/download?node_uuid=%s&path=files/weights.bin", srv.URL, storage.ID, nodeUUID)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, u, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+adminToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		return resp, string(data)
	}

	// Case 1 (GWKS-1211): ctrl connected, data lane attaches 150ms after request starts.
	sessionID, closeCtrl := dialTestCtrlLane(t, srv.URL, nodeToken)
	type dlRes struct {
		resp *http.Response
		body string
	}
	resCh := make(chan dlRes, 1)
	go func() {
		resp, body := download(onlineNode.UUID)
		resCh <- dlRes{resp, body}
	}()
	time.Sleep(150 * time.Millisecond)
	served1, closeData1 := dialTestDataLane(t, srv.URL, nodeToken, sessionID, "after-data-attach")
	res := <-resCh
	<-served1
	closeData1()
	closeCtrl()
	if res.resp.StatusCode != http.StatusOK || res.body != "after-data-attach" {
		t.Fatalf("case 1 (data lane attach wait) = %d %q, want 200 after-data-attach", res.resp.StatusCode, res.body)
	}

	// Wait for the previous ctrl session to leave the table.
	for deadline := time.Now().Add(3 * time.Second); h.Online(onlineNode.UUID); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("previous session did not deregister")
		}
	}

	// Case 2 (GWKS-1213): simulate a 2-minute outage where onlineNode stayed
	// online with an old last_seen_at, while offlineNode was recorded offline.
	twoMinAgo := time.Now().Add(-2 * time.Minute)
	if err := st.SetNodeState(onlineNode.UUID, store.NodeStateOnline); err != nil {
		t.Fatal(err)
	}
	if err := st.TouchNodesAt(map[string]time.Time{onlineNode.UUID: twoMinAgo, offlineNode.UUID: twoMinAgo}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetNodesOfflineAt(map[string]time.Time{offlineNode.UUID: twoMinAgo}); err != nil {
		t.Fatal(err)
	}
	h.NoteObservationStart()

	// Offline node is refused immediately with 409 NODE_OFFLINE.
	offResp, offBody := download(offlineNode.UUID)
	if offResp.StatusCode != http.StatusConflict || !strings.Contains(offBody, `"code":"NODE_OFFLINE"`) {
		t.Fatalf("offline node = %d %q, want 409 NODE_OFFLINE", offResp.StatusCode, offBody)
	}

	// Online node with 2-min-old last_seen_at waits for reconnect (ctrl + data lane).
	resCh2 := make(chan dlRes, 1)
	go func() {
		resp, body := download(onlineNode.UUID)
		resCh2 <- dlRes{resp, body}
	}()
	time.Sleep(150 * time.Millisecond)
	sessionID2, closeCtrl2 := dialTestCtrlLane(t, srv.URL, nodeToken)
	defer closeCtrl2()
	served2, closeData2 := dialTestDataLane(t, srv.URL, nodeToken, sessionID2, "after-outage-reconnect")
	defer closeData2()
	res2 := <-resCh2
	<-served2
	if res2.resp.StatusCode != http.StatusOK || res2.body != "after-outage-reconnect" {
		t.Fatalf("case 2 (post-outage reconnect wait) = %d %q, want 200 after-outage-reconnect", res2.resp.StatusCode, res2.body)
	}
}
