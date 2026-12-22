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
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestKunlunMultiNodeEvaluateAndCreatePreserveGlobalTP(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "kunlun_multinode_tp"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for rank, uuid := range []string{"p800-a", "p800-b"} {
		if _, err := st.RegisterNode(uuid, store.HashToken("token"), uuid); err != nil {
			t.Fatal(err)
		}
		if err := st.UpdateNodeStatus(uuid, proto.NodeStatus{
			Sys:     proto.SysInfo{Hostname: uuid, OS: "linux", Arch: "amd64", RuntimeDriver: "docker", GPUVendor: "kunlunxin", Framework: "xre"},
			Network: kunlunRankInventory(rank),
			GPUs: []proto.GPUInfo{
				{Index: 0, Name: "P800 PCIe", Vendor: "kunlunxin", ArchID: "kl3", MemoryTotalBytes: 96 << 30, Healthy: true},
				{Index: 1, Name: "P800 PCIe", Vendor: "kunlunxin", ArchID: "kl3", MemoryTotalBytes: 96 << 30, Healthy: true},
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	attachKunlunTestNetwork(t, st, "p800-a", "p800-b")
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "Qwen/Qwen3-0.6B", Name: "Qwen3-0.6B", WeightBytes: 1519182438,
		Meta: `{"model_type":"qwen3","num_hidden_layers":28,"hidden_size":1024,"num_attention_heads":16,"num_key_value_heads":8,"max_position_embeddings":40960}`})
	if err != nil {
		t.Fatal(err)
	}
	h := &apiHandlers{d: Deps{Store: st}}
	body := fmt.Sprintf(`{"name":"p800-multinode","model_id":%d,"engine":"sglang","target_vendor":"kunlunxin","image":"example/kunlun:sglang","nnodes":2,"node_uuids":["p800-a","p800-b"],"container_overrides":{"env":{"BKCL_RDMA_NICS":"rdma0"}},"placement":{"tp":4,"pp":1}}`, model.ID)
	evaluate := func(body string) dto.EvaluateResponse {
		t.Helper()
		rec := httptest.NewRecorder()
		h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(body)))
		var result dto.EvaluateResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("evaluate: %d %s, %v", rec.Code, rec.Body.String(), err)
		}
		return result
	}
	result := evaluate(body)
	if !result.OK || len(result.RankCommands) != 2 {
		t.Fatalf("multinode preview: %+v", result)
	}
	for rank, command := range result.RankCommands {
		argv := strings.Join(command.Command, " ")
		if command.NodeRank != rank || command.Headless != (rank == 1) || !strings.Contains(argv, "--tp-size 4") || !strings.Contains(argv, fmt.Sprintf("--nnodes 2 --node-rank %d", rank)) || !strings.Contains(argv, "--dist-init-addr 198.51.100.10:29500") {
			t.Fatalf("rank %d: %+v", rank, command)
		}
	}
	created := httptest.NewRecorder()
	h.createDeployment(created, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
	if created.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", created.Code, created.Body.String())
	}
	var dep dto.Deployment
	if err := json.Unmarshal(created.Body.Bytes(), &dep); err != nil {
		t.Fatal(err)
	}
	if dep.NNodes != 2 || len(dep.NodeUUIDs) != 2 || dep.MasterAddr != "198.51.100.10" {
		t.Fatalf("created topology: %+v", dep)
	}
	pipelineBody := strings.NewReplacer(`"tp":4`, `"tp":2`, `"pp":1`, `"pp":2`).Replace(body)
	pipeline := evaluate(pipelineBody)
	if !pipeline.OK || len(pipeline.RankCommands) != 2 {
		t.Fatalf("pipeline-parallel preview: %+v", pipeline)
	}
	for _, command := range pipeline.RankCommands {
		if !strings.Contains(strings.Join(command.Command, " "), "--pp-size 2") {
			t.Fatalf("pipeline rank %d: %+v", command.NodeRank, command)
		}
	}
	for _, bad := range []string{
		strings.Replace(body, `["p800-a","p800-b"]`, `["p800-a","p800-a"]`, 1),
	} {
		if result := evaluate(bad); result.OK {
			t.Fatalf("invalid topology accepted: %s", bad)
		}
		rec := httptest.NewRecorder()
		h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(bad))))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid create: %d %s", rec.Code, rec.Body.String())
		}
	}
	if deps, err := st.ListDeployments(); err != nil || len(deps) != 1 {
		t.Fatalf("invalid topology persisted: %v %v", deps, err)
	}
}

// kunlunRankStore registers one online node per entry, each with two cards
// of its vendor, in rank order.
func kunlunRankStore(t *testing.T, name string, nodes []struct{ uuid, vendor, card, archID string }) (*store.Store, *store.Model) {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, name), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for rank, tc := range nodes {
		if _, err := st.RegisterNode(tc.uuid, store.HashToken("token"), tc.uuid); err != nil {
			t.Fatal(err)
		}
		if err := st.UpdateNodeStatus(tc.uuid, proto.NodeStatus{
			Sys:     proto.SysInfo{Hostname: tc.uuid, OS: "linux", Arch: "amd64", RuntimeDriver: "docker", GPUVendor: tc.vendor},
			Network: kunlunRankInventory(rank + 10),
			GPUs: []proto.GPUInfo{
				{Index: 0, Name: tc.card, Vendor: tc.vendor, ArchID: tc.archID, MemoryTotalBytes: 96 << 30, Healthy: true},
				{Index: 1, Name: tc.card, Vendor: tc.vendor, ArchID: tc.archID, MemoryTotalBytes: 96 << 30, Healthy: true},
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	var uuids []string
	for _, node := range nodes {
		uuids = append(uuids, node.uuid)
	}
	attachKunlunTestNetwork(t, st, uuids...)
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "Qwen/Qwen3-0.6B", Name: "Qwen3-0.6B", WeightBytes: 1519182438,
		Meta: `{"model_type":"qwen3","num_hidden_layers":28,"hidden_size":1024,"num_attention_heads":16,"num_key_value_heads":8,"max_position_embeddings":40960}`})
	if err != nil {
		t.Fatal(err)
	}
	return st, model
}

func evaluateKunlunRanks(t *testing.T, st *store.Store, body string) (int, dto.EvaluateResponse, string) {
	t.Helper()
	h := &apiHandlers{d: Deps{Store: st}}
	rec := httptest.NewRecorder()
	h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(body)))
	var result dto.EvaluateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return rec.Code, result, rec.Body.String()
}

// A Kunlun follower behind an NVIDIA leader used to reach the rank preview
// and be refused there on its own sleep support. One replica can no longer
// span GPU vendors (ADR 0057, 2026-12-02 revision), so it is refused on the
// node list, naming the Kunlun rank, before any rank is previewed.
func TestKunlunFollowerBehindAnNVIDIALeaderIsRefusedOnItsVendor(t *testing.T) {
	st, model := kunlunRankStore(t, "kunlun_rank_vendor", []struct{ uuid, vendor, card, archID string }{
		{uuid: "nvidia-a", vendor: "nvidia", card: "H100", archID: "sm_90"},
		{uuid: "p800-b", vendor: "kunlunxin", card: "P800 PCIe", archID: "kl3"},
	})
	code, result, raw := evaluateKunlunRanks(t, st, fmt.Sprintf(`{"model_id":%d,"engine":"vllm","image":"example/generic:test","nnodes":2,"node_uuids":["nvidia-a","p800-b"],"placement":{"tp":2,"pp":1},"sleepable":true}`, model.ID))
	if code != http.StatusOK || result.OK || len(result.Errors) != 1 || result.Errors[0].Code != messages.ErrorDistributedVendorMismatch ||
		result.Errors[0].Field != "node_uuids" || result.Errors[0].Params["node"] != "p800-b" || result.Errors[0].Params["vendor"] != "kunlunxin" {
		t.Fatalf("cross-vendor preview=%d %s", code, raw)
	}
	if len(result.RankCommands) != 0 {
		t.Fatalf("a refused node list previewed ranks: %+v", result.RankCommands)
	}
}

// Every Kunlun rank of a sleepable multi-node request is refused on its own
// sleep support: the preview runs the same launch preflight as create, and
// each node's eligibility carries the reason.
func TestKunlunRanksReportTheirOwnSleepRefusal(t *testing.T) {
	st, model := kunlunRankStore(t, "kunlun_rank_refusal", []struct{ uuid, vendor, card, archID string }{
		{uuid: "p800-a", vendor: "kunlunxin", card: "P800 PCIe", archID: "kl3"},
		{uuid: "p800-b", vendor: "kunlunxin", card: "P800 PCIe", archID: "kl3"},
	})
	body := fmt.Sprintf(`{"name":"test-kunlun-ranks","model_id":%d,"engine":"vllm","image":"example/generic:test","nnodes":2,"node_uuids":["p800-a","p800-b"],"placement":{"tp":2,"pp":1},"sleepable":true}`, model.ID)
	withNIC := strings.Replace(body, `"sleepable":true`, `"sleepable":true,"container_overrides":{"env":{"BKCL_RDMA_NICS":"rdma0"}}`, 1)
	code, result, raw := evaluateKunlunRanks(t, st, withNIC)
	if code != http.StatusOK || result.OK || len(result.Errors) != 1 || result.Errors[0].Code != messages.ErrorAcceleratorFeatureUnsupported ||
		result.Errors[0].Params["feature"] != "engine_sleep" || result.Errors[0].Params["vendor"] != "Kunlunxin" {
		t.Fatalf("rank preview=%d %s", code, raw)
	}
	// Each rank is still previewed in rank order on its own node, and a rank
	// its own sleep support refuses gets no command.
	if len(result.RankCommands) != 2 || result.RankCommands[0].NodeUUID != "p800-a" || result.RankCommands[1].NodeUUID != "p800-b" ||
		len(result.RankCommands[0].Command) != 0 || len(result.RankCommands[1].Command) != 0 || !result.RankCommands[1].Headless {
		t.Fatalf("per-rank resolution=%+v", result.RankCommands)
	}
	refused := 0
	for _, node := range result.EligibleNodes {
		if node.Eligible || len(node.Reasons) == 0 || node.Reasons[0].Code != "sleep_unsupported_on_node" || node.Reasons[0].Params["vendor"] != "Kunlunxin" {
			t.Fatalf("rank refusal=%+v", node)
		}
		refused++
	}
	if refused != 2 {
		t.Fatalf("eligible nodes = %+v, want both ranks refused", result.EligibleNodes)
	}

	// For a homogeneous Kunlun group the first rank with a missing NIC is
	// now the leader. Exercise both endpoints with the same launch.
	h := &apiHandlers{d: Deps{Store: st}}
	body = strings.Replace(body, `"sleepable":true`, `"sleepable":false`, 1)
	for _, endpoint := range []string{"/api/v1/evaluate", "/api/v1/deployments"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(body))
		if endpoint == "/api/v1/evaluate" {
			h.evaluate(rec, req)
			var result dto.EvaluateResponse
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.OK {
				t.Fatalf("follower evaluate: %d %.500s", rec.Code, rec.Body)
			}
		} else {
			h.createDeployment(rec, asDeploymentCaller(req))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("follower create: %d %.500s", rec.Code, rec.Body)
			}
		}
		if !strings.Contains(rec.Body.String(), `"node":"p800-a"`) || !strings.Contains(rec.Body.String(), `"env":"BKCL_RDMA_NICS"`) {
			t.Fatalf("%s missing leader refusal: %.800s", endpoint, rec.Body)
		}
	}

}

func kunlunRankInventory(rank int) *proto.NetInventory {
	inv := testManagement(fmt.Sprintf("192.0.2.%d", rank+10))
	inv.CrossHostDevices = map[string]bool{"/dev/xdrdrv": true}
	inv.Interfaces = append(inv.Interfaces, proto.NetInterface{Name: "rdma0", Addrs: []string{fmt.Sprintf("198.51.100.%d/24", rank+10)}})
	inv.RDMAPorts = []proto.RDMAPort{{Device: "mlx5_0", Port: 1, State: "ACTIVE", LinkLayer: "Ethernet", NetDev: "rdma0"}}
	return inv
}

func attachKunlunTestNetwork(t *testing.T, st *store.Store, nodes ...string) {
	t.Helper()
	svc := network.New(st, network.StoreCatalog{Store: st})
	net, err := svc.CreateNetwork(network.NetworkSpec{Name: "pcie-rdma", Roles: []string{netplan.RoleCompute}, Type: netplan.TypeHostRDMA})
	if err != nil {
		t.Fatal(err)
	}
	for _, uuid := range nodes {
		if _, err := svc.Attach(net.ID, network.AttachmentSpec{NodeUUID: uuid}); err != nil {
			t.Fatal(err)
		}
	}
}
