package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestNodeHasGPUWireFollowsObservedInventory(t *testing.T) {
	rig := newTokenRig(t)
	node, _, err := rig.st.CreateNodePending("inventory")
	if err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		for _, path := range []string{"/api/v1/nodes", "/api/v1/nodes?page=1&page_size=10", "/api/v1/nodes/" + node.UUID} {
			rec := rig.do(rig.session, http.MethodGet, path, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("%s = %d %s", path, rec.Code, rec.Body)
			}
			var out map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if items, ok := out["items"]; ok {
				var rows []map[string]json.RawMessage
				if err := json.Unmarshal(items, &rows); err != nil || len(rows) != 1 {
					t.Fatalf("rows = %s, err=%v", items, err)
				}
				out = rows[0]
			}
			if got := string(out["has_gpu"]); got != want {
				t.Errorf("%s has_gpu = %q, want literal %s", path, got, want)
			}
		}
	}
	report := func(st proto.NodeStatus) {
		t.Helper()
		if err := rig.st.UpdateNodeStatus(node.UUID, st); err != nil {
			t.Fatal(err)
		}
	}
	check("null")
	if err := rig.st.SetNodeState(node.UUID, store.NodeStateOnline); err != nil {
		t.Fatal(err)
	}
	check("null")
	failed, ok := false, true
	report(proto.NodeStatus{GPUProbeOK: &failed, GPUProbeError: "inventory unavailable"})
	check("null")
	report(proto.NodeStatus{GPUProbeOK: &ok})
	check("false")
	report(proto.NodeStatus{GPUProbeOK: &failed, GPUProbeError: "inventory unavailable"})
	check("null")
	report(proto.NodeStatus{GPUProbeOK: &failed, GPUProbeError: "CLI unavailable", GPUs: []proto.GPUInfo{{Index: -1, PCIeBDF: "0000:1a:00.0", Ownership: accelerator.CardPassedThrough}}})
	check("true")
	report(proto.NodeStatus{GPUProbeOK: &failed, GPUProbeError: "inventory unavailable"})
	check("true")
	if err := rig.st.SetNodeState(node.UUID, store.NodeStateOffline); err != nil {
		t.Fatal(err)
	}
	check("true")
	report(proto.NodeStatus{}) // Legacy agents omit gpu_probe_ok.
	check("false")
	report(proto.NodeStatus{GPUProbeOK: &ok, GPUs: []proto.GPUInfo{{Index: 0, UUID: "GPU-a", Healthy: true}}})
	check("true")
	report(proto.NodeStatus{GPUProbeOK: &ok})
	check("false")
}

func TestNodeHasGPUOnAddressUpdates(t *testing.T) {
	rig := newTokenRig(t)
	for _, tc := range []struct{ mode, path, body string }{
		{"agent_dial", "server-url", `{"server_url":"http://example.com:8800"}`},
		{"server_dial", "server-dial-address", `{"host_address":"10.0.0.6:19090"}`},
	} {
		n, _, err := rig.st.CreateNodePending(tc.mode, tc.mode)
		if err != nil {
			t.Fatal(err)
		}
		if tc.mode == "agent_dial" {
			err = rig.st.SetNodeServerURL(n.UUID, "http://example.com:8801")
		} else {
			err = rig.st.SetNodeServerDialListen(n.UUID, "0.0.0.0:19090")
		}
		if err != nil {
			t.Fatal(err)
		}
		ok := true
		if err := rig.st.UpdateNodeStatus(n.UUID, proto.NodeStatus{GPUProbeOK: &ok, GPUs: []proto.GPUInfo{{Index: -1, PCIeBDF: "0000:1a:00.0", Ownership: accelerator.CardPassedThrough}}}); err != nil {
			t.Fatal(err)
		}
		rec := rig.do(rig.session, http.MethodPut, "/api/v1/nodes/"+n.UUID+"/"+tc.path, tc.body)
		var out map[string]json.RawMessage
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil || string(out["has_gpu"]) != "true" {
			t.Errorf("%s: %d %s", tc.path, rec.Code, rec.Body)
		}
	}
}
