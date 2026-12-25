package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/aihelper"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// An unknown key is refused with the keys the request takes and the one it
// most likely meant, so a person or the assistant corrects it from the
// refusal alone.
func TestUnknownFieldRefusalNamesTheAcceptedKeys(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	rec := rig.do(rig.session, http.MethodPost, "/api/v1/deployments", `{"model_id":1,"spec_name":"vllm-1x"}`)
	var refusal struct {
		Code   string `json:"code"`
		Error  string `json:"error"`
		Params struct {
			Field      string   `json:"field"`
			DidYouMean string   `json:"did_you_mean"`
			Accepted   []string `json:"accepted"`
		} `json:"params"`
	}
	if rec.Code != http.StatusBadRequest || json.Unmarshal(rec.Body.Bytes(), &refusal) != nil {
		t.Fatalf("= %d %s", rec.Code, rec.Body)
	}
	want := names(orderedJSONFields(reflect.TypeFor[dto.DeployRequest]()))
	if refusal.Code != ErrorRequestFieldUnknown || refusal.Params.Field != "spec_name" || refusal.Params.DidYouMean != "template_spec_name" ||
		refusal.Error != "request body field spec_name is not part of this request; did you mean template_spec_name?" ||
		!reflect.DeepEqual(refusal.Params.Accepted, sortedCopy(want)) {
		t.Fatalf("refusal = %s", rec.Body)
	}
	// A nested object names its own keys, with the path.
	rec = rig.do(rig.session, http.MethodPost, "/api/v1/deployments", `{"model_id":1,"placement":{"tps":2}}`)
	if !strings.Contains(rec.Body.String(), `"params":{"accepted":["gpu_indexes","gpus","pd","pp","tp","units"],"did_you_mean":"placement.tp","field":"placement.tps"}`) {
		t.Fatalf("nested = %s", rec.Body)
	}
}

func names(fields []orderedJSONField) []string {
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		out = append(out, f.name)
	}
	return out
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

func TestRequestShapeSpellsKeysAndJSONTypes(t *testing.T) {
	type inner struct {
		TP   int   `json:"tp"`
		GPUs []int `json:"gpus,omitempty"`
	}
	type base struct {
		Name string `json:"name"`
	}
	type body struct {
		base
		ID        uint              `json:"id"`
		Ratio     float64           `json:"ratio"`
		On        *bool             `json:"on,omitempty"`
		Placement *inner            `json:"placement"`
		Params    map[string]any    `json:"params"`
		Labels    map[string]string `json:"labels"`
		At        time.Time         `json:"at"`
		Raw       json.RawMessage   `json:"raw"`
		Skip      string            `json:"-"`
		hidden    string
	}
	_ = body{}.hidden
	got := requestShape(reflect.TypeFor[body]())
	want := "{name: string, id: integer, ratio: number, on: boolean, placement: {tp: integer, gpus: [integer]}, params: object, labels: {<key>: string}, at: string (RFC 3339), raw: value}"
	if got != want {
		t.Fatalf("shape =\n%s\nwant\n%s", got, want)
	}
	deploy := requestShape(reflect.TypeFor[dto.DeployRequest]())
	if !strings.Contains(deploy, "template_spec_name: string") || !strings.Contains(deploy, "model_id: integer") || len(deploy) > maxRequestShapeChars+len("…") {
		t.Fatalf("deploy shape (%d) = %s", len(deploy), deploy)
	}
}

// The assistant's request refused with 400 comes back with the body shape of
// the type the route decodes; other answers carry none.
func TestAssistantRequestRefusedWith400CarriesTheBodyShape(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	a := &apiHandlers{mux: rig.h.(*chi.Mux), d: Deps{Store: rig.st}}
	ask := httptest.NewRequest(http.MethodPost, "/api/v1/ai/ask", nil)
	ask.Header.Set("Authorization", "Bearer "+rig.session)
	w := a.apiReaderFor(ask, store.AuditByAssistant).(aihelper.APIWriter)
	resp, err := w.Send(context.Background(), http.MethodPost, "/api/v1/deployments", nil, []byte(`{"model_id":1,"spec_name":"x"}`))
	if err != nil || resp.Status != http.StatusBadRequest || resp.Shape != requestShape(reflect.TypeFor[dto.DeployRequest]()) {
		t.Fatalf("400 = %d %q %v", resp.Status, resp.Shape, err)
	}
	resp, err = w.Send(context.Background(), http.MethodPost, "/api/v1/deployments/999999/stop", nil, nil)
	if err != nil || resp.Status != http.StatusNotFound || resp.Shape != "" {
		t.Fatalf("404 = %d %q %v", resp.Status, resp.Shape, err)
	}
	// Outside the assistant nothing is noted.
	noteless := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{}`))
	noteRequestType(noteless, &dto.DeployRequest{})
}

// The key points the API reference gives for creating a deployment name real
// fields, and the least request they state - {"model_id": N} - previews ok
// and creates: the hint the assistant reads cannot drift from the route.
func TestDeployKeyPointsHoldForTheRoute(t *testing.T) {
	data, err := os.ReadFile("../../../docs/reference/api.md")
	if err != nil {
		t.Fatal(err)
	}
	var row string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "| POST | `/api/v1/deployments` |") {
			row = line
			break
		}
	}
	fields := dto.RequestFieldsOf(reflect.TypeFor[dto.DeployRequest]())
	for _, key := range []string{"model_id", "template_id", "template_spec_name"} {
		if _, ok := fields[key]; !ok || !strings.Contains(row, `"`+key+`"`) && !strings.Contains(row, "`"+key+"`") {
			t.Errorf("key point %s: field %v, in the reference row %v", key, ok, strings.Contains(row, key))
		}
	}
	if _, ok := fields["spec_name"]; ok {
		t.Error("spec_name is a field after all; the key point warns against it")
	}
	if !strings.Contains(row, `{"model_id": N}`) || strings.Index(row, "**要点**") > 200 {
		t.Fatalf("the key points must lead the row (search results show its first 600 characters): %.300s", row)
	}

	h, st := automaticPlacementFixture(t)
	body := fmt.Sprintf(`{"model_id":%d}`, automaticPlacementModel(t, st))
	evaluated := httptest.NewRecorder()
	h.evaluate(evaluated, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(body)))
	var preview dto.EvaluateResponse
	if err := json.Unmarshal(evaluated.Body.Bytes(), &preview); err != nil || evaluated.Code != http.StatusOK || !preview.OK {
		t.Fatalf("evaluate %s = %d %s", body, evaluated.Code, evaluated.Body)
	}
	created := httptest.NewRecorder()
	h.createDeployment(created, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
	if created.Code != http.StatusCreated {
		t.Fatalf("create %s = %d %s", body, created.Code, created.Body)
	}
}

// A create that states no placement_mode and names no node is placed by the
// server, as its evaluation always was; one that names its node is placed
// there, as before.
func TestCreateWithoutAPlacementModeLeavesTheNodeToTheServer(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	modelID := automaticPlacementModel(t, st)
	create := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
		return rec
	}
	if rec := create(fmt.Sprintf(`{"name":"picked","model_id":%d}`, modelID)); rec.Code != http.StatusCreated {
		t.Fatalf("no mode, no node = %d %s", rec.Code, rec.Body)
	}
	if rec := create(fmt.Sprintf(`{"name":"named","model_id":%d,"node_uuid":"no-such-node"}`, modelID)); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "node_uuid must name an existing node") {
		t.Fatalf("a named node is still the request's choice: %d %s", rec.Code, rec.Body)
	}
	// Cards are named on a node: naming cards without one is an incomplete
	// choice, refused as before rather than placed with its cards dropped.
	if rec := create(fmt.Sprintf(`{"name":"cards","model_id":%d,"placement":{"gpus":[0]}}`, modelID)); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), `"field":"node_uuid"`) {
		t.Fatalf("cards without a node = %d %s", rec.Code, rec.Body)
	}
	deps, err := st.ListDeployments()
	if err != nil || len(deps) != 1 || deps[0].Name != "picked" {
		t.Fatalf("deployments = %+v %v", deps, err)
	}
}
