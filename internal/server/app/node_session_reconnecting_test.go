package app

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Reproduces GWKS-1103: within the session migration grace window after a new
// leader takes over, management routes that require a node session must return
// a retryable 503 with Retry-After and NODE_SESSION_RECONNECTING for a node
// still recorded online in the store, while keeping genuinely offline nodes
// distinct.
func TestManagementRoutesReturnRetryable503DuringSessionMigrationGrace(t *testing.T) {
	st, err := store.Open(t.TempDir()+"/session_grace.db", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, _, _, err := st.EnsureAdmin("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewTokenSigner("session-grace-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	migrating, err := st.RegisterNode("node-migrating", store.HashToken("tok-m"), "node-migrating")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetNodeState(migrating.UUID, store.NodeStateOnline); err != nil {
		t.Fatal(err)
	}
	offline, err := st.RegisterNode("node-offline", store.HashToken("tok-o"), "node-offline")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	if _, err := st.SetNodesOfflineAt(map[string]time.Time{offline.UUID: now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}

	h := hub.New(st, slog.Default())
	h.SetClusterClock(func() time.Time { return now })
	h.SetReconnectGrace(hub.ReconnectGraceConfig{Grace: 10 * time.Second})
	h.NoteObservationStart()
	now = now.Add(500 * time.Millisecond)

	doctor := &diagnostics.DoctorService{
		Nodes: h,
		Settings: func(uuid string) (diagnostics.ConnectionNode, error) {
			node, err := st.NodeByUUID(uuid)
			if err != nil {
				return diagnostics.ConnectionNode{}, err
			}
			return diagnostics.ConnectionNode{UUID: node.UUID, Mode: "agent_dial"}, nil
		},
	}

	router := api.Router(api.Deps{
		Store:       st,
		Bus:         st.Bus,
		AuthSigner:  signer,
		Online:      h.Online,
		CallNode:    h.CallNode,
		NodeRuntime: h,
		NodeDoctor:  doctor,
	})
	loginRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"gpuworks-test-password-2026"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK || len(loginRec.Result().Cookies()) == 0 {
		t.Fatalf("login status=%d cookies=%d body=%s", loginRec.Code, len(loginRec.Result().Cookies()), loginRec.Body.String())
	}
	cookie := loginRec.Result().Cookies()[0]
	var loginBody struct {
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.Unmarshal(loginRec.Body.Bytes(), &loginBody)

	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", loginBody.CSRFToken)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	assert503Reconnecting := func(name string, rec *httptest.ResponseRecorder, wantUUID string) {
		t.Helper()
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: status = %d, want 503; body=%s", name, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Retry-After") != "1" {
			t.Fatalf("%s: Retry-After = %q, want 1", name, rec.Header().Get("Retry-After"))
		}
		if rec.Header().Get(proto.RefusalHeader) != "node_session_reconnecting" {
			t.Fatalf("%s: %s = %q, want node_session_reconnecting", name, proto.RefusalHeader, rec.Header().Get(proto.RefusalHeader))
		}
		var payload struct {
			Code   string         `json:"code"`
			Retry  bool           `json:"retry"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("%s: decode %q: %v", name, rec.Body.String(), err)
		}
		if payload.Code != messages.ErrorNodeSessionReconnecting || !payload.Retry || payload.Params["node"] != wantUUID {
			t.Fatalf("%s: body = %+v, want code=%s retry=true node=%s", name, payload, messages.ErrorNodeSessionReconnecting, wantUUID)
		}
	}

	// Migrating node (store state=online, no live session yet, inside grace):
	assert503Reconnecting("POST /models/local", do(http.MethodPost, "/api/v1/models/local", `{"node_uuid":"`+migrating.UUID+`","path":"/models/demo"}`), migrating.UUID)
	assert503Reconnecting("GET /nodes/{uuid}/fs", do(http.MethodGet, "/api/v1/nodes/"+migrating.UUID+"/fs?path=/models", ""), migrating.UUID)
	assert503Reconnecting("POST /nodes/{uuid}/doctor", do(http.MethodPost, "/api/v1/nodes/"+migrating.UUID+"/doctor", `{}`), migrating.UUID)

	// Genuinely offline node keeps its distinct non-503 responses with no Retry-After.
	if rec := do(http.MethodPost, "/api/v1/models/local", `{"node_uuid":"`+offline.UUID+`","path":"/models/demo"}`); rec.Code != http.StatusBadRequest || rec.Header().Get("Retry-After") != "" {
		t.Fatalf("offline POST /models/local = %d Retry-After=%q body=%s, want 400 without Retry-After", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/nodes/"+offline.UUID+"/fs?path=/models", ""); rec.Code != http.StatusConflict || rec.Header().Get("Retry-After") != "" {
		t.Fatalf("offline GET /fs = %d Retry-After=%q body=%s, want 409 without Retry-After", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/nodes/"+offline.UUID+"/doctor", `{}`); rec.Code != http.StatusOK {
		t.Fatalf("offline POST /doctor = %d body=%s, want 200 connection diagnosis report", rec.Code, rec.Body.String())
	}
}
