package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestKunlunPCIeDefaultTemplateAdmission(t *testing.T) {
	r := newOfficialCatalogRun(t)
	if _, err := imagecatalog.SyncSeed(r.store.ImageCatalogRepo()); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := inferencecatalog.PackPackage(&archive, os.DirFS("../../../build/inference-templates/kunlun-p800-qwen-parallel/catalog")); err != nil {
		t.Fatal(err)
	}
	if rec := r.do("POST", "/api/v1/inference-templates/import", archive.Bytes()); rec.Code != http.StatusOK {
		t.Fatalf("import %d %s", rec.Code, rec.Body.String())
	}
	const singleNode = "p800-single"
	const multiNode = "p800-multi"
	registerKunlunCatalogNode(t, r.store, singleNode, 0, 1)
	registerKunlunCatalogNode(t, r.store, multiNode, 1, 2)
	model, err := r.store.InferenceModelByModelID("qwen/qwen3.8-27b")
	if err != nil {
		t.Fatal(err)
	}
	const single = "bf16-vllm-kunlun-p800-xre502146"
	t.Run("hardware picker still lists the named multi-card specs", func(t *testing.T) {
		rec := r.do(http.MethodGet, "/api/v1/inference-templates?q=qwen3.8-27b&vendor=kunlunxin&gpu=P800%20PCIe", nil)
		var page dto.InferenceTemplatePage
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil {
			t.Fatalf("hardware picker: %d %.900s", rec.Code, rec.Body.String())
		}
		names := make(map[string]bool)
		for _, item := range page.Items {
			if item.ModelID != model.ModelID {
				continue
			}
			for _, spec := range item.Specs {
				names[spec.Name] = true
			}
		}
		for _, want := range []string{single, "bf16-vllm-kunlun-p800-xre502146-two-node", "bf16-vllm-kunlun-p800-single-node-tp8"} {
			if !names[want] {
				t.Errorf("picker omitted %s: %v", want, names)
			}
		}
	})
	request := func(t *testing.T, name, node string, placement map[string]any) []byte {
		t.Helper()
		fields := map[string]any{
			"name": name, "served_name": name, "node_uuid": node, "template_id": model.ID,
			"engine": "vllm", "scenario": "balanced",
		}
		if placement != nil {
			fields["placement"] = placement
		}
		body, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	assertSpec := func(t *testing.T, body []byte, eligible ...int) {
		t.Helper()
		t.Run("evaluate", func(t *testing.T) {
			rec := r.do(http.MethodPost, "/api/v1/evaluate", body)
			var result struct {
				dto.EvaluateResponse
				Plan scheduler.Result `json:"plan"`
			}
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil || !result.OK || result.TemplateSpecName != single || result.TemplateMatch != "automatic" {
				t.Fatalf("evaluate: %d %.900s", rec.Code, rec.Body.String())
			}
			plan := result.Plan.Plan
			if len(result.RankCommands) != 1 || plan == nil || plan.TP != 1 || len(plan.GPUIndexes) != 1 || !slices.Contains(eligible, plan.GPUIndexes[0]) {
				t.Fatalf("single rank GPU plan: %+v", result.Plan)
			}
			rank := result.RankCommands[0]
			tp, hasTP := deploy.LaunchFlag(rank.Command, "--tensor-parallel-size")
			if (hasTP && tp != "1") || rank.Env["CUDA_VISIBLE_DEVICES"] != "0" {
				t.Fatalf("preview did not resolve a single vLLM rank: %+v", rank)
			}
		})
		t.Run("create", func(t *testing.T) {
			rec := r.do(http.MethodPost, "/api/v1/deployments", body)
			var result dto.Deployment
			if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
				t.Fatalf("create: %d %.900s", rec.Code, rec.Body.String())
			}
			deployment, err := r.store.InTenant(store.DefaultTenantID).Deployment(result.ID)
			if err != nil || deployment.TemplateSpecName != single {
				t.Fatalf("saved deployment: %+v, %v", deployment, err)
			}
		})
	}
	t.Run("single GPU with no TP", func(t *testing.T) {
		assertSpec(t, request(t, "implicit-p800", singleNode, nil), 0)
	})
	oneCard := map[string]any{"tp": 1, "pp": 1}
	t.Run("two GPUs with automatic card selection and TP1", func(t *testing.T) {
		assertSpec(t, request(t, "implicit-p800-tp1", multiNode, oneCard), 0, 1)
	})
	t.Run("two GPUs with no TP", func(t *testing.T) {
		assertSpec(t, request(t, "implicit-p800-two-gpus", multiNode, nil), 0, 1)
	})
	for rank, count := range []int{4, 8} {
		t.Run(fmt.Sprintf("%d GPUs with no TP", count), func(t *testing.T) {
			node := fmt.Sprintf("p800-%d", count)
			registerKunlunCatalogNode(t, r.store, node, rank+2, count)
			indexes := make([]int, count)
			for index := range indexes {
				indexes[index] = index
			}
			assertSpec(t, request(t, node+"-implicit", node, nil), indexes...)
		})
	}
	t.Run("pinned card on a multi-GPU node", func(t *testing.T) {
		assertSpec(t, request(t, "implicit-p800-pinned", multiNode, map[string]any{"tp": 1, "gpus": []int{1}}), 1)
	})
	t.Run("small Qwen implicit single-card admission stays unambiguous after parallel import", func(t *testing.T) {
		small, err := r.store.InferenceModelByModelID("qwen/qwen3-0.6b")
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(map[string]any{
			"name": "implicit-p800-small", "served_name": "implicit-p800-small", "node_uuid": singleNode,
			"template_id": small.ID, "engine": "vllm", "scenario": "balanced",
		})
		if err != nil {
			t.Fatal(err)
		}
		assertSpec(t, body, 0)
	})

	index := slices.IndexFunc(model.Specs, func(spec store.InferenceSpecRow) bool { return spec.Name == single })
	if index < 0 {
		t.Fatal("missing single GPU spec")
	}
	addSpec := func(t *testing.T, name, resolver string) {
		t.Helper()
		duplicate := model.Specs[index]
		duplicate.ID, duplicate.Source, duplicate.Name = 0, "user", name
		duplicate.Placement = ""
		if resolver != "" {
			placement, err := json.Marshal(map[string]string{"language": "starlark", "resolver": resolver})
			if err != nil {
				t.Fatal(err)
			}
			duplicate.Placement = string(placement)
		}
		if err := r.store.UpsertInferenceSpec(&duplicate); err != nil {
			t.Fatal(err)
		}
	}
	assertSpecNameError := func(t *testing.T, body []byte, code, detail string, params map[string]string) {
		t.Helper()
		for _, path := range []string{"/api/v1/evaluate", "/api/v1/deployments"} {
			rec := r.do(http.MethodPost, path, body)
			var refusal struct {
				Code   string            `json:"code"`
				Error  string            `json:"error"`
				Params map[string]string `json:"params"`
			}
			if rec.Code != http.StatusBadRequest || json.Unmarshal(rec.Body.Bytes(), &refusal) != nil ||
				refusal.Code != code || !maps.Equal(refusal.Params, params) ||
				!strings.Contains(refusal.Error, detail) || !strings.Contains(refusal.Error, "request template_spec_name explicitly") {
				t.Errorf("%s: %d %.900s", path, rec.Code, rec.Body.String())
			}
		}
	}
	t.Run("source with a named-only match asks for the spec name", func(t *testing.T) {
		only := model.Specs[index]
		only.ID, only.Source, only.Name = 0, "user", "needs-explicit-name"
		var placement inferencecatalog.Placement
		if err := json.Unmarshal([]byte(only.Placement), &placement); err != nil {
			t.Fatal(err)
		}
		requireName := true
		placement.RequireSpecName = &requireName
		raw, err := json.Marshal(placement)
		if err != nil {
			t.Fatal(err)
		}
		only.Placement = string(raw)
		if err := r.store.UpsertInferenceSpec(&only); err != nil {
			t.Fatal(err)
		}
		body := []byte(fmt.Sprintf(`{"name":"named-only","node_uuid":%q,"template_id":%d,"template_spec_source":"user","engine":"vllm","scenario":"balanced"}`, singleNode, model.ID))
		assertSpecNameError(t, body, messages.ErrorTemplateSpecNameRequired, "requires an explicit name",
			map[string]string{"gpu": "P800 PCIe", "field": "template_spec_name"})
	})
	t.Run("an applicable two-GPU spec keeps unstated TP ambiguous", func(t *testing.T) {
		addSpec(t, "two-card-competitor", "def resolve(gpu):\n    if gpu.count != 2: return reject(\"requires two cards\")\n    return {}\n")
		assertSpecNameError(t, request(t, "ambiguous-unstated-tp", multiNode, nil), "BAD_REQUEST", "multiple equally specific", nil)
	})
	t.Run("a spec on the second physical card also ties", func(t *testing.T) {
		addSpec(t, "second-card-competitor", "def resolve(gpu):\n    if gpu.indexes != [1]: return reject(\"requires GPU index 1\")\n    return {}\n")
		assertSpecNameError(t, request(t, "ambiguous-second-card", multiNode, oneCard), "BAD_REQUEST", "multiple equally specific", nil)
	})
	t.Run("a spec without a placement rule also ties", func(t *testing.T) {
		addSpec(t, "unrestricted-competitor", "")
		assertSpecNameError(t, request(t, "ambiguous-unrestricted", singleNode, nil), "BAD_REQUEST", "multiple equally specific", nil)
	})
}

func TestKunlunPCIeCreateWithRefusedTopologyDoesNotRegisterWeights(t *testing.T) {
	r := newOfficialCatalogRun(t)
	if _, err := imagecatalog.SyncSeed(r.store.ImageCatalogRepo()); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := inferencecatalog.PackPackage(&archive, os.DirFS("../../../build/inference-templates/kunlun-p800-qwen-parallel/catalog")); err != nil {
		t.Fatal(err)
	}
	if rec := r.do("POST", "/api/v1/inference-templates/import", archive.Bytes()); rec.Code != http.StatusOK {
		t.Fatalf("import %d %s", rec.Code, rec.Body.String())
	}
	nodes := []string{"p800-a", "p800-b"}
	for rank, node := range nodes {
		registerKunlunCatalogNode(t, r.store, node, rank, 2)
	}
	attachKunlunTestNetwork(t, r.store, nodes...)
	model, err := r.store.InferenceModelByModelID("qwen/qwen3.8-27b")
	if err != nil {
		t.Fatal(err)
	}
	assertEmpty := func(stage string) {
		t.Helper()
		models, err := r.store.ListModels()
		if err != nil || len(models) != 0 {
			t.Errorf("%s: models=%d, err=%v", stage, len(models), err)
		}
		deployments, err := r.store.InTenant(store.DefaultTenantID).ListDeployments()
		if err != nil || len(deployments) != 0 {
			t.Errorf("%s: deployments=%d, err=%v", stage, len(deployments), err)
		}
	}
	assertEmpty("before requests")
	body, err := json.Marshal(map[string]any{
		"name": "unsupported-pp4", "engine": "vllm", "template_id": model.ID,
		"template_spec_source": "user", "template_spec_name": "bf16-vllm-kunlun-p800-xre502146-two-node",
		"nnodes": 2, "node_uuids": nodes, "placement": map[string]int{"tp": 1, "pp": 4},
		"container_overrides": map[string]any{"env": map[string]string{"BKCL_RDMA_NICS": "rdma0"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Create must be first: evaluate can register the artifact while preparing its preview.
	create := r.do(http.MethodPost, "/api/v1/deployments", body)
	var refusal struct {
		Code   string         `json:"code"`
		Detail string         `json:"error"`
		Params map[string]any `json:"params"`
	}
	if create.Code != http.StatusBadRequest || json.Unmarshal(create.Body.Bytes(), &refusal) != nil ||
		refusal.Code != messages.ErrorDistributedTemplateRejected || refusal.Params["node"] != nodes[0] ||
		!strings.Contains(refusal.Detail, "TP2/PP2") {
		t.Errorf("create: %d %.900s", create.Code, create.Body.String())
	}
	assertEmpty("after create")

	preview := r.do(http.MethodPost, "/api/v1/evaluate", body)
	var evaluation dto.EvaluateResponse
	if preview.Code != http.StatusOK || json.Unmarshal(preview.Body.Bytes(), &evaluation) != nil || evaluation.OK {
		t.Errorf("evaluate: %d %.900s", preview.Code, preview.Body.String())
	}
}
