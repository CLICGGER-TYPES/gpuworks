package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestPDAdmissionChecksHardwareBeforeFailurePolicies(t *testing.T) {
	for _, tc := range []struct {
		name, vendor, fallback, kv, code, field string
	}{
		{"unsupported with both policies invalid", "ascend", "decode", "fail", messages.ErrorPDVendorUnsupported, "placement.pd.mode"},
		{"unsupported with only KV policy invalid", "ascend", "fail", "fail", messages.ErrorPDVendorUnsupported, "placement.pd.mode"},
		{"supported with both policies invalid", "hygon", "decode", "fail", messages.ErrorPDFallbackInvalid, "placement.pd.fallback"},
		{"supported with only KV policy invalid", "hygon", "fail", "fail", messages.ErrorPDKVLoadFailureInvalid, "placement.pd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, modelID, st := pdAPIFixture(t)
			for _, uuid := range []string{"pd-a", "pd-b"} {
				status := proto.NodeStatus{
					Sys:  proto.SysInfo{Hostname: uuid, GPUVendor: tc.vendor},
					GPUs: []proto.GPUInfo{{Index: 0, Vendor: tc.vendor, Healthy: true, MemoryTotalBytes: 32 << 30}},
				}
				if err := st.UpdateNodeStatus(uuid, status); err != nil {
					t.Fatal(err)
				}
			}
			body := fmt.Sprintf(`{"name":"pd","model_id":%d,"engine":"sglang","placement":{"pd":{"mode":"sglang-mooncake","fallback":%q,"kv_load_failure":%q,"roles":{"prefill":{"units":[{"node_uuid":"pd-a"}]},"decode":{"units":[{"node_uuid":"pd-b"}]}}}}}`, modelID, tc.fallback, tc.kv)
			rec := httptest.NewRecorder()
			h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(body)))
			var out dto.EvaluateResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusOK || out.OK || len(out.Errors) != 1 || out.Errors[0].Code != tc.code || out.Errors[0].Field != tc.field {
				t.Fatalf("evaluate = %d ok=%t errors=%+v", rec.Code, out.OK, out.Errors)
			}
			rec = httptest.NewRecorder()
			h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
			got := decodeRefusal(t, rec.Body.String())
			if rec.Code != http.StatusBadRequest || got.Code != tc.code {
				t.Fatalf("create = %d %+v", rec.Code, got)
			}
		})
	}
}

func TestPDTemplateRequestReportsTheRejectedField(t *testing.T) {
	h, modelID, st := pdAPIFixture(t)
	if err := st.ReconcileInferenceCatalog([]store.InferenceModel{{
		ModelID: "org/pd", Source: "upstream", Specs: []store.InferenceSpecRow{{
			Name: "pd-only", Scenario: "balanced", Quantization: "bf16", Engine: "vllm",
			Image: "vllm/vllm-openai:v0.25.1", PDMode: "vllm-nixl", WeightBytes: 1 << 30,
			WeightSources: `[{"provider":"huggingface","repo_id":"org/pd"}]`, GPUs: `{"vendor":"nvidia"}`,
		}},
	}}); err != nil {
		t.Fatal(err)
	}
	template, err := st.InferenceModelByModelID("org/pd")
	if err != nil {
		t.Fatal(err)
	}
	extra := fmt.Sprintf(`,"template_id":%d,"template_spec_source":"upstream","template_spec_name":"pd-only"`, template.ID)
	const cardField = "placement.pd.roles.prefill.units[0].gpus[0]"
	type fieldError struct{ code, field, param, value string }
	badCard := strings.Replace(pdOneEach, `"gpus":[0]`, `"gpus":[-1]`, 1)
	cardError := fieldError{messages.ErrorPlacementNumberInvalid, cardField, "field", cardField}
	for _, tt := range []struct {
		name, pd string
		want     []fieldError // create reports the first error, evaluate reports all of them
	}{
		{"missing PD", "null", []fieldError{{messages.ErrorPDSpecModeMismatch, "placement.pd.mode", "mode", "vllm-nixl-ucx"}}},
		{"bad card retains the requested mode", badCard, []fieldError{cardError}},
		{"bad card and wrong mode are both reported", strings.Replace(badCard, `"vllm-nixl"`, `"vllm-mooncake"`, 1),
			[]fieldError{cardError, {messages.ErrorPDSpecModeMismatch, "placement.pd.mode", "requested", "vllm-mooncake"}}},
		{"fallback explains the choices", strings.TrimSuffix(pdOneEach, "}") + `,"fallback":"off"}`,
			[]fieldError{{messages.ErrorPDFallbackInvalid, "placement.pd.fallback", "allowed", "decode, fail"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := pdBody(modelID, tt.pd, extra)
			rec := httptest.NewRecorder()
			h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(body)))
			var result dto.EvaluateResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusOK || result.OK || len(result.Errors) != len(tt.want) {
				t.Fatalf("evaluate responded with HTTP %d, ok=%t, errors=%+v", rec.Code, result.OK, result.Errors)
			}
			for _, want := range tt.want {
				if !slices.ContainsFunc(result.Errors, func(got dto.FieldError) bool {
					return got.Code == want.code && got.Field == want.field && got.Params[want.param] == want.value
				}) {
					t.Errorf("evaluate errors = %+v, missing %+v", result.Errors, want)
				}
			}
			rec = httptest.NewRecorder()
			h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
			var refusal struct {
				Code   string         `json:"code"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &refusal); err != nil {
				t.Fatal(err)
			}
			want := tt.want[0]
			if rec.Code != http.StatusBadRequest || refusal.Code != want.code || refusal.Params[want.param] != want.value {
				t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
			}
		})
	}
	if deployments, err := st.ListDeployments(); err != nil || len(deployments) != 0 {
		t.Fatalf("refused requests left deployments: %v, %v", deployments, err)
	}
	body := pdBody(modelID, pdOneEach, extra)
	rec := httptest.NewRecorder()
	h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(body)))
	var evaluated dto.EvaluateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &evaluated); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || !evaluated.OK || evaluated.PD == nil || evaluated.PD.Mode != "vllm-nixl-ucx" {
		t.Fatalf("valid PD evaluate = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
	var created dto.Deployment
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusCreated || created.PD == nil || created.PD.Mode != "vllm-nixl-ucx" {
		t.Fatalf("valid PD create = %d %s", rec.Code, rec.Body.String())
	}
}
