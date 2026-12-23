package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestEvaluateAnswersAnotherTenantWithoutTheFleet' ./internal/server/api/

func jsonKeys(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

// An automatic single-node evaluation answers a second tenant's caller with
// the node the scheduler picked by name and uuid (ADR 0136: tenants see
// node names), the candidates and eligible nodes the form shows, the card
// plan without its explanation, the image and the template's weight sources
// without where the model lies, and no diagnostics. The deploy form submits
// selected_node.uuid and plan.plan, which stay. The default tenant's callers get every key as before; a
// second tenant's member gets the same answer as its admin.
func TestEvaluateAnswersAnotherTenantWithoutTheFleet(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	modelID := automaticPlacementModel(t, st)
	if err := st.UpdateNodeStatus("auto-big", proto.NodeStatus{
		Sys: proto.SysInfo{Hostname: "gpu-host-17", Arch: "amd64", GPUVendor: "nvidia", Framework: "cuda", FrameworkVersion: "12.4"},
		GPUs: []proto.GPUInfo{
			{Index: 0, Name: "NVIDIA H100", Vendor: "nvidia", ArchID: "sm_90", ComputeCapability: "9.0", MemoryTotalBytes: 80 << 30, Healthy: true},
			{Index: 1, Name: "NVIDIA H100", Vendor: "nvidia", ArchID: "sm_90", ComputeCapability: "9.0", MemoryTotalBytes: 80 << 30, Healthy: true},
		},
	}); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"name":"tenant-eval","model_id":%d,"engine":"vllm","image":"example/vllm:test","placement_mode":"auto","quick_params":{}}`, modelID)
	evaluateAs := func(tenant uint, role string) map[string]json.RawMessage {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(body))
		r = r.WithContext(context.WithValue(r.Context(), identityKey{}, identity{claims: auth.Claims{UserID: 7, Username: "dora", Role: role, TenantID: tenant}}))
		rec := httptest.NewRecorder()
		h.evaluate(rec, r)
		var answer map[string]json.RawMessage
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &answer) != nil {
			t.Fatalf("tenant %d: evaluate = %d %s", tenant, rec.Code, rec.Body)
		}
		return answer
	}
	evaluate := func(tenant uint) map[string]json.RawMessage { return evaluateAs(tenant, auth.RoleAdmin) }
	keys := func(answer map[string]json.RawMessage, field string) string {
		t.Helper()
		if field == "" {
			raw, _ := json.Marshal(answer)
			return jsonKeys(t, raw)
		}
		return jsonKeys(t, answer[field])
	}
	const shared = "argv,breakdown,command,command_mode,defaults,effective_params,engine_decides_param_keys,engine_start_timeout_sec,entrypoint,env,env_layers,form_values,health_checkable,image,manual_command_draft,model_mount_path,ok,parallelism,plan,plan_scope,priority_scheduling,rank_commands,replicas,schema_version,selected_node,shm_bytes,start_timeout_sec,start_timeout_source,startup_estimate,template_deviated,warnings,yield_policy_eligible"
	platform := evaluate(1)
	for field, want := range map[string]string{
		"":              "acquisition," + shared + ",candidates,diagnostics,eligible_nodes",
		"selected_node": "name,reasons,uuid",
		"plan":          "explain,message,ok,plan",
	} {
		got := keys(platform, field)
		if field == "" {
			want = sortedKeyList(want)
		}
		if got != want {
			t.Errorf("the default tenant's %q keys = %s, want %s", field, got, want)
		}
	}
	if !strings.Contains(string(platform["selected_node"]), "gpu-host-17") {
		t.Errorf("the default tenant's selected_node = %s, want the node's name", platform["selected_node"])
	}
	second := evaluate(2)
	for field, want := range map[string]string{
		"":              sortedKeyList("acquisition," + shared + ",candidates,eligible_nodes"),
		"selected_node": "name,reasons,uuid",
		"plan":          "message,ok,plan",
		"acquisition":   "image,providers",
	} {
		if got := keys(second, field); got != want {
			t.Errorf("tenant 2's %q keys = %s, want %s", field, got, want)
		}
	}
	if got, want := string(second["selected_node"]), string(platform["selected_node"]); got != want {
		t.Errorf("tenant 2's selected_node = %s, want the default tenant's %s", got, want)
	}
	var plan struct {
		Plan struct {
			GPUs []int `json:"gpus"`
			TP   int   `json:"tp"`
		} `json:"plan"`
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(second["plan"], &plan); err != nil || !plan.OK || fmt.Sprint(plan.Plan.GPUs) != "[0]" || plan.Plan.TP != 1 {
		t.Errorf("tenant 2's plan = %s (%v), want ok with card [0] at tp 1", second["plan"], err)
	}
	raw, _ := json.Marshal(second)
	if member, _ := json.Marshal(evaluateAs(2, "user")); string(member) != string(raw) {
		t.Errorf("tenant 2's member got\n%s\nwant the admin's\n%s", member, raw)
	}
	for _, fleet := range []string{`"rank_address"`, `"docker_args"`, `"explain"`, `"diagnostics"`, `"present"`, `"targets"`} {
		if strings.Contains(string(raw), fleet) {
			t.Errorf("tenant 2's answer holds %s: %s", fleet, raw)
		}
	}
}

func sortedKeyList(list string) string {
	keys := strings.Split(list, ",")
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

// A multi-node draft answers a second tenant's caller with the preflight
// summary the deploy form requires before it submits (ok and each check's
// code and node names), and launch previews without the nodes' addresses:
// the default tenant's previews spell 10.0.0.1 and 10.0.0.2, a second
// tenant's write them as the platform variables.
func TestEvaluateAnswersAnotherTenantsMultiNodeDraftWithItsPreflight(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "evaluate_tenant_multi_node"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/preflight", Revision: "main", Name: "preflight", WeightBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	for i, uuid := range []string{"preflight-a", "preflight-b"} {
		launchConfigNode(t, st, uuid)
		if err := st.UpdateNodeStatus(uuid, nodeStatusTwoGPUs(uuid, i)); err != nil {
			t.Fatal(err)
		}
	}
	useDefaultImage(t, "vllm", "example/vllm:test")
	h := &apiHandlers{d: Deps{Store: st}}
	body := fmt.Sprintf(`{"model_id":%d,"engine":"vllm","nnodes":2,"node_uuids":["preflight-a","preflight-b"],"placement":{"tp":2}}`, model.ID)
	evaluateAs := func(tenant uint, role string) map[string]json.RawMessage {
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
	platform := evaluateAs(1, auth.RoleAdmin)
	if ranks := string(platform["rank_commands"]); !strings.Contains(ranks, `"10.0.0.1"`) || !strings.Contains(ranks, `"10.0.0.2"`) {
		t.Fatalf("the default tenant's ranks = %s, want both nodes' addresses", ranks)
	}
	const preflight = `{"ok":true,"checks":[{"id":"node_count","status":"pass","code":"PREFLIGHT_NODE_COUNT_OK","params":{"count":2},"message":"2 nodes selected"},` +
		`{"id":"node_list","status":"pass","code":"PREFLIGHT_NODE_LIST_OK","message":"every node is selected once"},` +
		`{"id":"port_range","status":"pass","code":"PREFLIGHT_PORT_OK","params":{"port":29500},"message":"port 29500 is in range"},` +
		`{"id":"node_online","status":"pass","code":"PREFLIGHT_NODE_ONLINE","params":{"node":"preflight-a"},"message":"node preflight-a is online"},` +
		`{"id":"node_online","status":"pass","code":"PREFLIGHT_NODE_ONLINE","params":{"node":"preflight-b"},"message":"node preflight-b is online"},` +
		`{"id":"shared_network","status":"pass","code":"PREFLIGHT_SHARED_NETWORK_OK"}]}`
	admin := evaluateAs(2, auth.RoleAdmin)
	if got := string(admin["preflight"]); got != preflight {
		t.Errorf("tenant 2's preflight =\n%s\nwant\n%s", got, preflight)
	}
	ranks := string(admin["rank_commands"])
	for _, hidden := range []string{"10.0.0.1", "10.0.0.2", `"rank_address"`, `"docker_args"`} {
		if strings.Contains(ranks, hidden) {
			t.Errorf("tenant 2's ranks hold %s: %s", hidden, ranks)
		}
	}
	for _, kept := range []string{`"node_name":"preflight-a"`, `"node_name":"preflight-b"`, `"--master-addr","${GPUWORKS_MASTER_ADDR}"`, `"VLLM_HOST_IP":"${GPUWORKS_NODE_ADDR}"`} {
		if !strings.Contains(ranks, kept) {
			t.Errorf("tenant 2's ranks lack %s: %s", kept, ranks)
		}
	}
	adminRaw, _ := json.Marshal(admin)
	if member, _ := json.Marshal(evaluateAs(2, "user")); string(member) != string(adminRaw) {
		t.Errorf("tenant 2's member got\n%s\nwant the admin's\n%s", member, adminRaw)
	}
}

func TestEvaluateRankNetworkDetailsArePlatformOnly(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "evaluate_tenant_rank_network"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/rank-network", Revision: "main", Name: "rank-network", WeightBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	for i, uuid := range []string{"rank-a", "rank-b"} {
		launchConfigNode(t, st, uuid)
		status := nodeStatusTwoGPUs(uuid, i)
		status.Network = kunlunRankInventory(i)
		if err := st.UpdateNodeStatus(uuid, status); err != nil {
			t.Fatal(err)
		}
	}
	attachKunlunTestNetwork(t, st, "rank-a", "rank-b")
	useDefaultImage(t, "vllm", "example/vllm:test")
	h := &apiHandlers{d: Deps{Store: st}}
	body := fmt.Sprintf(`{"model_id":%d,"engine":"vllm","nnodes":2,"node_uuids":["rank-a","rank-b"],"placement":{"tp":2}}`, model.ID)
	ranksFor := func(tenant uint, role string) []map[string]json.RawMessage {
		t.Helper()
		answer := evaluateAsCaller(t, h, body, tenant, role)
		var ranks []map[string]json.RawMessage
		if err := json.Unmarshal(answer["rank_commands"], &ranks); err != nil || len(ranks) != 2 || string(answer["ok"]) != "true" {
			t.Fatalf("tenant %d %s: expected two resolved ranks: %s (%v)", tenant, role, answer["rank_commands"], err)
		}
		return ranks
	}
	platform := ranksFor(uint(store.DefaultTenantID), auth.RoleAdmin)
	for i, rank := range platform {
		if string(rank["network_interface"]) != `"rdma0"` || string(rank["rdma_rails"]) != `["mlx5_0:1"]` || string(rank["gpu_indexes"]) != `[0]` {
			t.Fatalf("platform rank %d: interface=%s rails=%s GPUs=%s", i, rank["network_interface"], rank["rdma_rails"], rank["gpu_indexes"])
		}
	}
	for _, role := range []string{auth.RoleAdmin, "user"} {
		for i, rank := range ranksFor(2, role) {
			for _, key := range []string{"network_interface", "rdma_rails"} {
				if value, exists := rank[key]; exists {
					t.Errorf("tenant 2 %s rank %d exposes %s=%s", role, i, key, value)
				}
			}
			if string(rank["gpu_indexes"]) != string(platform[i]["gpu_indexes"]) {
				t.Errorf("tenant 2 %s rank %d GPUs=%s, want %s", role, i, rank["gpu_indexes"], platform[i]["gpu_indexes"])
			}
		}
	}
}
