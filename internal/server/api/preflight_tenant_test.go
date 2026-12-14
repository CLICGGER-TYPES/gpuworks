package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestPreflightIsRefusedOutsideTheDefaultTenant' ./internal/server/api/

// The network preflight reads the platform's nodes and has them probe each
// other. A second tenant's administrator and member are refused before any
// of it: a node that exists, one that does not and one that is offline get
// the same answer, and no node is called. The default tenant's callers get
// the answers they always did.
func TestPreflightIsRefusedOutsideTheDefaultTenant(t *testing.T) {
	var calls atomic.Int32
	online := map[string]bool{}
	rig := newTokenRig(t, func(d *Deps) {
		d.Online = func(uuid string) bool { return online[uuid] }
		d.CallNode = func(_ context.Context, _ string, method string, _ any) (json.RawMessage, error) {
			calls.Add(1)
			switch method {
			case proto.RPCNetBenchStart:
				return json.RawMessage(`{"port":29500}`), nil
			case proto.RPCNetProbe:
				return json.RawMessage(`{"reachable":true,"rtt_ms_p50":0.4,"rtt_ms_p99":0.8}`), nil
			default:
				return json.RawMessage(`{"stopped":true}`), nil
			}
		}
	})
	t.Cleanup(func() { _ = rig.st.Close() })
	if err := rig.st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	for uuid, host := range map[string]string{"node-a": "10.0.0.1", "node-b": "10.0.0.2", "node-off": "10.0.0.3"} {
		node, err := rig.st.RegisterNode(uuid, store.HashToken("token-"+uuid), uuid)
		if err != nil {
			t.Fatal(err)
		}
		if err := rig.st.UpdateNodeStatus(node.UUID, proto.NodeStatus{Network: testManagement(host)}); err != nil {
			t.Fatal(err)
		}
		online[uuid] = uuid != "node-off"
	}
	post := func(bearer, body string) (int, string) {
		rec := rig.do(bearer, http.MethodPost, "/api/v1/deployments/preflight", body)
		return rec.Code, strings.TrimSpace(rec.Body.String())
	}
	bodies := map[string]string{
		"existing": `{"node_uuids":["node-a","node-b"],"port":29500}`,
		"unknown":  `{"node_uuids":["node-a","missing"],"port":29500}`,
		"offline":  `{"node_uuids":["node-a","node-off"],"port":29500}`,
		"invalid":  `{"node_uuids":["node-a"],"port":0}`,
	}
	const refused = `{"code":"PREFLIGHT_NODES_NOT_VISIBLE","error":"the network preflight reads the platform's nodes, which this account may not"}`
	for name, bearer := range map[string]string{
		"administrator": tenantSession(t, rig, 2, "t2-admin", auth.RoleAdmin),
		"member":        tenantSession(t, rig, 2, "t2-member", "user"),
	} {
		for draft, body := range bodies {
			if code, got := post(bearer, body); code != http.StatusForbidden || got != refused {
				t.Errorf("tenant 2 %s, %s nodes: %d %s, want 403 %s", name, draft, code, got, refused)
			}
		}
	}
	// An anonymous caller is refused before the tenant is asked.
	const anonymous = `{"code":"AUTHENTICATION_REQUIRED","error":"authentication required"}`
	if code, got := post("", bodies["existing"]); code != http.StatusUnauthorized || got != anonymous {
		t.Errorf("anonymous: %d %s, want 401 %s", code, got, anonymous)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("tenant 2's and anonymous preflights called the nodes %d times, want 0", n)
	}
	// The default tenant's administrator: the same drafts answer as before.
	for _, c := range []struct {
		draft string
		code  int
		body  string
	}{
		{"unknown", http.StatusBadRequest, `{"code":"PREFLIGHT_NODE_INVALID","error":"node missing: not found","params":{"detail":"not found","node":"missing"}}`},
		{"offline", http.StatusConflict, `{"code":"PREFLIGHT_NODE_OFFLINE","error":"node node-off is offline","params":{"node":"node-off"}}`},
	} {
		if code, got := post(rig.session, bodies[c.draft]); code != c.code || got != c.body {
			t.Errorf("default tenant, %s nodes: %d %s, want %d %s", c.draft, code, got, c.code, c.body)
		}
	}
	if code, got := post(rig.session, bodies["existing"]); code != http.StatusOK || !strings.HasPrefix(got, `{"ok":`) || calls.Load() == 0 {
		t.Errorf("default tenant, existing nodes: %d %s after %d calls, want 200 with the nodes called", code, got, calls.Load())
	}
}
