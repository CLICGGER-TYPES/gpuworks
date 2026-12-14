package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestEvaluateTellsAnotherTenant' ./internal/server/api/

// evaluateAsCaller posts body to the evaluation as a caller of tenant with
// role and returns the answer's top-level keys.
func evaluateAsCaller(t *testing.T, h *apiHandlers, body string, tenant uint, role string) map[string]json.RawMessage {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(body))
	r = r.WithContext(context.WithValue(r.Context(), identityKey{}, identity{claims: auth.Claims{UserID: 7, Username: "dora", Role: role, TenantID: tenant}}))
	rec := httptest.NewRecorder()
	h.evaluate(rec, r)
	var answer map[string]json.RawMessage
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &answer) != nil {
		t.Fatalf("tenant %d %s: evaluate = %d %s", tenant, role, rec.Code, rec.Body)
	}
	return answer
}

// expectTenantSection checks that a second tenant's admin and member both read
// key exactly as want, and that the default tenant's admin reads every one of
// platform in it.
func expectTenantSection(t *testing.T, h *apiHandlers, body, key, want string, platform ...string) {
	t.Helper()
	got := string(evaluateAsCaller(t, h, body, uint(store.DefaultTenantID), auth.RoleAdmin)[key])
	for _, value := range platform {
		if !strings.Contains(got, value) {
			t.Fatalf("the default tenant's %s = %s, want it to hold %s", key, got, value)
		}
	}
	for _, role := range []string{auth.RoleAdmin, "user"} {
		if got := string(evaluateAsCaller(t, h, body, 2, role)[key]); got != want {
			t.Errorf("tenant 2's %s %s =\n%s\nwant\n%s", role, key, got, want)
		}
	}
}

// Two nodes on different compute networks, with no management address to
// fall back on, cannot form a group. The default tenant reads both networks'
// names in the error and the preflight check; a second tenant's callers read
// the code and the two nodes, without the network either node is on (the
// expected one included) and without the English text that names them.
func TestEvaluateTellsAnotherTenantANetworkMismatchWithoutTheNetworks(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "evaluate_tenant_mismatch"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/mismatch", Revision: "main", Name: "mismatch", WeightBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	for i, uuid := range []string{"fabric-a", "fabric-b"} {
		launchConfigNode(t, st, uuid)
		status := nodeStatusTwoGPUs(uuid, i)
		status.Network = &proto.NetInventory{Interfaces: []proto.NetInterface{{Name: "bond0", Addrs: []string{fmt.Sprintf("10.20.1.%d/16", i+1)}}}}
		if err := st.UpdateNodeStatus(uuid, status); err != nil {
			t.Fatal(err)
		}
	}
	compute := store.EncodeStringList([]string{netplan.RoleCompute})
	for uuid, network := range map[string]*store.Network{
		"fabric-a": {Name: "rdma-east", Type: netplan.TypeHostRDMA, CIDR: "10.20.0.0/16", Roles: compute},
		"fabric-b": {Name: "eth-west", Type: netplan.TypeHostEthernet, CIDR: "10.20.0.0/16", Roles: compute},
	} {
		created, err := st.CreateNetwork(network)
		if err != nil {
			t.Fatal(err)
		}
		node, err := st.NodeByUUID(uuid)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.CreateNetworkAttachment(&store.NetworkAttachment{NetworkID: created.ID, NodeID: node.ID}); err != nil {
			t.Fatal(err)
		}
	}
	useDefaultImage(t, "vllm", "example/vllm:test")
	h := &apiHandlers{d: Deps{Store: st}}
	body := fmt.Sprintf(`{"model_id":%d,"engine":"vllm","nnodes":2,"node_uuids":["fabric-a","fabric-b"],"placement":{"tp":2}}`, model.ID)
	expectTenantSection(t, h, body, "errors",
		`[{"field":"node_uuids","code":"COMPUTE_NETWORK_MISMATCH","params":{"node":"fabric-a","other":"fabric-b"}}]`,
		`"expected":"eth-west"`, `"network":"rdma-east"`)
	expectTenantSection(t, h, body, "preflight",
		`{"ok":false,"checks":[{"id":"node_count","status":"pass","code":"PREFLIGHT_NODE_COUNT_OK","params":{"count":2},"message":"2 nodes selected"},`+
			`{"id":"node_list","status":"pass","code":"PREFLIGHT_NODE_LIST_OK","message":"every node is selected once"},`+
			`{"id":"port_range","status":"pass","code":"PREFLIGHT_PORT_OK","params":{"port":29500},"message":"port 29500 is in range"},`+
			`{"id":"node_online","status":"pass","code":"PREFLIGHT_NODE_ONLINE","params":{"node":"fabric-a"},"message":"node fabric-a is online"},`+
			`{"id":"node_online","status":"pass","code":"PREFLIGHT_NODE_ONLINE","params":{"node":"fabric-b"},"message":"node fabric-b is online"},`+
			`{"id":"shared_network","status":"fail","code":"COMPUTE_NETWORK_MISMATCH","params":{"node":"fabric-a","other":"fabric-b"}}]}`,
		`"expected":"eth-west"`, `but node fabric-b is on eth-west`)
}

// An Ascend node whose dGPU probe failed cannot take a dGPU quota. The
// default tenant reads what the probe printed; a second tenant's callers
// read the candidate's node, backend and reason code without the probe's
// output or the English text that repeats it.
func TestEvaluateTellsAnotherTenantAFailedProbeWithoutItsOutput(t *testing.T) {
	h, modelID := partitionPoolFixture(t, map[string]string{})
	if _, err := h.d.Store.RegisterNode("probe-node", store.HashToken("token"), "probe-node"); err != nil {
		t.Fatal(err)
	}
	sys := proto.SysInfo{Hostname: "probe-node", Arch: "amd64", GPUVendor: "ascend", Framework: "cann", FrameworkVersion: "8.5.1", RuntimeDriver: "docker", PartitionSafetyProtocol: 1,
		PartitionAssets: []proto.AssetReport{{Backend: accelerator.BackendAscendLogical, Root: "/assets", Files: []string{"libvgpu.so", "libvruntime.so"}}},
		PartitionProbes: []proto.PartitionProbeResult{{Backend: accelerator.BackendAscendLogical, GPUIndex: new(int), Status: proto.PartitionProbeFailed, Detail: "/opt/vendor/libvgpu.so: probe exited 1"}}}
	if err := h.d.Store.UpdateNodeStatus("probe-node", proto.NodeStatus{Sys: sys, GPUs: []proto.GPUInfo{{
		Index: 0, Name: "accelerator", Vendor: "ascend", ArchID: "910B4", MemoryTotalBytes: 64 << 30, Healthy: true,
	}}}); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"model_id":%d,"engine":"vllm","placement_mode":"auto","target_vendor":"ascend","vram_limit_gib":16}`, modelID)
	expectTenantSection(t, h, body, "candidates",
		`[{"node_uuid":"probe-node","node_name":"probe-node","ok":false,"reason":{"code":"partition_unavailable","params":{"backend":"Ascend dGPU","node":"probe-node","reason_code":"PARTITION_PROBE_FAILED"}}}]`,
		`"probe_detail":"/opt/vendor/libvgpu.so: probe exited 1"`, `dGPU probe failed: /opt/vendor/libvgpu.so`)
}

// A draft that asks for a card no node has cannot be planned anywhere, and
// each candidate carries the planner's own text, which no code stands for.
// A second tenant's callers read the neutral text create refusals use.
func TestEvaluateTellsAnotherTenantAFailedPlanInNeutralText(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	modelID := automaticPlacementModel(t, st)
	body := fmt.Sprintf(`{"model_id":%d,"engine":"vllm","placement_mode":"auto","target_vendor":"nvidia","placement":{"gpus":[3]}}`, modelID)
	var want []string
	for _, node := range []string{"auto-small", "auto-big", "auto-labelled"} {
		want = append(want, `{"node_uuid":"`+node+`","node_name":"`+node+`","ok":false,`+
			`"reason":{"code":"plan_failed","message":"the platform refused the request; its reason is not shown to this account"}}`)
	}
	expectTenantSection(t, h, body, "candidates", "["+strings.Join(want, ",")+"]",
		`"message":"resolve launch: node auto-small has no GPU with index 3"`)
}
