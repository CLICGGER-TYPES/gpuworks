package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestInferenceTemplateW7900FilterUsesInventoryName(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "w7900_name_filter"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	model := flatAPIFixture("acme/w7900", "gfx1100")
	model.Specs[0].GPUs = `{"vendor":"amd","arch_id":"gfx1100","name":"^Radeon PRO W7900$"}`
	if err := st.ReconcileInferenceCatalog([]store.InferenceModel{model}); err != nil {
		t.Fatal(err)
	}
	h := &apiHandlers{d: Deps{Store: st}}
	for _, tc := range []struct {
		name string
		want int
	}{
		{"AMD Radeon PRO W7900", 1},
		{"Radeon PRO W7900", 1},
		{"AMD Radeon RX 7900 XTX", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := url.Values{"vendor": {"amd"}, "arch_id": {"gfx1100"}, "gpu": {tc.name}}
			req := httptest.NewRequest(http.MethodGet, "/api/v1/inference-templates?"+query.Encode(), nil)
			rec := httptest.NewRecorder()
			h.listInferenceTemplates(rec, req)
			var page dto.InferenceTemplatePage
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil {
				t.Fatalf("filter status=%d body=%s", rec.Code, rec.Body)
			}
			if page.Total != tc.want || len(page.Items) != tc.want ||
				(tc.want == 1 && (page.Items[0].ModelID != "acme/w7900" || len(page.Items[0].Specs) != 1 || page.Items[0].Specs[0].Name != "gfx1100")) {
				t.Fatalf("filter got %+v, want %d matching models", page, tc.want)
			}
		})
	}
}

func TestInferenceTemplateW7900ImportReturnsNodeLimitInDetails(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "w7900_details"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	legacy := flatAPIFixture("acme/legacy", "bf16-balanced")
	legacy.Specs[0].Placement = `{"language":"starlark","resolver":"def resolve(gpu):\n    return {}\n"}`
	if err := st.ReconcileInferenceCatalog([]store.InferenceModel{legacy}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("../../../build/inference-templates/amd-gfx1100/qwen3.yaml")
	if err != nil {
		t.Fatal(err)
	}
	h := &apiHandlers{d: Deps{Store: st}}
	imported := httptest.NewRecorder()
	h.importInferenceTemplates(imported, httptest.NewRequest(http.MethodPost, "/api/v1/inference-templates/import", bytes.NewReader(data)))
	if imported.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", imported.Code, imported.Body)
	}
	for _, tc := range []struct {
		model, spec, want string
	}{
		{"qwen/qwen3-0.6b", "bf16-vllm-amd-gfx1100", "1"},
		{"qwen/qwen3-8b", "bf16-vllm-amd-gfx1100", "1"},
		{"acme/legacy", "bf16-balanced", ""},
	} {
		t.Run(tc.model, func(t *testing.T) {
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("*", tc.model)
			req := httptest.NewRequest(http.MethodGet, "/api/v1/inference-templates/model/"+tc.model, nil).
				WithContext(context.WithValue(context.Background(), chi.RouteCtxKey, rctx))
			rec := httptest.NewRecorder()
			h.getInferenceTemplate(rec, req)
			var response struct {
				Specs []struct {
					Name      string
					Placement map[string]json.RawMessage
				}
			}
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &response) != nil {
				t.Fatalf("detail status=%d body=%s", rec.Code, rec.Body)
			}
			for _, spec := range response.Specs {
				if spec.Name != tc.spec {
					continue
				}
				if spec.Placement == nil || string(spec.Placement["max_nodes"]) != tc.want {
					t.Fatalf("placement=%s, want max_nodes %q", rec.Body, tc.want)
				}
				return
			}
			t.Fatalf("missing spec %s in %s", tc.spec, rec.Body)
		})
	}
}
