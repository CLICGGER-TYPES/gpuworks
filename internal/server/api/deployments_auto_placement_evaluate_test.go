package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestEvaluateAutoMultiNodeTemplatePlacement(t *testing.T) {
	r := newAutoRig(t, 2)
	const spec = "bf16-vllm-nvidia-general"
	model := store.InferenceModel{ModelID: "org/auto", Source: "upstream", Specs: []store.InferenceSpecRow{{
		Name: spec, Engine: "vllm", Scenario: "balanced", Image: "vllm/vllm-openai:v0.25.1",
		Quantization: "bf16", WeightBytes: 1 << 30, GPUs: `{"vendor":"nvidia","cc":">=8.0"}`,
		WeightSources: `[{"provider":"huggingface","repo_id":"org/auto","revision":"main"}]`,
	}}}
	if err := r.st.ReconcileInferenceCatalog([]store.InferenceModel{model}); err != nil {
		t.Fatal(err)
	}
	template, err := r.st.InferenceModelByModelID(model.ModelID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, placement, code, field string
		dynamic, unregistered        bool
	}{
		{name: "with TP", placement: `,"placement":{"tp":1,"pp":2}`},
		{name: "missing TP", code: ErrorAutoPlacementTPRequired, field: "placement_mode"},
		{name: "insufficient cards", placement: `,"placement":{"tp":8,"pp":2}`, code: ErrorUnitPlacementNone, field: "placement_mode"},
		{name: "TP alone", placement: `,"placement":{"tp":1}`, code: ErrorDistributedParallelIndivisible, field: "placement.pp"},
		{name: "hardware-selected spec succeeds", placement: `,"placement":{"tp":1,"pp":2}`, dynamic: true},
		{name: "hardware-selected spec with TP alone", placement: `,"placement":{"tp":1}`, code: ErrorDistributedParallelIndivisible, field: "placement.pp", dynamic: true},
		{name: "hardware-selected spec with no TP", code: ErrorAutoPlacementTPRequired, field: "placement_mode", dynamic: true},
		{name: "hardware-selected spec with no capacity", placement: `,"placement":{"tp":8,"pp":2}`, code: ErrorUnitPlacementNone, field: "placement_mode", dynamic: true},
		{name: "unregistered weights with no TP", code: ErrorAutoPlacementTPRequired, field: "placement_mode", unregistered: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var specFields string
			if !tc.dynamic {
				specFields = fmt.Sprintf(`,"template_spec_source":"upstream","template_spec_name":%q`, spec)
			}
			modelID, templateID := r.modelID, template.ID
			const unregisteredRepo = "org/unregistered"
			if tc.unregistered {
				unregistered := model
				unregistered.ModelID = unregisteredRepo
				unregistered.Specs = append([]store.InferenceSpecRow(nil), model.Specs...)
				unregistered.Specs[0].WeightSources = `[{"provider":"huggingface","repo_id":"org/unregistered","revision":"main"}]`
				if err := r.st.ReconcileInferenceCatalog([]store.InferenceModel{unregistered}); err != nil {
					t.Fatal(err)
				}
				target, err := r.st.InferenceModelByModelID(unregisteredRepo)
				if err != nil {
					t.Fatal(err)
				}
				modelID, templateID = 0, target.ID
			}
			body := fmt.Sprintf(`{"name":"auto-template","served_name":"auto-template","model_id":%d,"template_id":%d,"target_vendor":"nvidia","nnodes":2,"placement_mode":"auto","quick_params":{"max_model_len":4096}%s%s}`, modelID, templateID, specFields, tc.placement)
			rec := r.do(r.session, http.MethodPost, "/api/v1/evaluate", body)
			var out dto.EvaluateResponse
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
				t.Fatalf("evaluate = %d %s", rec.Code, rec.Body)
			}
			if tc.unregistered {
				models, err := r.st.ListModels(unregisteredRepo)
				if err != nil || len(models) != 0 {
					t.Fatalf("refused evaluation registered a model: count=%d err=%v", len(models), err)
				}
			}
			if tc.code == "" {
				if !out.OK || !out.AutoPlaced || len(out.RankCommands) != 2 || out.Preflight == nil || !out.Preflight.OK || out.Parallelism == nil || out.Parallelism.GPUsPerNode != 1 {
					t.Fatalf("TP=1 should place two ranks and pass preflight: %s", rec.Body)
				}
			} else {
				if out.OK || len(out.Errors) != 1 || out.Errors[0].Code != tc.code || out.Errors[0].Field != tc.field || len(out.RankCommands) != 0 {
					t.Fatalf("wanted a placement error %s and no rank preview: %s", tc.code, rec.Body)
				}
				if !out.AutoPlaced || out.Preflight != nil || out.Plan != nil {
					t.Fatalf("placement refusal should retain auto mode without group checks: %s", rec.Body)
				}
				if tc.code == ErrorDistributedParallelIndivisible {
					want := map[string]any{"tp": float64(1), "pp": float64(1), "nodes": float64(2)}
					if !maps.Equal(out.Errors[0].Params, want) {
						t.Fatalf("expected the degrees and node count: %s", rec.Body)
					}
				}
				wantStatus := http.StatusBadRequest
				if tc.code == ErrorUnitPlacementNone {
					wantStatus = http.StatusConflict
				}
				created := r.do(r.session, http.MethodPost, "/api/v1/deployments", body)
				createCode, _ := errorBody(t, created.Body.String())
				if created.Code != wantStatus || createCode != tc.code {
					t.Fatalf("create = %d %s, want %d %s", created.Code, created.Body, wantStatus, tc.code)
				}
				if tc.code == ErrorUnitPlacementNone && !tc.dynamic && (out.FormValues["tp"] != float64(8) || out.FormValues["pp"] != float64(2)) {
					t.Fatalf("a capacity refusal should keep the entered TP and PP: %s", rec.Body)
				}
			}
			if len(out.EligibleNodes) != 2 {
				t.Fatalf("evaluate lost node eligibility: %s", rec.Body)
			}
			if tc.dynamic && tc.code != "" {
				if out.TemplateMatch != "" || out.TemplateSpecName != "" || out.FormValues != nil {
					t.Fatalf("hardware-dependent defaults should wait for the leader: %s", rec.Body)
				}
				return
			}
			if out.TemplateMatch == "" || out.TemplateSpecName != spec || out.FormValues["max_model_len"] != float64(4096) {
				t.Fatalf("evaluate lost node eligibility, template match or form values: %s", rec.Body)
			}
		})
	}
	if n := r.deployments(t); n != 0 {
		t.Fatalf("refused creates left %d deployments", n)
	}
}

func TestEvaluateRefusedPlacementKeepsNodeEligibility(t *testing.T) {
	r := newAutoRig(t, 3)
	const specName = "review-eligible"
	for _, vendor := range []string{"nvidia", "kunlunxin"} {
		t.Run(vendor, func(t *testing.T) {
			status := nodeStatusTwoGPUs("au-3", 3)
			predicate := `{"vendor":"nvidia","cc":">=8.0"}`
			if vendor == "nvidia" {
				for i := range status.GPUs {
					gpu := &status.GPUs[i]
					gpu.Name, gpu.ArchID, gpu.ComputeCapability = "Tesla V100", "sm_70", "7.0"
				}
			} else {
				predicate = `{"vendor":"kunlunxin"}`
				status.Sys.GPUVendor, status.Sys.Framework = "kunlunxin", "xpu"
				status.Sys.OS, status.Sys.RuntimeDriver = "linux", "docker"
				for i := range status.GPUs {
					gpu := &status.GPUs[i]
					gpu.Vendor, gpu.Name, gpu.ArchID, gpu.ComputeCapability = vendor, "P800 PCIe", "kl3", ""
				}
			}
			if err := r.st.UpdateNodeStatus("au-3", status); err != nil {
				t.Fatal(err)
			}
			spec := store.InferenceSpecRow{
				Name: specName, Engine: "vllm", Scenario: "balanced", Image: "vllm/vllm-openai:v0.25.1",
				Quantization: "bf16", WeightBytes: 1 << 30, GPUs: predicate,
				WeightSources: `[{"provider":"huggingface","repo_id":"org/auto","revision":"main"}]`,
			}
			model := store.InferenceModel{ModelID: "org/auto", Source: "upstream", Specs: []store.InferenceSpecRow{spec}}
			if vendor == "nvidia" {
				other := spec
				other.Name, other.Scenario, other.GPUs = "v100-spec", "throughput", `{"vendor":"nvidia","cc":"7.0"}`
				model.Specs = append(model.Specs, other)
			}
			if err := r.st.ReconcileInferenceCatalog([]store.InferenceModel{model}); err != nil {
				t.Fatal(err)
			}
			template, err := r.st.InferenceModelByModelID(model.ModelID)
			if err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name, spec, pin string
			}{
				{name: "named", spec: specName},
				{name: "hardware-selected"},
				{name: "incompatible pin", spec: specName, pin: `,"node_uuids":["au-3"]`},
			} {
				if tc.pin != "" && vendor != "nvidia" {
					continue
				}
				t.Run(tc.name, func(t *testing.T) {
					body := fmt.Sprintf(`{"model_id":%d,"template_id":%d,"target_vendor":%q,"scenario":"balanced","nnodes":2,"placement_mode":"auto","template_spec_name":%q%s}`, r.modelID, template.ID, vendor, tc.spec, tc.pin)
					rec := r.do(r.session, http.MethodPost, "/api/v1/evaluate", body)
					var out dto.EvaluateResponse
					if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.OK ||
						!slices.ContainsFunc(out.Errors, func(field dto.FieldError) bool { return field.Code == ErrorAutoPlacementTPRequired }) {
						t.Fatalf("evaluate = %d %s", rec.Code, rec.Body)
					}
					index := slices.IndexFunc(out.EligibleNodes, func(node dto.EligibleNode) bool { return node.UUID == "au-3" })
					if index == -1 {
						t.Fatalf("missing candidate: %s", rec.Body)
					}
					node := out.EligibleNodes[index]
					if vendor == "kunlunxin" {
						if !node.Eligible {
							t.Fatalf("P800 should be eligible: %+v", node)
						}
						return
					}
					mismatch := slices.IndexFunc(node.Reasons, func(reason dto.ScheduleReason) bool { return reason.Code == "chip_mismatch" })
					if node.Eligible || mismatch == -1 {
						t.Fatalf("V100 should fail the requested scenario's template predicate: %+v", node)
					}
					if tc.spec == "" {
						params := node.Reasons[mismatch].Params
						specs, ok := params["candidate_specs"].([]any)
						if !ok || !slices.Equal(specs, []any{specName}) || params["predicate"] != nil || params["actual_gpus"] == nil {
							t.Fatalf("expected matching candidate names and reported GPU facts: %v", params)
						}
					}
				})
			}
		})
	}
}

func TestEvaluateAutoDynamicTemplateKeepsNodeRefusals(t *testing.T) {
	const spec = "h100-vllm"
	const oldDriver = "550.144.03"
	for _, tc := range []struct {
		name, image, placement, placementCode, nodeReason string
		useV100                                           bool
	}{
		{
			name: "explicit image with an old driver", image: editFloorRunner,
			placementCode: ErrorAutoPlacementTPRequired, nodeReason: "image_driver_too_old",
		},
		{
			name: "no matching leader with TP", placement: `,"placement":{"tp":2,"pp":1}`,
			placementCode: ErrorUnitPlacementNone, nodeReason: "chip_mismatch", useV100: true,
		},
		{
			name:          "no matching leader without TP",
			placementCode: ErrorAutoPlacementTPRequired, nodeReason: "chip_mismatch", useV100: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newAutoRig(t, 2)
			catalogImage(t, r.st, editFloorRunner, "cuda", "13.0")
			for n := 1; n <= 2; n++ {
				uuid := fmt.Sprintf("au-%d", n)
				if tc.useV100 {
					status := nodeStatusTwoGPUs(uuid, n)
					for i := range status.GPUs {
						gpu := &status.GPUs[i]
						gpu.Name, gpu.ArchID, gpu.ComputeCapability = "Tesla V100", "sm_70", "7.0"
					}
					if err := r.st.UpdateNodeStatus(uuid, status); err != nil {
						t.Fatal(err)
					}
				}
				if err := r.st.DB().Model(&store.Node{}).Where("uuid = ?", uuid).Update("gpu_driver", oldDriver).Error; err != nil {
					t.Fatal(err)
				}
			}
			model := store.InferenceModel{ModelID: "org/auto", Source: "upstream", Specs: []store.InferenceSpecRow{{
				Name: spec, Engine: "vllm", Scenario: "balanced", Image: editFloorRunner,
				Quantization: "bf16", WeightBytes: 1 << 30, GPUs: `{"vendor":"nvidia","cc":">=8.0"}`,
				WeightSources: `[{"provider":"huggingface","repo_id":"org/auto","revision":"main"}]`,
			}}}
			if err := r.st.ReconcileInferenceCatalog([]store.InferenceModel{model}); err != nil {
				t.Fatal(err)
			}
			template, err := r.st.InferenceModelByModelID(model.ModelID)
			if err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf(`{"model_id":%d,"template_id":%d,"target_vendor":"nvidia","image":%q,"nnodes":2,"placement_mode":"auto"%s}`,
				r.modelID, template.ID, tc.image, tc.placement)
			status, raw, resp := autoEvaluate(t, r, body)
			if status != http.StatusOK || resp.OK || !resp.AutoPlaced || len(resp.Errors) != 1 ||
				resp.Errors[0].Field != "placement_mode" || resp.Errors[0].Code != tc.placementCode ||
				len(resp.EligibleNodes) != 2 || resp.Preflight != nil {
				t.Fatalf("expected placement refusal with two node verdicts and no preflight: %d %v", status, raw)
			}
			for _, node := range resp.EligibleNodes {
				index := slices.IndexFunc(node.Reasons, func(reason dto.ScheduleReason) bool { return reason.Code == tc.nodeReason })
				if node.Eligible || index == -1 {
					t.Fatalf("node %s should be ineligible with %s: %+v", node.UUID, tc.nodeReason, node)
				}
				params := node.Reasons[index].Params
				if tc.useV100 {
					specs, ok := params["candidate_specs"].([]any)
					if !ok || !slices.Equal(specs, []any{spec}) {
						t.Fatalf("node %s lost the candidate names: %v", node.UUID, params)
					}
				} else if params["driver"] != oldDriver || params["minimum_driver"] != float64(580) || params["image"] != tc.image {
					t.Fatalf("node %s lost the image driver requirement: %v", node.UUID, params)
				}
			}
		})
	}
}

func TestEvaluateAutoDynamicTemplateUsesAllTriedGroups(t *testing.T) {
	for _, tc := range []struct {
		name, placementCode, field string
		laterDP                    int
	}{
		{"hardware mismatch preserves an earlier split refusal", ErrorDistributedParallelIndivisible, "placement.pp", 0},
		{"a valid split without capacity reports no group", ErrorUnitPlacementNone, "placement_mode", 6},
		{"a later group with a valid split and capacity is placed", "", "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The three-node H100 group is tried before the two-node group.
			// TP1 with the H100 spec's DP1 cannot divide across two nodes.
			r := newAutoRig(t, 5)
			for n := 4; n <= 5; n++ {
				uuid := fmt.Sprintf("au-%d", n)
				status := nodeStatusTwoGPUs(uuid, n)
				for i := range status.GPUs {
					gpu := &status.GPUs[i]
					if tc.laterDP == 0 {
						gpu.Name, gpu.ArchID, gpu.ComputeCapability = "Tesla V100", "sm_70", "7.0"
					} else {
						gpu.Name, gpu.ArchID, gpu.ComputeCapability = "NVIDIA A100", "sm_80", "8.0"
					}
				}
				if err := r.st.UpdateNodeStatus(uuid, status); err != nil {
					t.Fatal(err)
				}
			}
			h100 := store.InferenceSpecRow{
				Name: "h100-dp1", Engine: "vllm", Scenario: "balanced", Image: "vllm/vllm-openai:v0.25.1",
				Quantization: "bf16", WeightBytes: 1 << 30, GPUs: `{"vendor":"nvidia","cc":">=9.0"}`,
				WeightSources: `[{"provider":"huggingface","repo_id":"org/auto","revision":"main"}]`,
			}
			model := store.InferenceModel{ModelID: "org/auto", Source: "upstream", Specs: []store.InferenceSpecRow{h100}}
			if tc.laterDP != 0 {
				a100 := h100
				a100.Name, a100.GPUs = "a100-dp", `{"vendor":"nvidia","name":"A100"}`
				a100.Args = fmt.Sprintf(`["--data-parallel-size","%d"]`, tc.laterDP)
				model.Specs = append(model.Specs, a100)
			}
			if err := r.st.ReconcileInferenceCatalog([]store.InferenceModel{model}); err != nil {
				t.Fatal(err)
			}
			template, err := r.st.InferenceModelByModelID(model.ModelID)
			if err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf(`{"model_id":%d,"template_id":%d,"target_vendor":"nvidia","nnodes":2,"placement_mode":"auto","placement":{"tp":1}}`,
				r.modelID, template.ID)
			status, raw, resp := autoEvaluate(t, r, body)
			if status != http.StatusOK || !resp.AutoPlaced {
				t.Fatalf("expected an automatic evaluation: %d %v", status, raw)
			}
			if tc.placementCode == "" {
				if !resp.OK || resp.TemplateSpecName != "a100-dp" || len(resp.RankCommands) != 2 ||
					resp.RankCommands[0].NodeUUID != "au-4" || resp.RankCommands[1].NodeUUID != "au-5" {
					t.Fatalf("expected the second group: %v", raw)
				}
				return
			}
			if resp.OK || len(resp.Errors) != 1 || resp.Errors[0].Field != tc.field ||
				resp.Errors[0].Code != tc.placementCode || len(resp.EligibleNodes) != 5 || resp.Preflight != nil {
				t.Fatalf("expected %s with node eligibility and no preflight: %v", tc.placementCode, raw)
			}
		})
	}
}

func TestEvaluateAutoMultiNodeKeepsTemplateFailureStatus(t *testing.T) {
	r := newAutoRig(t, 2)
	const spec = "available"
	model := store.InferenceModel{ModelID: "org/auto", Source: "upstream", Specs: []store.InferenceSpecRow{{
		Name: spec, Engine: "vllm", Scenario: "balanced", Image: "vllm/vllm-openai:v0.25.1",
		Quantization: "bf16", WeightBytes: 1 << 30, GPUs: `{"vendor":"nvidia","cc":">=8.0"}`,
		WeightSources: `[{"provider":"huggingface","repo_id":"org/auto","revision":"main"}]`,
	}}}
	if err := r.st.ReconcileInferenceCatalog([]store.InferenceModel{model}); err != nil {
		t.Fatal(err)
	}
	template, err := r.st.InferenceModelByModelID(model.ModelID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, fields string
		status       int
		code         string
		params       map[string]any
		injectRead   bool
	}{
		{
			name: "missing spec", fields: fmt.Sprintf(`"template_id":%d,"template_spec_source":"upstream","template_spec_name":"retired"`, template.ID),
			status: http.StatusBadRequest, code: messages.ErrorInferenceSpecNotFound, params: map[string]any{"source": "upstream", "name": "retired"},
		},
		{
			name: "missing template", fields: `"template_id":999999,"template_spec_name":"available"`,
			status: http.StatusBadRequest, code: messages.ErrorInferenceTemplateNotFound, params: map[string]any{"template_id": float64(999999)},
		},
		{
			name: "no matching filters", fields: fmt.Sprintf(`"template_id":%d,"template_spec_source":"upstream","engine":"vllm","scenario":"unavailable"`, template.ID),
			status: http.StatusBadRequest, code: messages.ErrorInferenceSpecsNoMatch, params: map[string]any{"source": "upstream", "engine": "vllm", "scenario": "unavailable"},
		},
		{
			name: "template read failure", fields: fmt.Sprintf(`"template_id":%d,"template_spec_name":%q`, template.ID, spec),
			status: http.StatusInternalServerError, code: messages.ErrorInternal, injectRead: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.injectRead {
				const hook = "test:template-read-failure"
				query := r.st.DB().Callback().Query()
				if err := query.Before("gorm:query").Register(hook, func(tx *gorm.DB) {
					if tx.Statement.Table == "inference_models" {
						_ = tx.AddError(errors.New("disk I/O error"))
					}
				}); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := query.Remove(hook); err != nil {
						t.Error(err)
					}
				})
			}
			for _, placement := range []string{"", `,"placement":{"tp":1,"pp":2}`} {
				body := fmt.Sprintf(`{"model_id":%d,"target_vendor":"nvidia","nnodes":2,"placement_mode":"auto",%s%s}`, r.modelID, tc.fields, placement)
				rec := r.do(r.session, http.MethodPost, "/api/v1/evaluate", body)
				code, params := errorBody(t, rec.Body.String())
				if rec.Code != tc.status || code != tc.code || !maps.Equal(params, tc.params) {
					t.Errorf("evaluate with placement %q = %d %s, want %d %s %v", placement, rec.Code, rec.Body, tc.status, tc.code, tc.params)
				}
			}
		})
	}
}

func TestEvaluateAutoPDCapacityRefusalStaysAPlacementError(t *testing.T) {
	r := newAutoRig(t, 2)
	r.occupy(t, "au-1", 0, 1)
	r.occupy(t, "au-2", 0, 1)
	body := r.pdAutoBody("pd-none", `{}`, `{}`, "")
	status, _, resp := autoEvaluate(t, r, body)
	if status != http.StatusOK || resp.OK || !resp.AutoPlaced || len(resp.Errors) != 1 ||
		resp.Errors[0].Field != "placement_mode" || resp.Errors[0].Code != ErrorUnitPlacementNone {
		t.Fatalf("expected a PD placement refusal: %d %+v", status, resp)
	}
	if resp.FormValues != nil || resp.PD != nil || resp.Preflight != nil || len(resp.EligibleNodes) != 0 {
		t.Fatalf("a refused PD placement should stop before projecting groups: %+v", resp)
	}
}
