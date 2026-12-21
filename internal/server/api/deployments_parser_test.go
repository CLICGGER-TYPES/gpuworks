package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

func TestUnknownParserRejectedBeforeDeployment(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	body := fmt.Sprintf(`{"name":"check-params","model_id":%d,"engine":"vllm","image":"example/vllm:test","node_uuid":"auto-big","quick_params":{"max_model_len":2048,"tool_call_parser":"bogus"}}`, automaticPlacementModel(t, st))
	rec := httptest.NewRecorder()
	h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(body)))
	var preview dto.EvaluateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || preview.OK || len(preview.Errors) != 1 || preview.Errors[0].Field != "tool_call_parser" {
		t.Fatalf("evaluate = %d, errors = %+v", rec.Code, preview.Errors)
	}
	rec = httptest.NewRecorder()
	h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	if deps, err := st.ListDeployments(); err != nil || len(deps) != 0 {
		t.Fatalf("refused create left deployments: %v %v", deps, err)
	}
}
