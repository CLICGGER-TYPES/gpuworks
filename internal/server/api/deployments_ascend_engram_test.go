package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/estimate"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/seed"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Exercise the embedded recipes through preview, creation and planning from
// the persisted selection. Restarting a stopped service follows the last path.
func TestBuiltinAscendEngramScheduling(t *testing.T) {
	catalog, err := seed.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		modelID    string
		disk, host int64
	}{
		{"deepseek-ai/deepseek-v4.1-flash-1017", 781477421602, 101377628608 + 101380404312},
		{"deepseek-ai/deepseek-v4.1-flash", 797570284599, 98305579120 + 98308270704 + 12288197488 + 12288533936},
	} {
		t.Run(tc.modelID, func(t *testing.T) {
			i := slices.IndexFunc(catalog.Models, func(m inferencecatalog.InferenceModel) bool { return m.ModelID == tc.modelID })
			if i < 0 {
				t.Fatal("missing built-in model")
			}
			m := catalog.Models[i]
			j := slices.IndexFunc(m.Specs, func(s inferencecatalog.InferenceSpec) bool { return s.Name == "int8-vllm-ascend-a3-tp4-dp4" })
			if j < 0 {
				t.Fatal("missing A3 recipe")
			}
			m.Specs = m.Specs[j : j+1]
			spec := m.Specs[0]
			if spec.WeightBytes != tc.disk || spec.RuntimeWeightBytes != tc.disk-tc.host {
				t.Fatalf("disk=%d resident=%d", spec.WeightBytes, spec.RuntimeWeightBytes)
			}
			rows, err := inferencecatalog.ToFlatStoreModels(inferencecatalog.FlatCatalog{Models: []inferencecatalog.InferenceModel{m}})
			if err != nil {
				t.Fatal(err)
			}
			r := newAutoRig(t, 1)
			if err := r.st.ReconcileInferenceCatalog(rows); err != nil {
				t.Fatal(err)
			}
			template, err := r.st.InferenceModelByModelID(tc.modelID)
			if err != nil {
				t.Fatal(err)
			}
			src := spec.Weights.Sources[0]
			model, err := r.st.UpsertModel(&store.Model{Source: src.Provider, SourceID: src.RepoID, Revision: src.Revision,
				Name: src.RepoID, WeightBytes: tc.disk, Meta: template.ModelConfig})
			if err != nil {
				t.Fatal(err)
			}
			checkAscendEngramLaunch(t, r, model, template.ID, spec)
		})
	}
}

func checkAscendEngramLaunch(t *testing.T, r *autoRig, model *store.Model, templateID uint, spec inferencecatalog.InferenceSpec) {
	t.Helper()
	status := nodeStatusTwoGPUs("au-1", 1)
	status.Sys = proto.SysInfo{Hostname: "au-1", Arch: "arm64", GPUVendor: "ascend", GPUDriver: "26.0.RC1",
		Framework: "cann", RuntimeDriver: "docker", CPUCores: 640, MemTotalKB: 1 << 30}
	status.GPUs = nil
	for i := range 16 {
		status.GPUs = append(status.GPUs, proto.GPUInfo{Index: i, Name: "910C", Vendor: "ascend", ArchID: "910C", MemoryTotalBytes: 64 << 30, Healthy: true})
	}
	if err := r.st.UpdateNodeStatus("au-1", status); err != nil {
		t.Fatal(err)
	}
	node, err := r.st.NodeWithGPUs("au-1")
	if err != nil {
		t.Fatal(err)
	}
	const path = "/models/flash"
	if _, err := r.st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, StorageID: r.st.DefaultLocalStorageID(),
		NodeID: node.ID, State: proto.MFPresent, Path: path, SizeBytes: model.WeightBytes, Revision: model.Revision}); err != nil {
		t.Fatal(err)
	}

	// The form pins devices without setting placement.tp. A 1M context
	// override must not change the fixed startup cost of the 150K recipe.
	const manual = `"placement_mode":"manual","node_uuid":"au-1","placement":{"gpus":[0,15,1,2,3,4,5,6,7,8,9,10,11,12,13,14]}`
	var startup int64
	for _, tc := range []struct {
		placement string
		length    int
	}{{`"placement_mode":"auto"`, 150000}, {manual, 1000000}} {
		body := fmt.Sprintf(`{"name":"flash","served_name":"flash","engine":"vllm","model_id":%d,"template_id":%d,
			"template_spec_source":"upstream","template_spec_name":%q,"scenario":"balanced","target_vendor":"ascend",
			"quick_params":{"data_parallel_size":4,"gpu_memory_utilization":0.9,"max_model_len":%d},"replicas":1,"nnodes":1,%s}`,
			model.ID, templateID, spec.Name, tc.length, tc.placement)
		rec := r.do(r.session, http.MethodPost, "/api/v1/evaluate", body)
		var preview struct {
			OK        bool
			Argv      []string
			Breakdown estimate.Breakdown
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil || rec.Code != http.StatusOK || !preview.OK {
			t.Fatalf("evaluate=%d %s, %v", rec.Code, rec.Body, err)
		}
		b := preview.Breakdown
		if b.TensorParallel != 4 || b.CapacityBytes != 61847529062 || b.StartupFixedBytes <= 0 || b.StartupFixedBytes > b.CapacityBytes ||
			(startup != 0 && startup != b.StartupFixedBytes) {
			t.Fatalf("unexpected memory breakdown %+v, previous startup=%d", b, startup)
		}
		startup = b.StartupFixedBytes
		cmd := strings.Join(preview.Argv, " ")
		for _, want := range []string{"--tensor-parallel-size 4", "--data-parallel-size 4", "--enable-expert-parallel",
			"--engram-config", `"cpu_offload":true`, `"dp_shared_memory":true`, fmt.Sprintf("--max-model-len %d", tc.length)} {
			if !strings.Contains(cmd, want) {
				t.Fatalf("missing %q in %s", want, cmd)
			}
		}
		// An estimate over the budget still rejects automatic placement.
		// A manual selection can accept this risk, but never a missing card.
		lower := strings.Replace(body, `"gpu_memory_utilization":0.9`, `"gpu_memory_utilization":0.65`, 1)
		rec = r.do(r.session, http.MethodPost, "/api/v1/evaluate", lower)
		var verdict struct{ OK *bool }
		if err := json.Unmarshal(rec.Body.Bytes(), &verdict); err != nil || rec.Code != http.StatusOK ||
			verdict.OK == nil || *verdict.OK != (tc.placement == manual) ||
			strings.Contains(rec.Body.String(), "PLANNING_MANUAL_GPU_STARTUP") != (tc.placement == manual) {
			t.Fatalf("lower budget = %d %s", rec.Code, rec.Body)
		}
		if tc.placement != manual {
			continue
		}
		rec = r.do(r.session, http.MethodPost, "/api/v1/evaluate", strings.Replace(body, `[0,15,1,`, `[0,1,`, 1))
		verdict.OK = nil
		if err := json.Unmarshal(rec.Body.Bytes(), &verdict); err != nil || rec.Code != http.StatusOK || verdict.OK == nil || *verdict.OK {
			t.Fatalf("expected refusal for 15 cards, got %d %s", rec.Code, rec.Body)
		}
		dep := r.storedDeployment(t, r.mustCreate(t, body).ID)
		req, layer, _, err := planning.DeploymentLaunch(dep, map[string][]string{nodelabel.KeyNode: {node.UUID}}, node, model, &planning.ModelPaths{Primary: path})
		if err != nil {
			t.Fatal(err)
		}
		req.APIPort, req.Topology.NNodes = 30000, 1
		plan, refusal, err := planning.PlanTemplateLaunch(t.Context(), r.st, network.New(r.st, network.StoreCatalog{Store: r.st}), node, req, layer)
		if err != nil || refusal != nil || !plan.Output.Fits() || len(plan.Output.Result.Plan.GPUIndexes) != 16 ||
			plan.Input.RuntimeWeightBytes != spec.RuntimeWeightBytes || plan.Output.Breakdown.StartupFixedBytes != startup {
			t.Fatalf("restart plan=%+v refusal=%+v err=%v", plan.Output.Result, refusal, err)
		}
	}
}
