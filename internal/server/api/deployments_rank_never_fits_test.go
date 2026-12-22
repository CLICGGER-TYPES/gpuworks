package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	pdUnpinned    = `{"mode":"vllm-nixl","roles":{"prefill":{"tp":1,"units":[{"node_uuid":"pd-a"}]},"decode":{"tp":2,"units":[{"node_uuid":"pd-b"}]}}}`
	multiUnpinned = `{"name":"multi","model_id":%d,"engine":"vllm","image":"vllm/vllm-openai:v0.25.1","nnodes":2,"node_uuids":["pd-a","pd-b"],"placement_mode":"manual","quick_params":{"gpu_memory_utilization":0.9,"max_model_len":4096},"placement":{%s}}`
)

// A rank whose cards the operator did not choose is refused at creation when
// it could not run on its node even empty: before, the create answered 201,
// the group waited forever, and the PD role that did fit held its cards.
func TestCreateRefusesARankThatNeverFits(t *testing.T) {
	for _, tc := range []struct {
		name   string
		weight int64
		body   func(model uint) string
		want   string
	}{
		{"pd", 100, func(id uint) string { return pdBody(id, pdUnpinned, `,"placement_mode":"manual"`) },
			`"node":"pd-a","rank":0,"role":"prefill"`},
		{"pd with only the decode pinned", 100, func(id uint) string {
			return pdBody(id, strings.Replace(pdUnpinned, `"node_uuid":"pd-b"}`, `"node_uuid":"pd-b","gpus":[0,1]}`, 1), `,"placement_mode":"manual"`)
		}, `"node":"pd-a","rank":0,"role":"prefill"`},
		{"pd with several units", 100, func(id uint) string {
			return pdBody(id, `{"mode":"vllm-nixl","roles":{"prefill":{"tp":1,"units":[{"node_uuid":"pd-a","gpus":[0]},{"node_uuid":"pd-a"}]},"decode":{"tp":2,"units":[{"node_uuid":"pd-b"}]}}}`, `,"placement_mode":"manual"`)
		}, `"node":"pd-a","rank":0,"role":"prefill","unit":1`},
		{"distributed", 400, func(id uint) string { return fmt.Sprintf(multiUnpinned, id, `"tp":2,"pp":2`) }, `"node":"pd-a","rank":0`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, st := pdAPIFixture(t)
			model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/big", Revision: "main", Name: "org/big", WeightBytes: tc.weight << 30})
			if err != nil {
				t.Fatal(err)
			}
			body := tc.body(model.ID)
			preview := httptest.NewRecorder()
			h.evaluate(preview, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(body)))
			var evaluated dto.EvaluateResponse
			if err := json.Unmarshal(preview.Body.Bytes(), &evaluated); err != nil || preview.Code != http.StatusOK || evaluated.OK {
				t.Fatalf("evaluate = %d %s, want a refusal the create agrees with", preview.Code, preview.Body)
			}
			reads := countWholeNodeReads(t, st)
			created := httptest.NewRecorder()
			h.createDeployment(created, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
			if n := reads.Load(); n != 0 {
				t.Errorf("create read the fleet %d times", n)
			}
			var refusal struct {
				Code   string         `json:"code"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal(created.Body.Bytes(), &refusal); err != nil || created.Code != http.StatusBadRequest || refusal.Code != ErrorDeploymentRankNeverFits {
				t.Fatalf("create = %d %s, want 400 %s", created.Code, created.Body, ErrorDeploymentRankNeverFits)
			}
			reason, _ := refusal.Params["reason_params"].(map[string]any)
			if refusal.Params["reason"] == "" || reason["required_gib"] == nil || reason["available_gib"] == nil {
				t.Fatalf("the refusal lacks the scheduler's figures: %v", refusal.Params)
			}
			for _, key := range []string{"reason", "reason_params"} {
				delete(refusal.Params, key)
			}
			where, err := json.Marshal(refusal.Params)
			if err != nil {
				t.Fatal(err)
			}
			wantJSON(t, string(where), "{"+tc.want+"}")
			if deps, err := st.ListDeployments(); err != nil || len(deps) != 0 {
				t.Fatalf("a refused create left %d deployments (%v)", len(deps), err)
			}
		})
	}
}

// Only what the node is refuses a create; cards that are taken now are a
// reason to wait.
func TestCreateAcceptsARankThatOnlyHasToWait(t *testing.T) {
	for _, shape := range []struct {
		name string
		body func(model uint, name string) string
	}{
		{"pd", func(id uint, name string) string {
			return strings.Replace(pdBody(id, pdUnpinned, `,"placement_mode":"manual"`), `"name":"pd"`, fmt.Sprintf(`"name":%q`, name), 1)
		}},
		{"distributed", func(id uint, name string) string {
			return strings.Replace(fmt.Sprintf(multiUnpinned, id, `"tp":2,"pp":2`), `"name":"multi"`, fmt.Sprintf(`"name":%q`, name), 1)
		}},
	} {
		t.Run(shape.name+" on taken cards", func(t *testing.T) {
			h, modelID, st := pdAPIFixture(t)
			for i, uuid := range []string{"pd-a", "pd-b"} {
				node, err := st.NodeByUUID(uuid)
				if err != nil {
					t.Fatal(err)
				}
				holder := seedDeployment(t, st, "holder-"+uuid)
				if _, err := st.CreateInstance(&store.Instance{UUID: fmt.Sprintf("holder-%d", i), DeploymentID: holder.ID, NodeID: node.ID, State: proto.InstRunning, GPUIndexes: "[0,1]"}); err != nil {
					t.Fatal(err)
				}
			}
			body := shape.body(modelID, "waits")
			preview := httptest.NewRecorder()
			h.evaluate(preview, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(body)))
			var evaluated dto.EvaluateResponse
			if err := json.Unmarshal(preview.Body.Bytes(), &evaluated); err != nil || evaluated.OK {
				t.Fatalf("the fixture's cards are not taken: %d %s", preview.Code, preview.Body)
			}
			created := httptest.NewRecorder()
			h.createDeployment(created, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
			if created.Code != http.StatusCreated {
				t.Fatalf("create = %d %s, want 201: the cards free up later", created.Code, created.Body)
			}
		})
	}
}

// The estimate's tensor_parallel is the shard count, so the preview states
// the degrees beside it: TP 2 x PP 2 used to read "tp=4".
func TestEvaluateBreakdownStatesTheDegrees(t *testing.T) {
	h, modelID, _ := pdAPIFixture(t)
	for name, tc := range map[string]struct {
		body           string
		tp, pp, shards int
	}{
		"multi-node pipeline":  {fmt.Sprintf(multiUnpinned, modelID, `"tp":2,"pp":2`), 2, 2, 4},
		"single node pipeline": {fmt.Sprintf(`{"name":"one","model_id":%d,"engine":"vllm","image":"vllm/vllm-openai:v0.25.1","node_uuid":"pd-a","placement":{"tp":1,"pp":2}}`, modelID), 1, 2, 2},
		"unstated":             {fmt.Sprintf(`{"name":"one","model_id":%d,"engine":"vllm","image":"vllm/vllm-openai:v0.25.1","node_uuid":"pd-a","placement":{"gpus":[0,1]}}`, modelID), 1, 1, 1},
		"pd":                   {pdBody(modelID, pdOneEach, ""), 2, 1, 2},
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(tc.body)))
			var got struct {
				Breakdown map[string]any `json:"breakdown"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("evaluate = %d %s", rec.Code, rec.Body)
			}
			if b := got.Breakdown; b["tp"] != float64(tc.tp) || b["pp"] != float64(tc.pp) || b["tensor_parallel"] != float64(tc.shards) {
				t.Fatalf("breakdown tp=%v pp=%v shards=%v, want %d %d %d", b["tp"], b["pp"], b["tensor_parallel"], tc.tp, tc.pp, tc.shards)
			}
		})
	}
}
