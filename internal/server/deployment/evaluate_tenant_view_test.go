package deployment

import (
	"encoding/json"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestTenantEvaluateView' ./internal/server/deployment/

// A multi-node preview for a caller outside the default tenant keeps the
// nodes' names and uuids, the candidates, eligible nodes, card reasons and
// preflight checks with their codes, the template's weight sources, and
// each rank's launch. In a launch, its own node's address is written
// ${GPUWORKS_NODE_ADDR}, rank 0's ${GPUWORKS_MASTER_ADDR} (rank 0's own
// included) and any other peer's <address> (10.0.0.12 is no address of the answer and stays). It
// leaves out host paths, volumes, storages, docker arguments, sleep
// suggestions, the agents' evidence, the params that name addresses,
// networks, paths and storages at any depth, a detail or English text that
// spells one of them (and only that), the agent's probe output, the other
// node's network under COMPUTE_NETWORK_MISMATCH, a failed plan's own words,
// and the pool's dGPU probe beyond the backend facts the form gates its
// quota on.
func TestTenantEvaluateViewWritesAddressesAsVariables(t *testing.T) {
	resp := dto.EvaluateResponse{
		OK: true, Image: "example/vllm:test",
		Argv:         []string{"vllm", "serve", "--master-addr", "10.0.0.1", "--other", "10.0.0.12"},
		Env:          map[string]string{"VLLM_HOST_IP": "10.0.0.1", "MASTER": "10.0.0.1:29500"},
		DockerArgs:   []string{"-v", "/data/models/x:/model"},
		Mounts:       []dto.EvaluateMount{{Source: "/data/models/x", Volume: "models-nfs", Target: "/model", ReadOnly: true, Purpose: "model"}},
		SelectedNode: &dto.PlacementNode{UUID: "n-1", Name: "gpu-host-17", Reasons: []dto.ScheduleReason{{Code: "model_cached", Params: map[string]any{"storage": "models-nfs", "gpus": 1}, Message: "reads models-nfs", Score: 3}}},
		Eviction:     []dto.EvictionSuggestion{{InstanceUUID: "i-1", DeploymentID: 9, Deployment: "another-tenants", GPUIndexes: []int{0}}},
		Warnings: []messages.Warning{
			{Code: "NODE_SLOW", Params: map[string]any{"node": "gpu-host-17", "node_id": 3, "path": "/data/models/x", "gpus": 2}},
			{Code: "WAITS_FOR_CARDS", Params: map[string]any{"network_id": 4, "holders": []map[string]any{{"deployment": "mine", "node": "gpu-host-17", "address": "10.0.0.1"}}, "other_tenants": 1}},
		},
		PoolPartitionCapability: &proto.PartitionCapability{Backend: "hami", DisplayName: "HAMi", Vendor: "nvidia", Maturity: "stable", Status: "unavailable",
			Reason: "gpu-host-17 runs runc", ReasonCode: "PARTITION_RUNTIME_UNSUPPORTED", ReasonParams: &proto.PartitionReasonParams{Runtime: "runc", ProbeDetail: "probe on gpu-host-17 failed"},
			Compatibility: "partial", CompatibilityNotes: []string{"gpu-host-17"}, ProbeStatus: "failed"},
		Plan: scheduler.Result{OK: false, Message: scheduler.Reason{Code: "node_unreachable", Params: map[string]any{"node": "gpu-host-17", "address": "10.0.0.1"}, Message: "gpu-host-17 at 10.0.0.1 is unreachable"},
			Plan: &scheduler.Plan{GPUIndexes: []int{0, 1}, TP: 2, Reasons: []scheduler.Reason{{Code: "topology_nvlink", Params: map[string]any{"tp": 2}}}}},
		Candidates: []dto.PlacementCandidate{{NodeUUID: "n-1", NodeName: "gpu-host-17", OK: true,
			Reason: dto.ScheduleReason{Code: "node_full", Params: map[string]any{"node": "gpu-host-17", "storage": "models-nfs"}, Message: "gpu-host-17 cannot read models-nfs"}},
			{NodeUUID: "n-2", NodeName: "gpu-host-18", Reason: dto.ScheduleReason{Code: "plan_failed", Message: "resolve launch mounts: /srv/templates/x is not a directory"}},
			{NodeUUID: "n-3", NodeName: "gpu-host-19", Reason: dto.ScheduleReason{Code: "partition_unavailable",
				Params:  map[string]any{"node": "gpu-host-19", "backend": "HAMi", "reason_code": "PARTITION_PROBE_FAILED", "probe_detail": "ld.so: /opt/hami/libvgpu.so missing"},
				Message: "partition backend hami is unavailable: probe failed: ld.so: /opt/hami/libvgpu.so missing"}}},
		EligibleNodes: []dto.EligibleNode{{UUID: "n-1", Name: "gpu-host-17", Eligible: false,
			Reasons: []dto.ScheduleReason{{Code: "requirements_unmet", Params: map[string]any{"detail": "label pool=inference missing"}}}}},
		GPUCandidates: &dto.GPUCandidates{NodeUUID: "n-1", Items: []dto.GPUCandidate{{Index: 0, Available: false,
			Reason: &dto.ScheduleReason{Code: "gpu_busy", Params: map[string]any{"used_gib": 12}}}}},
		Preflight: &dto.PreflightSummary{OK: true, Checks: []dto.PreflightCheck{{ID: "node_pair", Status: "pass", Code: "PREFLIGHT_PAIR_REACHABLE",
			Params: map[string]any{"source": "gpu-host-17", "target": "gpu-host-18", "address": "10.0.0.2"}, Message: "gpu-host-17 reaches gpu-host-18 at 10.0.0.2", Evidence: "rtt 0.1ms to 10.0.0.2"},
			{ID: "shared_network", Status: "fail", Code: "COMPUTE_NETWORK_MISMATCH",
				Params:  map[string]any{"node": "gpu-host-18", "network": "ib-east", "other": "gpu-host-17", "expected": "ib-west"},
				Message: "node gpu-host-18 is on compute network ib-east, gpu-host-17 on ib-west"}}},
		Acquisition: &dto.AcquisitionResult{Providers: []dto.AcquisitionCandidate{{Key: "huggingface", Label: "Hugging Face", Recommended: true}},
			Present: []dto.AcquisitionCandidate{{Key: "storage", StorageID: 4, DisplayName: "models-nfs"}}, Image: dto.AcquisitionImage{Image: "example/vllm:test"}},
		Errors: []dto.FieldError{{Field: "extra_args", Code: "FIELD_INVALID", Params: map[string]any{"detail": "--port must be a number"}},
			{Field: "", Code: "FIELD_INVALID", Params: map[string]any{"detail": "cannot dial 10.0.0.2:29500"}}},
		RankCommands: []dto.EvaluateRankCommand{
			{NodeUUID: "n-1", NodeName: "gpu-host-17", RankAddress: "10.0.0.1", NodeRank: 0, Role: "leader", Argv: []string{"--host", "10.0.0.1", "--peer", "10.0.0.2"}, Env: map[string]string{"VLLM_HOST_IP": "10.0.0.1"}, DockerArgs: []string{"--device", "/dev/nvidia0"}},
			{NodeUUID: "n-2", NodeName: "gpu-host-18", RankAddress: "10.0.0.2", NodeRank: 1, Role: "worker", Argv: []string{"--master-addr", "10.0.0.1", "--host", "10.0.0.2"}, Env: map[string]string{"VLLM_HOST_IP": "10.0.0.2"}},
		},
	}
	tenantEvaluateView(&resp)
	raw, err := json.Marshal(struct {
		Argv         []string                   `json:"argv"`
		Env          map[string]string          `json:"env"`
		DockerArgs   []string                   `json:"docker_args"`
		Mounts       []dto.EvaluateMount        `json:"mounts"`
		SelectedNode *dto.PlacementNode         `json:"selected_node"`
		Eviction     []dto.EvictionSuggestion   `json:"eviction"`
		Warnings     []messages.Warning         `json:"warnings"`
		Plan         any                        `json:"plan"`
		RankCommands []dto.EvaluateRankCommand  `json:"rank_commands"`
		Capability   *proto.PartitionCapability `json:"pool_partition_capability"`
		Candidates   []dto.PlacementCandidate   `json:"candidates"`
		Eligible     []dto.EligibleNode         `json:"eligible_nodes"`
		Cards        *dto.GPUCandidates         `json:"gpu_candidates"`
		Preflight    *dto.PreflightSummary      `json:"preflight"`
		Acquisition  *dto.AcquisitionResult     `json:"acquisition"`
		Errors       []dto.FieldError           `json:"errors"`
	}{resp.Argv, resp.Env, resp.DockerArgs, resp.Mounts, resp.SelectedNode, resp.Eviction, resp.Warnings, resp.Plan, resp.RankCommands, resp.PoolPartitionCapability,
		resp.Candidates, resp.EligibleNodes, resp.GPUCandidates, resp.Preflight, resp.Acquisition, resp.Errors})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"argv":["vllm","serve","--master-addr","${GPUWORKS_MASTER_ADDR}","--other","10.0.0.12"]` +
		`,"env":{"MASTER":"${GPUWORKS_MASTER_ADDR}:29500","VLLM_HOST_IP":"${GPUWORKS_MASTER_ADDR}"}` +
		`,"docker_args":null` +
		`,"mounts":[{"target":"/model","read_only":true,"purpose":"model"}]` +
		`,"selected_node":{"uuid":"n-1","name":"gpu-host-17","reasons":[{"code":"model_cached","params":{"gpus":1},"score":3}]}` +
		`,"eviction":null` +
		`,"warnings":[{"code":"NODE_SLOW","params":{"gpus":2,"node":"gpu-host-17","node_id":3}},{"code":"WAITS_FOR_CARDS","params":{"holders":[{"deployment":"mine","node":"gpu-host-17"}],"other_tenants":1}}]` +
		`,"plan":{"plan":{"gpus":[0,1],"tp":2,"per_gpu_bytes":0,"score":0,"reasons":[{"code":"topology_nvlink","params":{"tp":2}}]},"ok":false,"message":{"code":"node_unreachable","params":{"node":"gpu-host-17"}}}` +
		`,"rank_commands":[{"node_uuid":"n-1","node_name":"gpu-host-17","node_rank":0,"role":"leader","headless":false,"image":"","argv":["--host","${GPUWORKS_MASTER_ADDR}","--peer","\u003caddress\u003e"]` +
		`,"env":{"VLLM_HOST_IP":"${GPUWORKS_MASTER_ADDR}"}},{"node_uuid":"n-2","node_name":"gpu-host-18","node_rank":1,"role":"worker","headless":false,"image":"","argv":["--master-addr","${GPUWORKS_MASTER_ADDR}","--host","${GPUWORKS_NODE_ADDR}"]` +
		`,"env":{"VLLM_HOST_IP":"${GPUWORKS_NODE_ADDR}"}}]` +
		`,"pool_partition_capability":{"backend":"hami","display_name":"HAMi","vendor":"nvidia","maturity":"stable","status":"unavailable","reason_code":"PARTITION_RUNTIME_UNSUPPORTED"}` +
		`,"candidates":[{"node_uuid":"n-1","node_name":"gpu-host-17","ok":true,"reason":{"code":"node_full","params":{"node":"gpu-host-17"}}},{"node_uuid":"n-2","node_name":"gpu-host-18","ok":false,"reason":{"code":"plan_failed","message":"the platform refused the request; its reason is not shown to this account"}},{"node_uuid":"n-3","node_name":"gpu-host-19","ok":false,"reason":{"code":"partition_unavailable","params":{"backend":"HAMi","node":"gpu-host-19","reason_code":"PARTITION_PROBE_FAILED"}}}]` +
		`,"eligible_nodes":[{"selectable":false,"uuid":"n-1","name":"gpu-host-17","eligible":false,"reasons":[{"code":"requirements_unmet","params":{"detail":"label pool=inference missing"}}]}]` +
		`,"gpu_candidates":{"node_uuid":"n-1","items":[{"index":0,"available":false,"reason":{"code":"gpu_busy","params":{"used_gib":12}}}]}` +
		`,"preflight":{"ok":true,"checks":[{"id":"node_pair","status":"pass","code":"PREFLIGHT_PAIR_REACHABLE","params":{"source":"gpu-host-17","target":"gpu-host-18"}},{"id":"shared_network","status":"fail","code":"COMPUTE_NETWORK_MISMATCH","params":{"node":"gpu-host-18","other":"gpu-host-17"}}]}` +
		`,"acquisition":{"providers":[{"key":"huggingface","label":"Hugging Face","reason":"","recommended":true}],"image":{"image":"example/vllm:test"}}` +
		`,"errors":[{"field":"extra_args","code":"FIELD_INVALID","params":{"detail":"--port must be a number"}},{"field":"","code":"FIELD_INVALID"}]}`
	if string(raw) != want {
		t.Errorf("tenant view =\n%s\nwant\n%s", raw, want)
	}
}

// A PD preview's units keep their node names and lose their addresses and
// host paths the same way, followers included: a follower's leader is its
// unit's first node, ${GPUWORKS_MASTER_ADDR}. A reason's text that spells
// only the node's name stays.
func TestTenantEvaluateViewStripsPDUnits(t *testing.T) {
	resp := dto.EvaluateResponse{PD: &dto.EvaluatePD{Mode: "pd", Roles: []dto.EvaluatePDRole{{Role: "prefill", TP: 1, Units: []dto.EvaluatePDUnit{{
		NodeUUID: "n-1", NodeName: "gpu-host-17", Address: "10.0.0.1", GPUs: []int{0}, Fits: true,
		Argv: []string{"--host", "10.0.0.1"}, DockerArgs: []string{"-v", "/data:/data"},
		Reason:    scheduler.Reason{Code: "node_full", Params: map[string]any{"node": "gpu-host-17"}, Message: "gpu-host-17 is full"},
		Followers: []dto.EvaluatePDUnit{{NodeUUID: "n-2", NodeName: "gpu-host-18", Address: "10.0.0.2", Argv: []string{"--master", "10.0.0.1"}}},
	}}}}}}
	tenantEvaluateView(&resp)
	raw, _ := json.Marshal(resp.PD.Roles[0].Units)
	const want = `[{"node_uuid":"n-1","node_name":"gpu-host-17","gpus":[0],"fits":true,"reason":{"code":"node_full","params":{"node":"gpu-host-17"},"message":"gpu-host-17 is full"},"argv":["--host","${GPUWORKS_NODE_ADDR}"],` +
		`"followers":[{"node_uuid":"n-2","node_name":"gpu-host-18","fits":false,"argv":["--master","${GPUWORKS_MASTER_ADDR}"]}]}]`
	if string(raw) != want {
		t.Errorf("PD units =\n%s\nwant\n%s", raw, want)
	}
}
