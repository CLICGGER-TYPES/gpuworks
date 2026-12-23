package api

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/manifest"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestAscendNativeKVOffloadIsRejectedBeforeDeployment(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "ascend_native_kv_gate"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "Qwen/Qwen3-0.6B", Revision: "main", Name: "qwen", WeightBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	h := evaluateFieldErrorFixture(t, st)
	if err := st.UpdateNodeStatus("field-errors-node", proto.NodeStatus{
		Sys:  proto.SysInfo{Hostname: "field-errors-node", Arch: "arm64", GPUVendor: "ascend", Framework: "cann", FrameworkVersion: "9.1"},
		GPUs: []proto.GPUInfo{{Index: 0, Name: "Ascend 910B4", Vendor: "ascend", ArchID: "910B4", MemoryTotalBytes: 32 << 30, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, quick := range []string{`{"kv_offloading_size":2}`, `{"kv_disk_offload":true,"shared_kv_dir":"/kv-cache"}`, `{"kv_offloading_size":2,"kv_disk_offload":true,"shared_kv_dir":"/kv-cache","kv_offload_read_threads":4,"kv_offload_write_threads":4,"kv_disk_limit_gib":10}`} {
		code := "KV_OFFLOAD_BACKEND_UNSUPPORTED_ON_TARGET"
		if quick == `{"kv_disk_offload":true,"shared_kv_dir":"/kv-cache"}` {
			code = "FIELD_INVALID"
		}
		body := fmt.Sprintf(`{"name":"ascend-kv","model_id":%d,"node_uuid":"field-errors-node","engine":"vllm","image":"gpuworks/gpuworks-runner:cann9.1-910b-vllm0.26.0rc1-r2","quick_params":%s}`, model.ID, quick)
		status, raw := evaluateForFieldErrors(t, h, body)
		if status != http.StatusOK || string(raw["ok"]) != "false" {
			t.Fatalf("evaluate status=%d result=%v", status, raw)
		}
		found := false
		for _, e := range fieldErrorsOf(t, raw) {
			if e.Code == code {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing compatibility error: %s", raw["errors"])
		}
		rec := httptest.NewRecorder()
		h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
		createCode := code
		if code == "FIELD_INVALID" {
			createCode = "BAD_REQUEST"
		}
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), createCode) {
			t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
}

// A catalog fixture exercises the opt-in without claiming support for any
// published runner. A user image cannot grant itself this capability.
func TestAscendNativeKVOffloadNeedsACatalogMemoryDeclaration(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "ascend_kv_catalog"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/fixture", Name: "fixture", WeightBytes: 1 << 30, Arch: "qwen3"})
	if err != nil {
		t.Fatal(err)
	}
	h := evaluateFieldErrorFixture(t, st)
	if err := st.UpdateNodeStatus("field-errors-node", proto.NodeStatus{
		Sys:  proto.SysInfo{Hostname: "field-errors-node", Arch: "arm64", GPUVendor: "ascend", Framework: "cann", FrameworkVersion: "9.1"},
		GPUs: []proto.GPUInfo{{Index: 0, Name: "Ascend 910B4", Vendor: "ascend", ArchID: "910B4", MemoryTotalBytes: 64 << 30, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, source, tier string
		allow              bool
	}{
		{"undeclared", "official", "", false},
		{"unsupported", "official", "unsupported", false},
		{"custom", "custom", "supported", false},
		{"verified", "official", "supported", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := "registry.example/" + tc.name + ":test"
			if tc.source == "official" {
				version := manifest.ManifestVersion{ImageRef: ref, Arch: "arm64"}
				if tc.tier != "" {
					version.KVOffload = &manifest.KVOffload{MemoryTier: tc.tier}
				}
				catalog, err := json.Marshal(manifest.Manifest{SchemaVersion: manifest.RunnerSchema, CatalogVersion: tc.name, Series: []manifest.ManifestSeries{{
					Name: "vLLM CANN", Engine: "vllm", Framework: "cann", Purpose: "inference", Versions: []manifest.ManifestVersion{version},
				}}})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := imagecatalog.ImportManifest(st.ImageCatalogRepo(), catalog); err != nil {
					t.Fatal(err)
				}
			} else if _, err := st.UpsertImage(&store.Image{
				ImageRef: ref, Framework: "cann", Engine: "vllm", Enabled: true,
				Source: tc.source, KVMemoryTier: tc.tier,
			}); err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf(`{"name":"ascend-%s","model_id":%d,"node_uuid":"field-errors-node","engine":"vllm","image":%q,"quick_params":{"kv_offloading_size":8,"max_model_len":2048}}`, tc.name, model.ID, ref)
			status, raw := evaluateForFieldErrors(t, h, body)
			if status != http.StatusOK || string(raw["ok"]) != fmt.Sprint(tc.allow) {
				t.Fatalf("evaluate status=%d ok=%s errors=%s", status, raw["ok"], raw["errors"])
			}
			rec := httptest.NewRecorder()
			h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
			if tc.allow {
				if !strings.Contains(string(raw["argv"]), `"--kv-offloading-size","8"`) || rec.Code != http.StatusCreated {
					t.Fatalf("preview=%s create status=%d body=%s", raw["argv"], rec.Code, rec.Body.String())
				}
			} else {
				code, field := "KV_OFFLOAD_BACKEND_UNSUPPORTED_ON_TARGET", ""
				params := map[string]any{"backend": "native", "vendor": "Ascend"}
				if tc.tier == "unsupported" {
					code, field = "KV_OFFLOAD_TIER_UNSUPPORTED_BY_IMAGE", "kv_offloading_size"
					params = map[string]any{"image": ref, "tier": "memory", "key": field}
				}
				errs := fieldErrorsOf(t, raw)
				createCode, createParams := refusalOf(t, rec)
				if len(errs) != 1 || errs[0].Code != code || errs[0].Field != field || !maps.Equal(errs[0].Params, params) ||
					rec.Code != http.StatusBadRequest || createCode != code || !maps.Equal(createParams, params) {
					t.Fatalf("evaluate=%s create status=%d body=%s", raw["errors"], rec.Code, rec.Body.String())
				}
			}
			checkKVMemoryProfile(t, h, ref, tc.allow)
		})
	}
}

func checkKVMemoryProfile(t *testing.T, h *apiHandlers, image string, allow bool) {
	t.Helper()
	for _, pd := range []bool{false, true} {
		rec := httptest.NewRecorder()
		path := fmt.Sprintf("/api/v1/engines?target_vendor=ascend&image=%s&pd=%t", url.QueryEscape(image), pd)
		h.engines(rec, asDeploymentCaller(httptest.NewRequest(http.MethodGet, path, nil)))
		var list struct {
			Items []deploy.Profile `json:"items"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &list) != nil {
			t.Fatalf("engines status=%d", rec.Code)
		}
		idx := slices.IndexFunc(list.Items, func(p deploy.Profile) bool { return p.Name == "vllm" })
		if idx < 0 {
			t.Fatal("missing vllm profile")
		}
		p := list.Items[idx]
		for _, key := range []string{"kv_offloading_size", "kv_disk_offload", "shared_kv_dir", "kv_offload_backend"} {
			want := allow && !pd && key == "kv_offloading_size"
			spec := slices.ContainsFunc(p.ParamDefinitions, func(d deploy.ParamDefinition) bool { return d.Key == key })
			_, inDict := p.ParamDict[key]
			if spec != want || slices.Contains(p.QuickFormKeys, key) != want || (!want && inDict) || len(p.KVBackends) != 0 {
				t.Errorf("pd=%v want %s published=%v, got specs=%v form=%v dict=%v backends=%v", pd, key, want, spec, slices.Contains(p.QuickFormKeys, key), inDict, p.KVBackends)
			}
		}
	}
}
