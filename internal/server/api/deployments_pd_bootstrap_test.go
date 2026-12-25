package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// pdBootstrapFixture is two online Ascend nodes whose inventories name their
// interfaces, management address and usable accelerator ports, attached to an
// accelerator RDMA compute network. attach controls the node attachment
// overrides, so a test can pin one node's bootstrap to something the inventory
// does not report.
func pdBootstrapFixture(t *testing.T, networkType, cidr string, attach func(st *store.Store, networkID uint, nodes map[string]*store.Node)) (*apiHandlers, uint, *store.Store, uint) {
	t.Helper()
	h, modelID, st := pdAPIFixture(t)
	network, err := st.CreateNetwork(&store.Network{Name: "npu-net", Type: networkType, CIDR: cidr, Roles: store.EncodeStringList([]string{netplan.RoleCompute})})
	if err != nil {
		t.Fatal(err)
	}
	nodes := map[string]*store.Node{}
	for i, uuid := range []string{"pd-a", "pd-b"} {
		status := nodeStatusTwoGPUs(uuid, i)
		status.Sys = proto.SysInfo{Hostname: uuid, Arch: "arm64", GPUVendor: "ascend", Framework: "cann", FrameworkVersion: "9.1"}
		status.Network = &proto.NetInventory{
			Interfaces: []proto.NetInterface{{Name: "br0", Addrs: []string{fmt.Sprintf("198.51.100.%d/16", 31+i)}}},
			Management: &proto.ManagementAddress{Interface: "br0", IP: fmt.Sprintf("198.51.100.%d", 31+i)},
		}
		for card := range status.GPUs {
			status.GPUs[card] = proto.GPUInfo{Index: card, Name: "Ascend 910B4", Vendor: "ascend", ArchID: "910B4", MemoryTotalBytes: 32 << 30, Healthy: true}
			status.Network.AcceleratorPorts = append(status.Network.AcceleratorPorts, proto.AcceleratorPort{
				Name: fmt.Sprintf("npu%d", card), Index: card, IP: fmt.Sprintf("203.0.113.%d", i*2+card+1), Netmask: "255.255.0.0", State: "UP",
			})
		}
		if err := st.UpdateNodeStatus(uuid, status); err != nil {
			t.Fatal(err)
		}
		if err := st.SetNodeState(uuid, store.NodeStateOnline); err != nil {
			t.Fatal(err)
		}
		node, err := st.NodeByUUID(uuid)
		if err != nil {
			t.Fatal(err)
		}
		nodes[uuid] = node
	}
	attach(st, network.ID, nodes)
	return h, modelID, st, network.ID
}

func ascendPDBody(modelID uint) string {
	return fmt.Sprintf(`{"name":"ascend-pd","model_id":%d,"engine":"vllm","image":"gpuworks/gpuworks-runner:cann9.1-910b-vllm0.26.0rc1-r2","quick_params":{"max_model_len":4096},"placement":{"pd":{"mode":"vllm-ascend-mooncake","roles":{"prefill":{"tp":1,"units":[{"node_uuid":"pd-a","gpus":[0]}]},"decode":{"tp":1,"units":[{"node_uuid":"pd-b","gpus":[1]}]}}}}}`, modelID)
}

// A pinned loopback bootstrap is not an exempt one-host fallback: a PD
// group whose rank resolves to 127.0.0.1 while its node reports a different
// pair cannot be reached from another host, so evaluation names the mismatch
// and creation refuses the request without storing a deployment.
func TestCreatePDRefusesPinnedLoopbackBootstrapAcrossHosts(t *testing.T) {
	h, modelID, st, _ := pdBootstrapFixture(t, netplan.TypeAcceleratorRDMA, "", func(st *store.Store, networkID uint, nodes map[string]*store.Node) {
		if _, err := st.CreateNetworkAttachment(&store.NetworkAttachment{NetworkID: networkID, NodeID: nodes["pd-a"].ID, Interface: "br0", IP: "127.0.0.1"}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.CreateNetworkAttachment(&store.NetworkAttachment{NetworkID: networkID, NodeID: nodes["pd-b"].ID}); err != nil {
			t.Fatal(err)
		}
	})
	body := ascendPDBody(modelID)
	status, raw := evaluateForFieldErrors(t, h, body)
	errs := fieldErrorsOf(t, raw)
	if status != http.StatusOK || len(errs) != 1 || errs[0].Field != "placement.pd" || errs[0].Code != messages.ErrorPDNetworkBootstrapMismatch {
		t.Fatalf("evaluate = %d %s, want placement.pd %s", status, raw, messages.ErrorPDNetworkBootstrapMismatch)
	}
	if errs[0].Params["node"] != "pd-a" || errs[0].Params["ip"] != "127.0.0.1" || errs[0].Params["network"] != "npu-net" {
		t.Fatalf("mismatch params = %+v", errs[0].Params)
	}
	rec := httptest.NewRecorder()
	h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("create = %d %s, want 400", rec.Code, rec.Body.String())
	}
	code, params := errorBody(t, rec.Body.String())
	if code != messages.ErrorPDNetworkBootstrapMismatch || params["node"] != "pd-a" || params["ip"] != "127.0.0.1" {
		t.Fatalf("create error = %s %+v, want %s on pd-a 127.0.0.1", code, params, messages.ErrorPDNetworkBootstrapMismatch)
	}
	if deps, err := st.ListDeployments(); err != nil || len(deps) != 0 {
		t.Fatalf("refused create left deployments: %v, error: %v", deps, err)
	}
}

// The same fixture with no pinned override resolves both nodes to the
// addresses their inventories report and is accepted.
func TestCreatePDAcceptsMatchingAcceleratorBootstrap(t *testing.T) {
	h, modelID, _, _ := pdBootstrapFixture(t, netplan.TypeAcceleratorRDMA, "", func(st *store.Store, networkID uint, nodes map[string]*store.Node) {
		for _, node := range nodes {
			if _, err := st.CreateNetworkAttachment(&store.NetworkAttachment{NetworkID: networkID, NodeID: node.ID}); err != nil {
				t.Fatal(err)
			}
		}
	})
	rec := httptest.NewRecorder()
	h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(ascendPDBody(modelID)))))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s, want 201", rec.Code, rec.Body.String())
	}
}

// Local PPU IPC copies the KV card to card inside one host; it does not use
// an HCCL bootstrap pair, so an accelerator network whose CIDR matches no
// host interface must still be accepted.
func TestCreatePPUIPCAcceptsUnmatchedAcceleratorCIDR(t *testing.T) {
	h, modelID, st, _ := pdBootstrapFixture(t, netplan.TypeAcceleratorRDMA, "172.20.0.0/16", func(st *store.Store, networkID uint, nodes map[string]*store.Node) {
		for _, node := range nodes {
			if _, err := st.CreateNetworkAttachment(&store.NetworkAttachment{NetworkID: networkID, NodeID: node.ID}); err != nil {
				t.Fatal(err)
			}
		}
	})
	for i, uuid := range []string{"pd-a", "pd-b"} {
		status := nodeStatusTwoGPUs(uuid, 0)
		status.Sys = proto.SysInfo{Hostname: uuid, Arch: "amd64", GPUVendor: "ppu", Framework: "hggc", FrameworkVersion: "13.0"}
		status.Network = &proto.NetInventory{
			Interfaces: []proto.NetInterface{{Name: "eth0", Addrs: []string{fmt.Sprintf("10.0.0.%d/24", 11+i)}}},
			Management: &proto.ManagementAddress{Interface: "eth0", IP: fmt.Sprintf("10.0.0.%d", 11+i)},
		}
		for card := range status.GPUs {
			status.GPUs[card] = proto.GPUInfo{Index: card, Name: "PPU ZW810E", Vendor: "ppu", ArchID: "zw810e", MemoryTotalBytes: 96 << 30, Healthy: true}
			status.Network.AcceleratorPorts = append(status.Network.AcceleratorPorts, proto.AcceleratorPort{
				Name: fmt.Sprintf("ppu%d", card), Index: card, IP: fmt.Sprintf("203.0.114.%d", i*2+card+1), Netmask: "255.255.0.0", State: "UP",
			})
		}
		if err := st.UpdateNodeStatus(uuid, status); err != nil {
			t.Fatal(err)
		}
	}
	body := fmt.Sprintf(`{"name":"ppu-ipc","model_id":%d,"engine":"sglang","image":"lmsysorg/sglang:latest","quick_params":{"max_model_len":4096},"placement":{"pd":{"mode":"sglang-ppu-ipc","roles":{"prefill":{"tp":1,"units":[{"node_uuid":"pd-a","gpus":[0]}]},"decode":{"tp":1,"units":[{"node_uuid":"pd-a","gpus":[1]}]}}}}}`, modelID)
	rec := httptest.NewRecorder()
	h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s, want 201", rec.Code, rec.Body.String())
	}
	var out dto.Deployment
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.PD == nil || out.PD.Mode != "sglang-ppu-mooncake-ipc" {
		t.Fatalf("pd = %+v", out.PD)
	}
}
