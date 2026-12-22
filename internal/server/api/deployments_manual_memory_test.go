package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestManualGPUStartupWarningThroughRestart(t *testing.T) {
	r := newAutoRig(t, 1)
	model, err := r.st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/large", Revision: "main",
		Name: "org/large", WeightBytes: 200 << 30})
	if err != nil {
		t.Fatal(err)
	}
	node, err := r.st.NodeWithGPUs("au-1")
	if err != nil {
		t.Fatal(err)
	}
	const path = "/models/large"
	if _, err := r.st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, StorageID: r.st.DefaultLocalStorageID(),
		NodeID: node.ID, State: proto.MFPresent, Path: path, SizeBytes: model.WeightBytes, Revision: model.Revision}); err != nil {
		t.Fatal(err)
	}
	// The operator has to reach the card picker before a node or card is
	// selected. Keep the negative node-only verdict for other consumers.
	picker := r.do(r.session, http.MethodPost, "/api/v1/evaluate", fmt.Sprintf(
		`{"model_id":%d,"engine":"vllm","image":"example/vllm:test","placement_mode":"manual","target_vendor":"nvidia","nnodes":1,"replicas":1}`, model.ID))
	var list struct {
		Nodes []struct {
			UUID       string `json:"uuid"`
			Eligible   *bool  `json:"eligible"`
			Manual     bool   `json:"manual_gpu_selection"`
			Selectable *bool  `json:"selectable"`
			Count      int    `json:"manual_gpu_count"`
		} `json:"eligible_nodes"`
	}
	if err := json.Unmarshal(picker.Body.Bytes(), &list); err != nil || picker.Code != http.StatusOK ||
		len(list.Nodes) != 1 || list.Nodes[0].UUID != node.UUID || list.Nodes[0].Eligible == nil || *list.Nodes[0].Eligible || !list.Nodes[0].Manual ||
		list.Nodes[0].Selectable == nil || !*list.Nodes[0].Selectable || list.Nodes[0].Count != 1 {
		t.Fatalf("manual picker = %d %s", picker.Code, picker.Body)
	}
	const code = "PLANNING_MANUAL_GPU_STARTUP"
	warned := func(w []messages.Warning) bool {
		return slices.ContainsFunc(w, func(v messages.Warning) bool { return v.Code == code })
	}
	for _, tc := range []struct {
		mode, placement string
		allow           bool
	}{
		{"auto", `{"gpus":[1]}`, false},
		{"manual", `{}`, false},
		{"manual", `{"gpu_indexes":[1]}`, false},
		{"manual", `{"gpus":[1]}`, true},
	} {
		body := fmt.Sprintf(`{"name":"manual-large","served_name":"manual-large","model_id":%d,"engine":"vllm",
			"image":"example/vllm:test","quick_params":{"gpu_memory_utilization":0.9},
			"placement_mode":%q,"node_uuid":"au-1","placement":%s,"nnodes":1,"replicas":1}`, model.ID, tc.mode, tc.placement)
		rec := r.do(r.session, http.MethodPost, "/api/v1/evaluate", body)
		var preview struct {
			OK    *bool `json:"ok"`
			Nodes []struct {
				Eligible bool  `json:"eligible"`
				Manual   *bool `json:"manual_gpu_selection"`
			} `json:"eligible_nodes"`
			Warnings  []messages.Warning `json:"warnings"`
			Breakdown struct {
				Fits     *bool `json:"fits"`
				Hide     *bool `json:"hide_fit_summary"`
				Required int64 `json:"startup_fixed_bytes"`
				Budget   int64 `json:"capacity_bytes"`
			} `json:"breakdown"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil || rec.Code != http.StatusOK ||
			preview.OK == nil || *preview.OK != tc.allow || warned(preview.Warnings) != tc.allow ||
			len(preview.Nodes) != 1 || preview.Nodes[0].Eligible || (preview.Nodes[0].Manual != nil) != (tc.mode == "manual") ||
			(tc.mode == "manual" && !*preview.Nodes[0].Manual) {
			t.Fatalf("evaluate %s %s = %d %s", tc.mode, tc.placement, rec.Code, rec.Body)
		}
		created, out := r.create(t, body)
		if !tc.allow {
			if created.Code != http.StatusBadRequest {
				t.Fatalf("unexpected create %s %s = %d %s", tc.mode, tc.placement, created.Code, created.Body)
			}
			continue
		}
		b := preview.Breakdown
		if b.Hide == nil || !*b.Hide || b.Fits == nil || *b.Fits || b.Budget != 72<<30 || b.Required <= 200<<30 || created.Code != http.StatusCreated || !warned(out.Warnings) {
			t.Fatalf("estimate=%+v, create=%d %s", b, created.Code, created.Body)
		}
		for _, w := range preview.Warnings {
			if w.Code == code {
				got, _ := json.Marshal(w)
				wantJSON(t, string(got), fmt.Sprintf(`{"code":"PLANNING_MANUAL_GPU_STARTUP","params":{"available_gib":"72.0","required_gib":"%.1f"}}`, float64(b.Required)/(1<<30)))
			}
		}
		dep := r.storedDeployment(t, out.ID)
		req, layer, _, err := planning.DeploymentLaunch(dep, map[string][]string{nodelabel.KeyNode: {node.UUID}}, node, model, &planning.ModelPaths{Primary: path})
		if err != nil {
			t.Fatal(err)
		}
		req.APIPort, req.Topology.NNodes = 30000, 1
		plan, refusal, err := planning.PlanTemplateLaunch(t.Context(), r.st, network.New(r.st, network.StoreCatalog{Store: r.st}), node, req, layer)
		if err != nil || refusal != nil || !plan.Output.Fits() || !warned(plan.Output.Warnings) ||
			!slices.Equal(plan.Output.Result.Plan.GPUIndexes, []int{1}) || plan.Output.Result.Plan.PerGPUBytes != b.Required {
			t.Fatalf("restart plan=%+v refusal=%+v err=%v", plan.Output.Result, refusal, err)
		}
	}
}
