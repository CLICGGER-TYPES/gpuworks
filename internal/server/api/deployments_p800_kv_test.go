package api

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestP800R1NativeKVOffloadAdmission(t *testing.T) {
	const (
		image    = "gpuworks/gpuworks-runner:xre5.0.21.46-vllm0.25.1-r1"
		mirror   = "quay.io/" + image
		digest   = "sha256:33d94768ff9a895bdc8874cae09940aede1b0e88218e52ed52231b8f86a91beb"
		privDig  = "registry.zstack.ai/gpuworks/gpuworks-runner@" + digest
		node     = "p800-kv-node"
		code     = "KV_OFFLOAD_TIER_UNSUPPORTED_BY_IMAGE"
		weights  = "Qwen/Qwen3-0.6B"
		unknownD = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	)
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	if _, err := imagecatalog.SyncSeed(rig.st.ImageCatalogRepo()); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.st.RegisterNode(node, store.HashToken("token"), node); err != nil {
		t.Fatal(err)
	}
	if err := rig.st.UpdateNodeStatus(node, proto.NodeStatus{
		Sys:     proto.SysInfo{Hostname: node, OS: "linux", Arch: "amd64", Kernel: "6.8.0-147-generic", RuntimeDriver: "docker", GPUVendor: "kunlunxin", Framework: "xre", FrameworkVersion: "5.0.21.46"},
		Network: testManagement("192.0.2.11"),
		GPUs:    []proto.GPUInfo{{Index: 0, Name: "P800 PCIe", Vendor: "kunlunxin", ArchID: "kl3", MemoryTotalBytes: 96 << 30, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	model, err := rig.st.UpsertModel(&store.Model{Source: "huggingface", SourceID: weights, Revision: "main", Name: "Qwen3-0.6B", WeightBytes: 1519182438})
	if err != nil {
		t.Fatal(err)
	}
	if err := rig.st.ReconcileInferenceCatalog([]store.InferenceModel{{
		ModelID: weights, Source: "upstream", Specs: []store.InferenceSpecRow{{
			Name: "p800-native-kv", Engine: "vllm", Scenario: "balanced", Image: image, Quantization: "fp16", WeightBytes: model.WeightBytes,
			GPUs: `{"vendor":"kunlunxin"}`, Args: `["--kv-offloading-size","2"]`,
			WeightSources: `[{"provider":"huggingface","repo_id":"Qwen/Qwen3-0.6B","revision":"main"}]`,
		}},
	}}); err != nil {
		t.Fatal(err)
	}
	template, err := rig.st.InferenceModelByModelID(weights)
	if err != nil {
		t.Fatal(err)
	}
	// A custom alias may carry the official content's digest pin without
	// inheriting its declarations. General resolution reaches the custom row
	// first; the official digest must still refuse both native tiers.
	aliasPin := "mirror.example/team/xre@" + digest
	if _, err := rig.st.UpsertImage(&store.Image{
		ImageRef: "mirror.example/team/xre:r1", Source: "custom", Engine: "vllm", Framework: "xre", Enabled: true, AutoSelect: "manual",
		RegistrySources: fmt.Sprintf(`[%q]`, aliasPin),
	}); err != nil {
		t.Fatal(err)
	}
	if alias, err := rig.st.ResolveImageRef(aliasPin); err != nil || alias.Source != "custom" {
		t.Fatalf("alias resolution = %+v, %v; the regression needs the custom row first", alias, err)
	}
	request := func(name, fields string) string {
		return fmt.Sprintf(`{"name":%q,"served_name":%q,"model_id":%d,"engine":"vllm","target_vendor":"kunlunxin",%s}`, name, name, model.ID, fields)
	}
	const rawDisk = `--kv-transfer-config '{"kv_connector":"OffloadingConnector","kv_role":"kv_both","kv_connector_extra_config":{"spec_name":"TieringOffloadingSpec","cpu_bytes_to_use":0,"secondary_tiers":[{"type":"fs","root_dir":"/kv-cache"}]}}'`
	const otherConnector = `--kv-transfer-config '{"kv_connector":"LMCacheConnectorV1","kv_role":"kv_both"}'`
	for _, tc := range []struct {
		name, fields, rejectedImage, tier, key string
	}{
		{"pinned-memory", fmt.Sprintf(`"node_uuid":%q,"image":%q,"quick_params":{"kv_offloading_size":2}`, node, image), image, "memory", "kv_offloading_size"},
		{"automatic-mirror-memory", fmt.Sprintf(`"placement_mode":"auto","image":%q,"quick_params":{"kv_offloading_size":2}`, mirror), mirror, "memory", "kv_offloading_size"},
		{"private-digest-memory", fmt.Sprintf(`"node_uuid":%q,"image":%q,"quick_params":{"kv_offloading_size":2}`, node, privDig), privDig, "memory", "kv_offloading_size"},
		{"pinned-default-image", fmt.Sprintf(`"node_uuid":%q,"quick_params":{"kv_offloading_size":2}`, node), image, "memory", "kv_offloading_size"},
		{"pinned-disk-and-memory", fmt.Sprintf(`"node_uuid":%q,"image":%q,"quick_params":{"kv_disk_offload":true,"kv_offloading_size":2,"shared_kv_dir":"/kv-cache","kv_disk_limit_gib":10}`, node, image), image, "memory", "kv_offloading_size"},
		{"raw-disk-connector", fmt.Sprintf(`"node_uuid":%q,"image":%q,"extra_args":%q`, node, image, rawDisk), image, "disk", "kv_disk_offload"},
		{"private-digest-raw-disk-connector", fmt.Sprintf(`"node_uuid":%q,"image":%q,"extra_args":%q`, node, privDig, rawDisk), privDig, "disk", "kv_disk_offload"},
		{"custom-alias-digest-memory", fmt.Sprintf(`"node_uuid":%q,"image":%q,"quick_params":{"kv_offloading_size":2}`, node, aliasPin), aliasPin, "memory", "kv_offloading_size"},
		{"custom-alias-digest-raw-disk-connector", fmt.Sprintf(`"node_uuid":%q,"image":%q,"extra_args":%q`, node, aliasPin, rawDisk), aliasPin, "disk", "kv_disk_offload"},
		{"template-memory", fmt.Sprintf(`"node_uuid":%q,"template_id":%d,"template_spec_name":"p800-native-kv"`, node, template.ID), image, "memory", "kv_offloading_size"},
		{"other-connector-keeps-vendor-refusal", fmt.Sprintf(`"node_uuid":%q,"image":%q,"extra_args":%q`, node, image, otherConnector), "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := request(tc.name, tc.fields)
			want := dto.FieldError{Code: code, Field: tc.key, Params: map[string]any{"key": tc.key, "tier": tc.tier, "image": tc.rejectedImage}}
			if tc.tier == "" {
				want = dto.FieldError{Code: "ACCELERATOR_FEATURE_UNSUPPORTED", Params: map[string]any{"feature": "prefill_decode_disaggregation", "vendor": "Kunlunxin"}}
			}
			preview := rig.do(rig.session, http.MethodPost, "/api/v1/evaluate", body)
			var result dto.EvaluateResponse
			if err := json.Unmarshal(preview.Body.Bytes(), &result); err != nil || preview.Code != http.StatusOK || result.OK {
				t.Fatalf("evaluate = %d %s (%v)", preview.Code, preview.Body, err)
			}
			if !slices.ContainsFunc(result.Errors, func(e dto.FieldError) bool {
				return e.Code == want.Code && e.Field == want.Field && maps.Equal(e.Params, want.Params)
			}) {
				t.Fatalf("evaluate errors = %+v, want %+v", result.Errors, want)
			}
			created := rig.do(rig.session, http.MethodPost, "/api/v1/deployments", body)
			var refusal struct {
				Code   string         `json:"code"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal(created.Body.Bytes(), &refusal); err != nil || created.Code != http.StatusBadRequest || refusal.Code != want.Code || !maps.Equal(refusal.Params, want.Params) {
				t.Fatalf("create = %d %s (%v)", created.Code, created.Body, err)
			}
			tenant := rig.st.InTenant(store.DefaultTenantID)
			if rows, err := tenant.ListDeployments(); err != nil || len(rows) != 0 {
				t.Fatalf("rejected requests left %d deployments (%v)", len(rows), err)
			}
			if rows, err := tenant.ListInstances(); err != nil || len(rows) != 0 {
				t.Fatalf("rejected requests left %d instances (%v)", len(rows), err)
			}
		})
	}

	for _, tc := range []struct{ name, image, fields, command string }{
		{"offload-disabled", image, `"quick_params":{"kv_disk_offload":false}`, ""},
		{"other-image", "example/kunlun:vllm", `"quick_params":{"kv_offloading_size":2}`, "--kv-offloading-size"},
		{"unknown-digest", "registry.zstack.ai/gpuworks/gpuworks-runner@" + unknownD, `"quick_params":{"kv_offloading_size":2}`, "--kv-offloading-size"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := request(tc.name, fmt.Sprintf(`"node_uuid":%q,"image":%q,%s`, node, tc.image, tc.fields))
			preview := rig.do(rig.session, http.MethodPost, "/api/v1/evaluate", body)
			var result dto.EvaluateResponse
			if err := json.Unmarshal(preview.Body.Bytes(), &result); err != nil || preview.Code != http.StatusOK || !result.OK {
				t.Fatalf("evaluate = %d %s (%v)", preview.Code, preview.Body, err)
			}
			argv := strings.Join(result.Argv, " ")
			if tc.command != "" && !strings.Contains(argv, tc.command) || tc.command == "" && strings.Contains(argv, "--kv-offloading-size") {
				t.Fatalf("evaluate argv = %q, want KV command %q", argv, tc.command)
			}
			created := rig.do(rig.session, http.MethodPost, "/api/v1/deployments", body)
			var deployment dto.Deployment
			if err := json.Unmarshal(created.Body.Bytes(), &deployment); err != nil || created.Code != http.StatusCreated || deployment.Image != tc.image {
				t.Fatalf("create = %d %s (%v)", created.Code, created.Body, err)
			}
		})
	}
}
