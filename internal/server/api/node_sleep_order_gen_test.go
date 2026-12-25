package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// The node detail API flags agents lacking proto.CapSleepOrderGen with
// AGENT_UPGRADE_REQUIRED, marks capable online agents supported, marks offline
// nodes unknown, and omits sleep_order_gen on the node list.
func TestNodeAPICarriesSleepOrderGenCapabilityAsWireJSON(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "node_sleep_order_gen"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	signer, err := auth.NewTokenSigner("node-sleep-order-gen", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := managementSessionTestToken(t, st, signer, auth.Claims{Username: "admin", Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	for _, uuid := range []string{"current", "legacy", "offline"} {
		if _, err := st.RegisterNode(uuid, store.HashToken(uuid), uuid); err != nil {
			t.Fatal(err)
		}
	}
	caps := map[string][]string{
		"current": {proto.CapSleepOrderGen},
		"legacy":  {proto.CapCardChecks},
		"offline": {proto.CapSleepOrderGen},
	}
	router := Router(Deps{
		Store: st, AuthSigner: signer,
		Online:   func(uuid string) bool { return uuid != "offline" },
		NodeCaps: func(uuid string) []string { return caps[uuid] },
	})
	get := func(path string) []byte {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+admin)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body)
		}
		return rec.Body.Bytes()
	}
	for uuid, want := range map[string]string{
		"current": `{"status":"supported"}`,
		"legacy":  `{"status":"unsupported","code":"AGENT_UPGRADE_REQUIRED"}`,
		"offline": `{"status":"unknown"}`,
	} {
		var node map[string]json.RawMessage
		if err := json.Unmarshal(get("/api/v1/nodes/"+uuid), &node); err != nil {
			t.Fatal(err)
		}
		if got := string(node["sleep_order_gen"]); got != want {
			t.Errorf("%s sleep_order_gen = %s, want %s", uuid, got, want)
		}
	}
	var list struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(get("/api/v1/nodes"), &list); err != nil {
		t.Fatal(err)
	}
	for _, item := range list.Items {
		if raw, present := item["sleep_order_gen"]; present {
			t.Fatalf("node list carries sleep_order_gen %s", raw)
		}
	}
}
