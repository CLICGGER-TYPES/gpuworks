package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/seed"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func templateSupportFixture() store.InferenceModel {
	model := flatAPIFixture("acme/hardware-support", "nv-general")
	base := model.Specs[0]
	spec := func(name, engine, quant, gpus string) store.InferenceSpecRow {
		row := base
		row.Name = name
		row.Engine = engine
		row.Quantization = quant
		row.GPUs = gpus
		return row
	}
	model.Specs = []store.InferenceSpecRow{
		spec("nv-general", "vllm", "bf16", `{"vendor":"nvidia","cc":">=8.0"}`),
		spec("nv-specific", "sglang", "bf16", `{"vendor":"nvidia","name":"H100","cc":"9.0"}`),
		spec("nv-denied", "vllm", "fp8", `{"vendor":"nvidia","name":"H100","cc":"9.0"}`),
		spec("ascend", "vllm", "bf16", `{"vendor":"ascend","name":"910B4"}`),
		spec("amd", "vllm", "bf16", `{"vendor":"amd","name":"8060S","arch_id":"gfx1151"}`),
	}
	model.Unsupported = `[{"gpus":{"vendor":"nvidia","name":"H100"},"quantization":"fp8","reason":"known fp8 failure"}]`
	return model
}

func TestTemplateHardwareFilterWirePreservesUnsupportedAndSpecificity(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.ReconcileInferenceCatalog([]store.InferenceModel{templateSupportFixture()}); err != nil {
		t.Fatal(err)
	}
	h := &apiHandlers{d: Deps{Store: st}}
	tests := []struct {
		name, vendor, gpu, cc, arch string
		want                        []string
	}{
		{"nvidia", "nvidia", "NVIDIA H100", "9.0", "", []string{"nv-specific", "nv-general"}},
		{"nvidia below cc", "nvidia", "NVIDIA H100", "7.0", "", nil},
		{"huawei", "ascend", "Huawei Ascend 910B4", "", "", []string{"ascend"}},
		{"huawei wrong family", "ascend", "Huawei Ascend 910C", "", "", nil},
		{"amd", "amd", "AMD Radeon 8060S", "", "gfx1151", []string{"amd"}},
		{"amd wrong arch", "amd", "AMD Radeon 8060S", "", "gfx1150", nil},
		{"amd missing arch", "amd", "AMD Radeon 8060S", "", "", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q := url.Values{"vendor": {tc.vendor}, "gpu": {tc.gpu}}
			if tc.cc != "" {
				q.Set("cc", tc.cc)
			}
			if tc.arch != "" {
				q.Set("arch_id", tc.arch)
			}
			rec := httptest.NewRecorder()
			h.listInferenceTemplates(rec, httptest.NewRequest(http.MethodGet, "/api/v1/inference-templates?"+q.Encode(), nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
			}
			var wire struct {
				Items []struct {
					Specs []struct {
						Name string `json:"name"`
					} `json:"specs"`
				} `json:"items"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, m := range wire.Items {
				for _, s := range m.Specs {
					names = append(names, s.Name)
				}
			}
			if !reflect.DeepEqual(names, tc.want) {
				t.Fatalf("specs=%v want=%v", names, tc.want)
			}
		})
	}
}

func TestTemplateDetectedSupportWireUsesServerRules(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.ReconcileInferenceCatalog([]store.InferenceModel{templateSupportFixture()}); err != nil {
		t.Fatal(err)
	}
	node, err := st.RegisterNode("support-node", store.HashToken("token"), "support-node")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Create(&store.GPU{NodeID: node.ID, Index: 0, UUID: "support-h100", Vendor: "nvidia", Name: "NVIDIA H100", ComputeCapability: "9.0"}).Error; err != nil {
		t.Fatal(err)
	}
	h := &apiHandlers{d: Deps{Store: st}}
	route := chi.NewRouteContext()
	route.URLParams.Add("*", "acme/hardware-support")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/inference-templates/model/acme/hardware-support", nil).WithContext(context.WithValue(context.Background(), chi.RouteCtxKey, route))
	rec := httptest.NewRecorder()
	h.getInferenceTemplate(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
		t.Fatal(err)
	}
	var support dto.InferenceDetectedSupport
	if err := json.Unmarshal(wire["detected_support"], &support); err != nil {
		t.Fatal(err)
	}
	if support.PreferredEngine != "sglang" || len(support.Warnings) != 1 || support.Warnings[0].Reason != "known fp8 failure" || !support.Warnings[0].AlternativeAvailable {
		t.Fatalf("support=%+v", support)
	}
	var keys map[string]json.RawMessage
	_ = json.Unmarshal(wire["detected_support"], &keys)
	if len(keys) != 2 || keys["preferred_engine"] == nil || keys["warnings"] == nil {
		t.Fatalf("support wire=%s", wire["detected_support"])
	}
	var warnings []map[string]json.RawMessage
	_ = json.Unmarshal(keys["warnings"], &warnings)
	if len(warnings[0]) != 3 || warnings[0]["alternative_available"] == nil {
		t.Fatalf("warning wire=%s", keys["warnings"])
	}
	if wire["unsupported"] == nil {
		t.Fatal("raw unsupported catalog facts must remain available")
	}
	data, err := json.Marshal(support)
	if err != nil {
		t.Fatal(err)
	}
	var roundtrip dto.InferenceDetectedSupport
	if err := json.Unmarshal(data, &roundtrip); err != nil || !reflect.DeepEqual(roundtrip, support) {
		t.Fatal("support roundtrip changed")
	}
}

func TestTemplateRecommendationScopeWire(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.ReconcileInferenceCatalog([]store.InferenceModel{templateSupportFixture()}); err != nil {
		t.Fatal(err)
	}
	add := func(uuid, state string, gpus ...store.GPU) {
		t.Helper()
		node, err := st.RegisterNode(uuid, store.HashToken(uuid), uuid)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.DB().Model(node).Update("state", state).Error; err != nil {
			t.Fatal(err)
		}
		for i, gpu := range gpus {
			gpu.NodeID = node.ID
			gpu.Index = i
			gpu.UUID = uuid + string(rune('a'+i))
			if err := st.DB().Create(&gpu).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	add("wrong-arch", "online", store.GPU{Vendor: "amd", Name: "Radeon 8060S", ArchID: "gfx942"})
	add("other-node", "online", store.GPU{Vendor: "amd", Name: "Radeon 8060S", ArchID: "gfx1151"})
	add("mixed-node", "online", store.GPU{Vendor: "nvidia", Name: "H100", ComputeCapability: "9.0"}, store.GPU{Vendor: "amd", Name: "Radeon 8060S", ArchID: "gfx1151"})
	add("offline-node", "offline", store.GPU{Vendor: "amd", Name: "Radeon 8060S", ArchID: "gfx1151"})
	h := &apiHandlers{d: Deps{Store: st}}
	// The node scope takes nodes.read as well, which a default-tenant
	// member has.
	member := auth.Claims{UserID: 2, Username: "member", Role: "user", TenantID: uint(store.DefaultTenantID)}
	request := func(query string) (int, []byte) {
		rec := httptest.NewRecorder()
		h.listInferenceTemplateIndex(rec, as(httptest.NewRequest(http.MethodGet, "/api/v1/inference-templates/index"+query, nil), member))
		return rec.Code, rec.Body.Bytes()
	}
	for _, tc := range []struct {
		node string
		want bool
	}{{"wrong-arch", false}, {"mixed-node", true}, {"offline-node", false}, {"", true}} {
		t.Run(tc.node, func(t *testing.T) {
			q := url.Values{"compatibility": {"detected"}, "vendor": {"amd"}}
			if tc.node != "" {
				q.Set("node_uuid", tc.node)
			}
			status, body := request("?" + q.Encode())
			if status != 200 {
				t.Fatalf("status=%d body=%s", status, body)
			}
			var answer struct {
				Items []struct {
					Profiles []struct {
						Name       string `json:"name"`
						Compatible *bool  `json:"detected_compatible"`
					} `json:"profiles"`
				} `json:"items"`
			}
			if err := json.Unmarshal(body, &answer); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, m := range answer.Items {
				for _, p := range m.Profiles {
					if p.Name == "amd" {
						found = true
						if p.Compatible == nil || *p.Compatible != tc.want {
							t.Fatalf("scope %s compatibility=%v body=%s", tc.node, p.Compatible, body)
						}
					}
				}
			}
			if !found {
				t.Fatal("AMD profile omitted")
			}
		})
	}
	for _, query := range []string{"?compatibility=detected&vendor=unknown", "?compatibility=detected", "?compatibility=bogus&vendor=amd"} {
		status, _ := request(query)
		if status != http.StatusBadRequest {
			t.Fatalf("query=%s status=%d", query, status)
		}
	}
	if status, _ := request("?compatibility=detected&vendor=amd&node_uuid=missing"); status != http.StatusNotFound {
		t.Fatalf("missing node status=%d", status)
	}
	status, raw := request("")
	if status != 200 {
		t.Fatalf("raw index status=%d", status)
	}
	var unscoped map[string]json.RawMessage
	_ = json.Unmarshal(raw, &unscoped)
	if unscoped["hardware"] != nil || strings.Contains(string(raw), "detected_compatible") {
		t.Fatal("raw index must not assert global compatibility")
	}
	if err := st.DB().Model(&store.Node{}).Where("uuid IN ?", []string{"other-node", "mixed-node"}).Update("state", "offline").Error; err != nil {
		t.Fatal(err)
	}
	status, body := request("?compatibility=detected&vendor=amd")
	if status != 200 {
		t.Fatalf("offline pool status=%d", status)
	}
	var answer dto.InferenceTemplateIndex
	if err := json.Unmarshal(body, &answer); err != nil {
		t.Fatal(err)
	}
	for _, m := range answer.Items {
		for _, p := range m.Profiles {
			if p.Name == "amd" && (p.DetectedCompatible == nil || *p.DetectedCompatible) {
				t.Fatal("offline matching cards must not enable automatic-pool recommendation")
			}
		}
	}
}

func TestTemplateGPUFilterRejectsNonexistentGPUOnVendorOnlySpecsAndKeepsRealGPUs(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "gpu_filter_vendor_only"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	model := flatAPIFixture("google/gemma-4-26b-a4b-it", "mlx4-vllm-apple")
	base := model.Specs[0]
	spec := func(name, gpus string) store.InferenceSpecRow {
		row := base
		row.Name = name
		row.GPUs = gpus
		return row
	}
	model.Specs = []store.InferenceSpecRow{
		spec("mlx4-vllm-apple", `{"vendor":"apple"}`),
		spec("nv-any", `{"vendor":"nvidia"}`),
		spec("nv-open-upper", `{"vendor":"nvidia","cc":"<8.9"}`),
		spec("nv-ampere", `{"vendor":"nvidia","cc":">=8.0"}`),
		spec("ascend-910b4", `{"vendor":"ascend","name":"910B4"}`),
		spec("custom-named", `{"vendor":"hygon","name":"^CustomCardOnly$"}`),
	}
	if err := st.ReconcileInferenceCatalog([]store.InferenceModel{model}); err != nil {
		t.Fatal(err)
	}
	h := &apiHandlers{d: Deps{Store: st}}

	// Direct selector check: a vendorless unknown GPU must not match vendor-only or open-upper CC specs.
	if matched, err := matchingTemplateSpecs(model, chipmatch.GPU{Name: "NoSuchChipXYZ"}); err != nil || len(matched) != 0 {
		t.Fatalf("matchingTemplateSpecs(NoSuchChipXYZ) = (%+v, %v), want empty", matched, err)
	}

	// Nonexistent GPU must yield total=0 across list, summary, index, and organizations.
	for _, endpoint := range []struct {
		path    string
		handler func(http.ResponseWriter, *http.Request)
		check   func(t *testing.T, body []byte)
	}{
		{
			path:    "/api/v1/inference-templates?gpu=NoSuchChipXYZ&page_size=1",
			handler: h.listInferenceTemplates,
			check: func(t *testing.T, body []byte) {
				var page dto.InferenceTemplatePage
				if err := json.Unmarshal(body, &page); err != nil {
					t.Fatal(err)
				}
				if page.Total != 0 || len(page.Items) != 0 {
					t.Fatalf("list returned %+v, want total=0", page)
				}
			},
		},
		{
			path:    "/api/v1/inference-templates/summary?gpu=NoSuchChipXYZ",
			handler: h.summarizeInferenceTemplates,
			check: func(t *testing.T, body []byte) {
				var sum dto.InferenceTemplateSummary
				if err := json.Unmarshal(body, &sum); err != nil {
					t.Fatal(err)
				}
				if sum.Models != 0 || sum.Deployable != 0 {
					t.Fatalf("summary returned %+v, want 0/0", sum)
				}
			},
		},
		{
			path:    "/api/v1/inference-templates/organizations?gpu=NoSuchChipXYZ",
			handler: h.listInferenceTemplateOrganizations,
			check: func(t *testing.T, body []byte) {
				var orgs dto.InferenceTemplateOrganizations
				if err := json.Unmarshal(body, &orgs); err != nil {
					t.Fatal(err)
				}
				if len(orgs.Items) != 0 {
					t.Fatalf("organizations returned %+v, want empty", orgs)
				}
			},
		},
		{
			path:    "/api/v1/inference-templates/index?gpu=NoSuchChipXYZ",
			handler: h.listInferenceTemplateIndex,
			check: func(t *testing.T, body []byte) {
				var idx dto.InferenceTemplateIndex
				if err := json.Unmarshal(body, &idx); err != nil {
					t.Fatal(err)
				}
				if len(idx.Items) != 0 {
					t.Fatalf("index returned %+v, want empty", idx)
				}
			},
		},
	} {
		t.Run(endpoint.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			endpoint.handler(rec, httptest.NewRequest(http.MethodGet, endpoint.path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			endpoint.check(t, rec.Body.Bytes())
		})
	}

	// Real GPU names (with or without vendor) and explicit named specs still match properly,
	// without leaking across unrelated vendor-only specs.
	for _, tc := range []struct {
		name string
		q    url.Values
		want []string
	}{
		{"apple full name without vendor", url.Values{"gpu": {"Apple M4 Max"}}, []string{"mlx4-vllm-apple"}},
		{"apple short name without vendor", url.Values{"gpu": {"M4 Max"}}, []string{"mlx4-vllm-apple"}},
		{"apple with explicit vendor", url.Values{"vendor": {"apple"}, "gpu": {"Apple M4 Max"}}, []string{"mlx4-vllm-apple"}},
		{"custom apple chip with explicit vendor", url.Values{"vendor": {"apple"}, "gpu": {"Apple M6 Ultra"}}, []string{"mlx4-vllm-apple"}},
		{"nvidia with cc without vendor excludes apple", url.Values{"gpu": {"NVIDIA H100"}, "cc": {"9.0"}}, []string{"nv-ampere", "nv-any"}},
		{"ascend without vendor excludes apple and nvidia", url.Values{"gpu": {"Ascend 910B4"}}, []string{"ascend-910b4"}},
		{"unknown vendor matches explicit name spec only", url.Values{"gpu": {"CustomCardOnly"}}, []string{"custom-named"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.listInferenceTemplates(rec, httptest.NewRequest(http.MethodGet, "/api/v1/inference-templates?"+tc.q.Encode(), nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			var page dto.InferenceTemplatePage
			if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, m := range page.Items {
				for _, s := range m.Specs {
					got = append(got, s.Name)
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("query=%s specs=%v want=%v", tc.q.Encode(), got, tc.want)
			}
		})
	}

	// Built-in seed catalog check: NoSuchChipXYZ returns total=0 while Apple M4 Max still matches Apple specs.
	catalog, err := seed.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	seedModels, err := inferencecatalog.ToFlatStoreModels(catalog)
	if err != nil {
		t.Fatal(err)
	}
	seedStore, err := store.Open(memdb.DSN(t, "seed_gpu_filter"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = seedStore.Close() })
	if err := seedStore.ReconcileInferenceCatalog(seedModels); err != nil {
		t.Fatal(err)
	}
	seedH := &apiHandlers{d: Deps{Store: seedStore}}

	rec := httptest.NewRecorder()
	seedH.listInferenceTemplates(rec, httptest.NewRequest(http.MethodGet, "/api/v1/inference-templates?gpu=NoSuchChipXYZ&page_size=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("seed nonexistent status=%d body=%s", rec.Code, rec.Body.String())
	}
	var seedEmpty dto.InferenceTemplatePage
	if err := json.Unmarshal(rec.Body.Bytes(), &seedEmpty); err != nil {
		t.Fatal(err)
	}
	if seedEmpty.Total != 0 || len(seedEmpty.Items) != 0 {
		t.Fatalf("seed catalog with gpu=NoSuchChipXYZ returned total=%d items=%d, want 0", seedEmpty.Total, len(seedEmpty.Items))
	}

	rec = httptest.NewRecorder()
	seedH.listInferenceTemplates(rec, httptest.NewRequest(http.MethodGet, "/api/v1/inference-templates?gpu=Apple+M4+Max&page_size=5", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("seed apple status=%d body=%s", rec.Code, rec.Body.String())
	}
	var seedApple dto.InferenceTemplatePage
	if err := json.Unmarshal(rec.Body.Bytes(), &seedApple); err != nil {
		t.Fatal(err)
	}
	if seedApple.Total == 0 {
		t.Fatal("seed catalog with gpu=Apple+M4+Max returned 0 templates, want Apple vendor-only specs")
	}
	for _, m := range seedApple.Items {
		for _, s := range m.Specs {
			if s.GPUs.Vendor != "apple" {
				t.Fatalf("Apple M4 Max matched non-apple spec %s/%s: %+v", m.ModelID, s.Name, s.GPUs)
			}
		}
	}
}
