package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestManualGPUStartupRankWarnings(t *testing.T) {
	const pd = `{"mode":"vllm-nixl","roles":{"prefill":{"tp":1,"units":[{"node_uuid":"pd-a","gpus":[1]}]},"decode":{"tp":2,"units":[{"node_uuid":"pd-b"}]}}}`
	for _, tc := range []struct {
		name      string
		weight    int64
		placement string
		count     int
	}{
		{"pd", 100, pd, 1},
		{"pd units on the same node", 100, pdOneEach, 2},
		{"distributed", 180, "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, st := pdAPIFixture(t)
			model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/big", Revision: "main", Name: "org/big", WeightBytes: tc.weight << 30})
			if err != nil {
				t.Fatal(err)
			}
			body := pdBody(model.ID, tc.placement, `,"placement_mode":"manual"`)
			if tc.placement == "" {
				body = fmt.Sprintf(`{"name":"multi","model_id":%d,"engine":"vllm","image":"vllm/vllm-openai:v0.25.1","nnodes":2,"node_uuids":["pd-a","pd-b"],"placement_mode":"manual","quick_params":{"gpu_memory_utilization":0.9,"max_model_len":4096},"placement":{"tp":2,"gpus":[1]}}`, model.ID)
			}
			preview := httptest.NewRecorder()
			h.evaluate(preview, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(body)))
			var response dto.EvaluateResponse
			if err := json.Unmarshal(preview.Body.Bytes(), &response); err != nil || preview.Code != 200 || !response.OK {
				t.Fatalf("evaluate = %d, errors=%+v plan=%+v err=%v", preview.Code, response.Errors, response.Plan, err)
			}
			if summary, ok := response.Breakdown.(map[string]any); !ok || summary["hide_fit_summary"] != true {
				t.Fatalf("summary missed the over-budget rank: %+v", response.Breakdown)
			}
			if tc.placement != "" {
				if response.PD == nil || len(response.PD.Roles) != 2 {
					t.Fatalf("pd=%+v", response.PD)
				}
				for _, role := range response.PD.Roles {
					for _, unit := range role.Units {
						fields, _ := unit.Breakdown.(map[string]any)
						hide, _ := fields["hide_fit_summary"].(bool)
						if !unit.Fits || hide != (role.Role == "prefill") {
							t.Fatalf("unexpected %s unit %+v", role.Role, unit)
						}
					}
				}
			}
			watch := countWholeNodeReads(t, st)
			created := httptest.NewRecorder()
			h.createDeployment(created, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
			if reads := watch.Load(); reads != 0 {
				t.Errorf("create read the fleet %d times", reads)
			}
			var dep struct {
				Warnings []messages.Warning `json:"warnings"`
			}
			if err := json.Unmarshal(created.Body.Bytes(), &dep); err != nil || created.Code != http.StatusCreated {
				t.Fatalf("create %d: %s", created.Code, created.Body)
			}
			for _, warnings := range [][]messages.Warning{response.Warnings, dep.Warnings} {
				var actual []messages.Warning
				for _, w := range warnings {
					if w.Code == "PLANNING_MANUAL_GPU_STARTUP" {
						actual = append(actual, w)
					}
				}
				if len(actual) != tc.count {
					t.Fatalf("want %d admission warnings in %+v", tc.count, warnings)
				}
				for i, w := range actual {
					params := fmt.Sprintf(`"rank":%d,"node":"pd-%c"`, i, 'a'+i)
					if tc.placement != "" {
						params = `"rank":0,"node":"pd-a","role":"prefill"`
						if tc.count > 1 {
							params += fmt.Sprintf(`,"unit":%d`, i)
						}
					}
					data, err := json.Marshal(w)
					if err != nil {
						t.Fatal(err)
					}
					required := "104.9"
					if tc.placement == "" {
						required = "94.9"
					}
					wantJSON(t, string(data), fmt.Sprintf(`{"code":"PLANNING_MANUAL_GPU_STARTUP","params":{"available_gib":"72.0","required_gib":%q,%s}}`, required, params))
				}
			}
		})
	}
}
