package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestWholeCardUtilizationBudgetAgreesOnEvaluateAndCreate(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "whole_card_budget"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	const weights int64 = 8060917568
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/qwen-4b", Name: "qwen-4b", WeightBytes: weights})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RegisterNode("npu", store.HashToken("token"), "npu"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateNodeStatus("npu", proto.NodeStatus{
		Sys:  proto.SysInfo{Hostname: "npu", Arch: "arm64", GPUVendor: "ascend", Framework: "cann", FrameworkVersion: "9.2"},
		GPUs: []proto.GPUInfo{{Index: 0, Name: "Ascend 910B4", Vendor: "ascend", ArchID: "910B4", MemoryTotalBytes: 32 << 30, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	h := &apiHandlers{d: Deps{Store: st}}
	for _, tc := range []struct {
		name               string
		util               float64
		wantOK, weightsFit bool
	}{
		{"weights-too-large", 0.20, false, false},
		{"startup-too-large", 0.30, false, true},
		{"startup-fits", 0.45, true, true},
		{"large-budget", 0.90, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"name":%q,"served_name":%q,"model_id":%d,"engine":"vllm","image":"example/vllm:test","node_uuid":"npu","placement":{"gpus":[0],"tp":1},"quick_params":{"gpu_memory_utilization":%g,"max_model_len":2048}}`, tc.name, tc.name, model.ID, tc.util)
			// Keep identical cards and utilization across both paths. An echoed
			// index gives no operator consent to exceed the startup estimate.
			manual := body
			if !tc.wantOK {
				body = strings.Replace(body, `"gpus":[0]`, `"gpu_indexes":[0]`, 1)
			}
			rec := httptest.NewRecorder()
			h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(body)))
			var preview dto.EvaluateResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil || rec.Code != http.StatusOK || preview.OK != tc.wantOK {
				t.Fatalf("evaluate = %d %s", rec.Code, rec.Body.String())
			}
			var check *dto.DiagnosticCheck
			if preview.Diagnostics != nil {
				for i, item := range preview.Diagnostics.Checks {
					if item.ID == "gpu_memory_utilization" {
						if check != nil {
							t.Fatal("duplicate utilization diagnostic")
						}
						check = &preview.Diagnostics.Checks[i]
					}
				}
			}
			rec = httptest.NewRecorder()
			h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
			if tc.wantOK {
				if check != nil || rec.Code != http.StatusCreated {
					t.Fatalf("unexpected diagnostic %+v or create = %d %s", check, rec.Code, rec.Body.String())
				}
				return
			}
			var refusal struct {
				Code   string
				Params map[string]any
				Error  string
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &refusal); err != nil || rec.Code != http.StatusBadRequest || refusal.Code != messages.ErrorGPUUtilizationTooLow {
				t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
			}
			if _, ok := refusal.Params["observer"]; ok {
				t.Fatal("diagnostic observer leaked into refusal")
			}
			refusal.Params["observer"] = "control_plane"
			if check == nil || check.Status != proto.CheckFail || check.Message.Code != refusal.Code || check.Message.Message != refusal.Error || !reflect.DeepEqual(check.Message.Params, refusal.Params) {
				t.Fatalf("preview diagnostic %+v disagrees with create %+v", check, refusal)
			}
			auto := strings.Replace(body, `"node_uuid":"npu"`, `"placement_mode":"auto","node_requirements":{"gpuworks.ai/node":["npu"]}`, 1)
			auto = strings.Replace(auto, `"gpu_indexes":[0],`, "", 1)
			rec = httptest.NewRecorder()
			h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(auto)))
			var pool dto.EvaluateResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &pool); err != nil || rec.Code != http.StatusOK || pool.OK || pool.Diagnostics == nil {
				t.Fatalf("evaluate pool = %d %s", rec.Code, rec.Body.String())
			}
			found := 0
			for _, item := range pool.Diagnostics.Checks {
				if item.ID == check.ID && reflect.DeepEqual(item.Message, check.Message) {
					found++
				}
			}
			if found != 1 {
				t.Fatalf("pool diagnostics = %+v, want the same budget check", pool.Diagnostics)
			}
			p := refusal.Params
			if p["weights_fit"] != tc.weightsFit || p["weights_bytes"] != float64(weights) || p["available_bytes"] != float64(int64(tc.util*(32<<30))) {
				t.Fatalf("incorrect per-card budget: %v", p)
			}

			// The same shortfall on the operator's own selection must agree
			// with the refusal's numbers, without a failed diagnostic.
			assertWarning := func(warnings []messages.Warning) {
				t.Helper()
				count := 0
				for _, w := range warnings {
					if w.Code == messages.WarningPlanningManualGPUStartup && w.Params["required_gib"] == p["required_gib"] && w.Params["available_gib"] == p["available_gib"] {
						count++
					}
				}
				if count != 1 {
					t.Fatalf("manual warnings = %+v, expected the same budget as %v", warnings, p)
				}
			}
			rec = httptest.NewRecorder()
			h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(manual)))
			var selected dto.EvaluateResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &selected); err != nil || rec.Code != http.StatusOK || !selected.OK {
				t.Fatalf("manual evaluate = %d %s", rec.Code, rec.Body)
			}
			if b := selected.Breakdown; b == nil || b.Fits || !b.HideFitSummary {
				t.Fatalf("manual estimate should still exceed the budget: %v", selected.Breakdown)
			}
			if selected.Diagnostics != nil {
				for _, c := range selected.Diagnostics.Checks {
					if c.ID == check.ID && c.Status == proto.CheckFail {
						t.Fatalf("manual plan retained a failed diagnostic: %+v", c)
					}
				}
			}
			assertWarning(selected.Warnings)
			rec = httptest.NewRecorder()
			h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(manual))))
			var created dto.Deployment
			if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || rec.Code != http.StatusCreated {
				t.Fatalf("manual create = %d %s", rec.Code, rec.Body)
			}
			assertWarning(created.Warnings)
		})
	}
}
