package api

import (
	"encoding/json"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A card this node's runtime does not carry says so on the wire, in both
// views, and stays healthy: the verdict is the server's, the reason names
// the runtime, and no action is offered that could not place work.
func TestACardItsRuntimeDoesNotCarrySaysWhyOnTheWire(t *testing.T) {
	n := newNetworkAPI(t)
	if _, err := n.store.RegisterNode("runtime", store.HashToken("runtime"), "runtime"); err != nil {
		t.Fatal(err)
	}
	ok := true
	cards := []proto.GPUInfo{{Index: 0, UUID: "GPU-mx", Name: "MXC550", Vendor: "metax", PCIeBDF: "0000:0f:00.0", MemoryTotalBytes: 64 << 30, Healthy: true}}
	if err := n.store.UpdateNodeStatus("runtime", proto.NodeStatus{GPUProbeOK: &ok, GPUs: cards, Sys: proto.SysInfo{OS: "linux", Arch: "amd64", RuntimeDriver: "nerdctl"}}); err != nil {
		t.Fatal(err)
	}
	if err := n.store.SetNodeState("runtime", store.NodeStateOnline); err != nil {
		t.Fatal(err)
	}

	t.Run("node detail", func(t *testing.T) {
		raw := n.memberGet("/api/v1/nodes/runtime")
		var node dto.Node
		if err := json.Unmarshal(raw, &node); err != nil {
			t.Fatal(err)
		}
		if len(node.GPUs) != 1 {
			t.Fatalf("cards = %d, want the node's card", len(node.GPUs))
		}
		card := node.GPUs[0]
		if card.Schedulable || card.RuntimeRefusal == nil || card.RuntimeRefusal.Code != "runtime_unsupported" {
			t.Fatalf("card = %+v, want it refused by its runtime", card)
		}
		if card.RuntimeRefusal.Params["required_runtime"] != "docker" {
			t.Fatalf("refusal params = %v, want the runtime the vendor requires", card.RuntimeRefusal.Params)
		}
		if card.HealthStatus != accelerator.HealthOK {
			t.Fatalf("health = %q, want OK: a card the runtime does not carry is not faulty", card.HealthStatus)
		}
		if slices.Contains(card.SchedulingActions, "schedulable") {
			t.Fatalf("actions = %v, want no offer to enable scheduling on a card the node's runtime does not carry", card.SchedulingActions)
		}
		if len(card.SchedulingActions) != 0 {
			t.Fatalf("actions = %v, want none on a card the node's runtime does not carry", card.SchedulingActions)
		}
		if !json.Valid(raw) {
			t.Fatal("node detail is not JSON")
		}
		var wire struct {
			GPUs []map[string]any `json:"gpus"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatal(err)
		}
		assertJSONValues(t, wire.GPUs[0], map[string]any{
			"schedulable": false, "health_status": accelerator.HealthOK,
		})
	})

	t.Run("gpu list", func(t *testing.T) {
		raw := n.memberGet("/api/v1/gpus?page=1&page_size=10")
		var page dto.GPUPage
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 1 {
			t.Fatalf("items = %d, want the node's card", len(page.Items))
		}
		item := page.Items[0]
		if item.Schedulable || item.AllocationState != "unusable" {
			t.Fatalf("item = %+v, want it refused", item)
		}
		if item.RuntimeRefusal == nil || item.RuntimeRefusal.Code != "runtime_unsupported" {
			t.Fatalf("item = %+v, want the runtime named", item)
		}
		if item.HealthStatus != accelerator.HealthOK {
			t.Fatalf("health = %q, want OK: \"unusable\" here is the runtime, not a fault", item.HealthStatus)
		}
		var wire struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatal(err)
		}
		assertJSONValues(t, wire.Items[0], map[string]any{
			"schedulable": false, "allocation_state": "unusable", "health_status": accelerator.HealthOK,
		})
		refusal, ok := wire.Items[0]["runtime_refusal"].(map[string]any)
		if !ok || refusal["code"] != "runtime_unsupported" {
			t.Fatalf("runtime_refusal = %#v, want the code on the wire", wire.Items[0]["runtime_refusal"])
		}
	})

	t.Run("enabling is refused", func(t *testing.T) {
		code, out := n.do(n.member, "PUT", "/api/v1/nodes/runtime/gpus/scheduling", `{"pcie_bdf":"0000:0f:00.0","scheduling":"schedulable"}`)
		if code != 409 || out["code"] != proto.ErrorAcceleratorRuntimeUnsupported {
			t.Fatalf("enable runtime-refused card = %d %v, want 409 %s", code, out, proto.ErrorAcceleratorRuntimeUnsupported)
		}
		params, _ := out["params"].(map[string]any)
		if params["required_runtime"] != "docker" || params["runtime"] != "nerdctl" {
			t.Fatalf("refusal params = %v, want the runtime requirement and actual runtime", params)
		}
		raw := n.memberGet("/api/v1/nodes/runtime")
		var node dto.Node
		if err := json.Unmarshal(raw, &node); err != nil {
			t.Fatal(err)
		}
		if len(node.GPUs) != 1 || node.GPUs[0].SchedulingAllowed || node.GPUs[0].Schedulable {
			t.Fatalf("refused enable changed the card: %+v", node.GPUs)
		}
	})
}
