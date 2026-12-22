package deployment

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestDistributedTemplateTPIsUsedInEvaluationAndCreate(t *testing.T) {
	svc, request := distributedTemplateFixture(t, 8)
	preview, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: request})
	if err != nil || !preview.OK || preview.Parallelism == nil {
		t.Fatalf("evaluate failed: error=%v, errors=%v, warnings=%v", err, preview.Errors, preview.Warnings)
	}
	if p := preview.Parallelism; p.TP != 16 || p.PP != 1 || p.GPUsPerNode != 8 {
		t.Fatalf("evaluate TP=%d PP=%d GPUs/node=%d, want TP16 PP1 and eight GPUs per node", p.TP, p.PP, p.GPUsPerNode)
	}
	if len(preview.RankCommands) != 2 {
		t.Fatalf("evaluate generated %d rank commands", len(preview.RankCommands))
	}
	for index, rank := range preview.RankCommands {
		tp := slices.Index(rank.Argv, "--tensor-parallel-size")
		pp := slices.Index(rank.Argv, "--pipeline-parallel-size")
		if rank.NodeRank != index || tp < 0 || tp == len(rank.Argv)-1 || rank.Argv[tp+1] != "16" ||
			(pp >= 0 && (pp == len(rank.Argv)-1 || rank.Argv[pp+1] != "1")) ||
			slices.Contains(rank.Argv, "--headless") != (index > 0) {
			t.Fatalf("rank %d: %v", index, rank.Argv)
		}
	}
	deployment, err := svc.Create(t.Context(), testCaller, request)
	if err != nil {
		t.Fatal(err)
	}
	var p struct{ TP, PP int }
	if err := json.Unmarshal([]byte(deployment.Placement), &p); err != nil || p.TP != 16 || p.PP != 1 {
		t.Fatalf("stored placement=%s, want TP16 PP1: %v", deployment.Placement, err)
	}
}

func TestDistributedTemplateExpandsDefaultServedNameOnEachRank(t *testing.T) {
	const modelName = "Acme/Deploy-FP8"
	for _, variable := range []string{"GPUWORKS_SERVED_MODEL_NAME", "GPUWORKS_UNKNOWN_LABEL"} {
		t.Run(variable, func(t *testing.T) {
			svc, req := distributedTemplateFixture(t, 8)
			req.Placement = &placement.Document{TP: degree(16), PP: degree(1)}
			updateDistributedTemplate(t, svc, req.TemplateSpecName, "env", fmt.Sprintf(`{"LABEL":"${%s}"}`, variable))
			preview, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: req})
			created, createErr := svc.Create(t.Context(), testCaller, req)
			if variable != "GPUWORKS_SERVED_MODEL_NAME" {
				if err != nil || preview.OK || !strings.Contains(fmt.Sprint(preview.Errors), variable) || created != nil || createErr == nil || !strings.Contains(createErr.Error(), variable) {
					t.Fatalf("unknown variable: preview errors=%+v (%v), create=%v (%v)", preview.Errors, err, created, createErr)
				}
				return
			}
			if err != nil || !preview.OK || len(preview.RankCommands) != 2 {
				t.Fatalf("preview ranks=%d errors=%+v (%v)", len(preview.RankCommands), preview.Errors, err)
			}
			for _, rank := range preview.RankCommands {
				if rank.Env["LABEL"] != modelName || slices.Contains(rank.Argv, "--served-model-name") && slices.Contains(rank.Argv, modelName) {
					t.Fatalf("rank %d label=%q argv=%v", rank.NodeRank, rank.Env["LABEL"], rank.Argv)
				}
			}
			if createErr != nil || created == nil || created.ServedName != modelName {
				t.Fatalf("create=%+v (%v), want served name %q", created, createErr, modelName)
			}
		})
	}
}

func TestDistributedTemplateUsesTheSchedulerGroupForFixedTP(t *testing.T) {
	svc, req := distributedTemplateFixtureWithCards(t, 4, 4)
	result := svc.d.Store.DB().Model(&store.Node{}).Where("uuid IN ?", req.NodeUUIDs).Update("topo_json", `{"FastCliques":[[2,3]]}`)
	if result.Error != nil || result.RowsAffected != 2 {
		t.Fatalf("set topology: rows=%d, err=%v", result.RowsAffected, result.Error)
	}
	setDistributedTemplateResolver(t, svc, req.TemplateSpecName, `
def resolve(gpu):
    if gpu.indexes != [2, 3]:
        return reject("requires the fast pair")
    return {"DISTRIBUTED_TP_SIZE": 4, "PAIR": "2,3"}
`)
	updateDistributedTemplate(t, svc, req.TemplateSpecName, "env", `{"RANK_PAIR":"${PAIR}"}`)
	req.Placement = &placement.Document{TP: degree(4), PP: degree(1)}
	preview, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: req})
	if err != nil || !preview.OK || len(preview.RankCommands) != 2 {
		t.Fatalf("preview ranks=%d errors=%+v (%v)", len(preview.RankCommands), preview.Errors, err)
	}
	for _, rank := range preview.RankCommands {
		if rank.Env["RANK_PAIR"] != "2,3" {
			t.Fatalf("rank %d used %q", rank.NodeRank, rank.Env["RANK_PAIR"])
		}
	}
	created, err := svc.Create(t.Context(), testCaller, req)
	if err != nil {
		t.Fatal(err)
	}
	// Occupancy may delay the fixed deployment. It must not make the
	// preflight infer a different rank group and refuse the queued request.
	for _, uuid := range req.NodeUUIDs {
		node, err := svc.d.Store.NodeByUUID(uuid)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.d.Store.CreateInstance(&store.Instance{
			UUID: "hold-" + uuid, DeploymentID: created.ID, NodeID: node.ID,
			State: proto.InstRunning, GPUIndexes: "[2,3]",
		}); err != nil {
			t.Fatal(err)
		}
	}
	req.Name, req.ServedName = "queued-on-fast-pair", "queued-on-fast-pair"
	if _, err := svc.Create(t.Context(), testCaller, req); err != nil {
		t.Fatalf("fixed layout could not queue behind a busy fast pair: %v", err)
	}
	// A scheduler-preferred pair does not override the user's named cards.
	req.Placement.GPUs = []int{0, 1}
	preview, err = svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: req})
	if err != nil || preview.OK || !slices.ContainsFunc(preview.Errors, func(e dto.FieldError) bool { return e.Code == messages.ErrorDistributedTemplateRejected }) {
		t.Fatalf("preview accepted the wrong pinned pair: %+v (%v)", preview.Errors, err)
	}
	if created, err := svc.Create(t.Context(), testCaller, req); created != nil || !containsProductCode(err, messages.ErrorDistributedTemplateRejected) {
		t.Fatalf("create accepted the wrong pinned pair: %v (%v)", created, err)
	}
}

func TestDistributedTemplateFixedTPRequiresEnoughOwnedCards(t *testing.T) {
	svc, req := distributedTemplateFixtureWithCards(t, 2, 2)
	setDistributedTemplateResolver(t, svc, req.TemplateSpecName, `def resolve(gpu): return {"DISTRIBUTED_TP_SIZE": 4}`)
	req.Placement = &placement.Document{TP: degree(4), PP: degree(1)}
	// Two reports of the same physical card share one stored row. The
	// reported count alone overstates the follower's capacity.
	card := proto.GPUInfo{Index: 0, Name: "Ascend 910B4", Vendor: "ascend", PCIeBDF: "0000:41:00.0", MemoryTotalBytes: 32 << 30, Healthy: true}
	duplicate := card
	duplicate.Index = 1
	if err := svc.d.Store.UpdateNodeStatus("npu-b", proto.NodeStatus{
		Sys:  proto.SysInfo{Hostname: "npu-b", OS: "linux", Arch: "arm64", GPUVendor: "ascend", Framework: "cann", FrameworkVersion: "8.5", RuntimeDriver: "docker"},
		GPUs: []proto.GPUInfo{card, duplicate},
	}); err != nil {
		t.Fatal(err)
	}
	follower, err := svc.d.Store.NodeWithGPUs("npu-b")
	if err != nil || follower.GPUCount != 2 || len(follower.OwnedGPUs()) != 1 {
		t.Fatalf("unexpected follower inventory: %+v (%v)", follower, err)
	}
	preview, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: req})
	if err != nil || preview.OK || !slices.ContainsFunc(preview.Errors, func(e dto.FieldError) bool {
		return e.Code == messages.ErrorDistributedGPUCount && e.Params["node"] == "npu-b" && e.Params["available"] == 1 && e.Params["required"] == 2
	}) {
		t.Fatalf("preview did not report the follower capacity: %+v (%v)", preview.Errors, err)
	}
	if created, err := svc.Create(t.Context(), testCaller, req); created != nil || KindOf(err) != KindInvalid || !containsProductCode(err, messages.ErrorDistributedGPUCount) {
		t.Fatalf("create accepted an undersized follower: %v (%v)", created, err)
	}
}

func TestDistributedTemplateChecksAUniqueRankGroupWithoutASchedulablePlan(t *testing.T) {
	svc, req := distributedTemplateFixtureWithCards(t, 2, 2)
	setDistributedTemplateResolver(t, svc, req.TemplateSpecName, `def resolve(gpu): return {"DISTRIBUTED_TP_SIZE": 8}`)
	result := svc.d.Store.DB().Model(&store.InferenceSpecRow{}).Where("name = ?", req.TemplateSpecName).Updates(map[string]any{
		"weight_bytes": int64(512 << 30), "runtime_weight_bytes": int64(512 << 30),
	})
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("set template weights: rows=%d, err=%v", result.RowsAffected, result.Error)
	}
	req.Placement = &placement.Document{TP: degree(4), PP: degree(1)}
	if created, err := svc.Create(t.Context(), testCaller, req); created != nil || KindOf(err) != KindInvalid || !containsProductCode(err, messages.ErrorDistributedTemplateTPMismatch) {
		t.Fatalf("create let the memory shortfall hide a template TP disagreement: %v (%v)", created, err)
	}
}

func TestDistributedRankLocalTPAllowsExplicitDegrees(t *testing.T) {
	for _, tc := range []struct {
		name          string
		tp, dp, cards int
	}{
		{"cross-node", 16, 1, 8}, {"partial", 4, 1, 2}, {"data-parallel", 4, 4, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, request := distributedTemplateFixture(t, 8)
			setDistributedTemplateResolver(t, svc, request.TemplateSpecName, "def resolve(gpu):\n    return {\"TP_SIZE\": gpu.count}")
			request.Placement = &placement.Document{TP: degree(tc.tp), PP: degree(1)}
			if tc.dp > 1 {
				request.ExtraArgs = fmt.Sprintf("--data-parallel-size %d", tc.dp)
			}
			preview, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: request})
			if err != nil || !preview.OK || preview.Parallelism == nil || preview.Parallelism.TP != tc.tp || preview.Parallelism.GPUsPerNode != tc.cards || len(preview.RankCommands) != 2 {
				t.Fatalf("evaluate %+v: %v", preview, err)
			}
			for _, rank := range preview.RankCommands {
				i := slices.Index(rank.Argv, "--tensor-parallel-size")
				if i < 0 || i+1 >= len(rank.Argv) || rank.Argv[i+1] != fmt.Sprint(tc.tp) {
					t.Fatalf("rank %d: %v", rank.NodeRank, rank.Argv)
				}
			}
			created, err := svc.Create(t.Context(), testCaller, request)
			if err != nil {
				t.Fatal(err)
			}
			var p struct{ TP, PP int }
			if err := json.Unmarshal([]byte(created.Placement), &p); err != nil || p.TP != tc.tp || p.PP != 1 {
				t.Fatalf("stored %s: %v", created.Placement, err)
			}
		})
	}
}

func TestDistributedTemplateTPRefusesInsufficientFollowerCapacity(t *testing.T) {
	svc, request := distributedTemplateFixture(t, 6)
	preview, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: request})
	if err != nil || preview.OK || len(preview.Errors) == 0 || len(preview.RankCommands) != 0 {
		t.Fatalf("expected evaluate to refuse 8+6 cards, got %+v / %v", preview, err)
	}
	if created, err := svc.Create(t.Context(), testCaller, request); created != nil || KindOf(err) != KindInvalid {
		t.Fatalf("expected create to refuse 8+6 cards, got %v / %v", created, err)
	}
}

func TestDistributedTemplateTPRejectsConflictingExplicitPlacement(t *testing.T) {
	svc, request := distributedTemplateFixture(t, 8)
	request.Engine = ""
	request.Placement = &placement.Document{TP: degree(8), PP: degree(2)}
	preview, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: request})
	if err != nil || preview.OK || len(preview.Errors) != 1 ||
		preview.Errors[0].Field != "placement.tp" || preview.Errors[0].Code != messages.ErrorDistributedTemplateTPMismatch || preview.Errors[0].Params["required"] != 16 || preview.Errors[0].Params["actual"] != 8 {
		t.Fatalf("expected a TP field error before launch, got %v / %+v", err, preview.Errors)
	}
	if created, err := svc.Create(t.Context(), testCaller, request); created != nil ||
		KindOf(err) != KindInvalid || !hasProductParams(err, messages.ErrorDistributedTemplateTPMismatch, map[string]any{"required": 16, "actual": 8, "source": "placement"}) {
		t.Fatalf("expected create to reject TP8 before persisting, got %v / %v", created, err)
	}
}

func hasCommandMismatch(errors []dto.FieldError) bool {
	for _, e := range errors {
		if e.Field == "extra_args" && e.Code == messages.ErrorDistributedTemplateTPMismatch && e.Params["source"] == "command" && e.Params["actual"] == 8 && e.Params["required"] == 16 {
			return true
		}
	}
	return false
}

func hasProductParams(err error, code string, want map[string]any) bool {
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Code() != code {
		return false
	}
	return fmt.Sprint(product.Params()) == fmt.Sprint(want)
}

func TestDistributedTemplateTPRejectsConflictingLaunchArgsBeforeCreate(t *testing.T) {
	svc, request := distributedTemplateFixture(t, 8)
	updateDistributedTemplate(t, svc, request.TemplateSpecName, "args", `["--tensor-parallel-size","8","--pipeline-parallel-size","2"]`)

	preview, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: request})
	if err != nil || preview.OK || !hasCommandMismatch(preview.Errors) {
		t.Fatalf("evaluate accepted conflicting flags: %+v / %v", preview.Errors, err)
	}
	created, err := svc.Create(t.Context(), testCaller, request)
	if created != nil || KindOf(err) != KindInvalid || !hasProductParams(err, messages.ErrorDistributedTemplateTPMismatch, map[string]any{"required": 16, "actual": 8, "source": "command"}) {
		t.Fatalf("create did not refuse conflicting flags: %v / %v", created, err)
	}
}

func TestDistributedTemplateTPRejectsFixedCommandsAfterExpansion(t *testing.T) {
	for _, tc := range []struct {
		name         string
		args         string
		conflictText string
	}{
		{"resolver variables", `["--tensor-parallel-size","${ENGINE_TP}","--pipeline-parallel-size","${ENGINE_PP}"]`, ""},
		{"vLLM short flag", `["-tp","8","-pp","2"]`, ""},
		{"TP override alone", `["-tp","8"]`, ""},
		{"conflicting aliases", `["--tensor-parallel-size","16","-tp=8"]`, "conflicting values"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, request := distributedTemplateFixture(t, 8)
			setDistributedTemplateResolver(t, svc, request.TemplateSpecName, `
def resolve(gpu):
    return {"TP_SIZE": 16, "ENGINE_TP": 8, "ENGINE_PP": 2}
`)
			updateDistributedTemplate(t, svc, request.TemplateSpecName, "args", tc.args)
			request.Placement = &placement.Document{TP: degree(16), PP: degree(1)}
			preview, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: request})
			if err != nil || preview.OK || !hasCommandMismatch(preview.Errors) && (tc.conflictText == "" || !strings.Contains(fmt.Sprint(preview.Errors), tc.conflictText)) {
				t.Fatalf("evaluate=%+v, error=%v", preview.Errors, err)
			}
			created, err := svc.Create(t.Context(), testCaller, request)
			if created != nil || KindOf(err) != KindInvalid {
				t.Fatalf("create=%v, error=%v", created, err)
			}
			if tc.conflictText != "" {
				// Malformed topology flags remain plain errors by design; keep
				// checking this path by its stable conflict detail.
				if !strings.Contains(err.Error(), tc.conflictText) {
					t.Fatalf("create error=%v, want %q", err, tc.conflictText)
				}
				return
			}
			if !hasProductParams(err, messages.ErrorDistributedTemplateTPMismatch, map[string]any{"required": 16, "actual": 8, "source": "command"}) {
				t.Fatalf("create error=%v, want command TP mismatch", err)
			}
		})
	}
}

func TestDistributedTemplateTPRejectsFixedCardSets(t *testing.T) {
	svc, request := distributedTemplateFixture(t, 8)
	setDistributedTemplateResolver(t, svc, request.TemplateSpecName, `
def resolve(gpu):
    if gpu.count != 8:
        return reject("Needs eight cards per rank")
    return {"TP_SIZE": 16}
`)
	for _, tc := range []struct {
		placement *placement.Document
		code      string
		params    map[string]any
	}{
		{&placement.Document{TP: degree(8), PP: degree(1)}, messages.ErrorDistributedTemplateRejected, map[string]any{"node": "npu-a", "reason": "Needs eight cards per rank"}},
		{&placement.Document{TP: degree(8), PP: degree(2), GPUs: []int{0, 1, 2, 3}}, messages.ErrorPlacementParallelCardsMismatch, map[string]any{"field": "placement.tp", "tp": 8, "pp": 2, "dp": 1, "gpus": 4, "nnodes": 2, "required": 16, "pinned": 8}},
	} {
		request.Placement = tc.placement
		preview, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: request})
		if err != nil || preview.OK || len(preview.Errors) == 0 || preview.Errors[0].Code != tc.code {
			t.Fatalf("preview %v: %v", preview.Errors, err)
		}
		created, err := svc.Create(t.Context(), testCaller, request)
		if created != nil || KindOf(err) != KindInvalid || !hasProductParams(err, tc.code, tc.params) {
			t.Fatalf("create=%v, error=%v, want %s with %v", created, err, tc.code, tc.params)
		}
	}
}

func TestDistributedTemplateResolverFailureNamesTheTemplate(t *testing.T) {
	for _, fixed := range []bool{true, false} {
		t.Run(fmt.Sprintf("fixed=%t", fixed), func(t *testing.T) {
			svc, req := distributedTemplateFixture(t, 8)
			setDistributedTemplateResolver(t, svc, req.TemplateSpecName, `
def resolve(gpu):
    return {"TP_SIZE": gpu.unknown_property}
`)
			if fixed {
				req.Placement = &placement.Document{TP: degree(16), PP: degree(1)}
			}
			preview, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: req})
			if err != nil || preview.OK || !slices.ContainsFunc(preview.Errors, func(e dto.FieldError) bool {
				return e.Field == "template_spec_name" && e.Code == messages.ErrorDistributedTemplateResolver && e.Params["node"] == "npu-a"
			}) {
				t.Fatalf("preview errors=%+v: %v", preview.Errors, err)
			}
			created, err := svc.Create(t.Context(), testCaller, req)
			if created != nil || KindOf(err) != KindInvalid || !containsProductCode(err, messages.ErrorDistributedTemplateResolver) {
				t.Fatalf("create=%v error=%v", created, err)
			}
		})
	}
}

func TestDistributedTemplateTPRecommendsThreeCardsPerRank(t *testing.T) {
	svc, request := distributedTemplateFixture(t, 8)
	setDistributedTemplateResolver(t, svc, request.TemplateSpecName, `
def resolve(gpu):
    if gpu.count != 3:
        return reject("Needs three cards per rank")
    return {"TP_SIZE": 6}
`)
	preview, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: request})
	if p := preview.Parallelism; err != nil || !preview.OK || p == nil || p.TP != 6 || p.PP != 1 || p.GPUsPerNode != 3 {
		t.Fatalf("evaluate parallelism=%+v, errors=%+v, err=%v", p, preview.Errors, err)
	}
	// Submit the original unset degrees, independently of any preview normalization.
	request.Placement = nil
	created, err := svc.Create(t.Context(), testCaller, request)
	if err != nil {
		t.Fatal(err)
	}
	var stored struct{ TP, PP int }
	if err := json.Unmarshal([]byte(created.Placement), &stored); err != nil || stored.TP != 6 || stored.PP != 1 {
		t.Fatalf("stored placement=%s, want TP6 PP1: %v", created.Placement, err)
	}
}

func TestDistributedTemplateTPRejectsSubsetOfPins(t *testing.T) {
	svc, req := distributedTemplateFixture(t, 8)
	setDistributedTemplateResolver(t, svc, req.TemplateSpecName, "def resolve(gpu):\n    if gpu.count != 3: return reject(\"needs three cards\")\n    return {\"TP_SIZE\":6}")
	req.Placement = &placement.Document{GPUs: []int{0, 1, 2, 3}, PP: degree(1)}
	preview, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: req})
	if err != nil || preview.OK || len(preview.Errors) == 0 || preview.Errors[0].Code != messages.ErrorDistributedTemplateRejected {
		t.Fatalf("preview %+v: %v", preview.Errors, err)
	}
	created, err := svc.Create(t.Context(), testCaller, req)
	if created != nil || !containsProductCode(err, messages.ErrorDistributedTemplateRejected) {
		t.Fatalf("created %v: %v", created, err)
	}
}

func TestDistributedTemplateTPUsesPinnedCardBudget(t *testing.T) {
	svc, request := distributedTemplateFixture(t, 8)
	setDistributedTemplateResolver(t, svc, request.TemplateSpecName, `
def resolve(gpu):
    if gpu.count != 4:
        return reject("Requires four cards per rank")
    return {"TP_SIZE": 8}
`)
	request.Placement = &placement.Document{GPUs: []int{0, 1, 2, 3}, PP: degree(1)}

	preview, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: request})
	if p := preview.Parallelism; err != nil || !preview.OK || p == nil || p.TP != 8 || p.PP != 1 || p.GPUsPerNode != 4 {
		t.Fatalf("evaluate parallelism=%+v errors=%+v err=%v, want TP8 PP1 on four cards per node", p, preview.Errors, err)
	}
	// Evaluate normalizes the placement map. Submit independently with TP omitted.
	request.Placement = &placement.Document{GPUs: []int{0, 1, 2, 3}, PP: degree(1)}
	created, err := svc.Create(t.Context(), testCaller, request)
	if err != nil {
		t.Fatal(err)
	}
	var stored struct{ TP, PP int }
	if err := json.Unmarshal([]byte(created.Placement), &stored); err != nil || stored.TP != 8 || stored.PP != 1 {
		t.Fatalf("stored placement=%s, want TP8 PP1: %v", created.Placement, err)
	}
}

func TestDistributedTemplateTPPrefersSchedulableCards(t *testing.T) {
	svc, request := distributedTemplateFixture(t, 8)
	setDistributedTemplateResolver(t, svc, request.TemplateSpecName, `
def resolve(gpu):
    if gpu.min_memory_gib < 32:
        return {"TP_SIZE": 2}
    return {"TP_SIZE": 4}
`)
	result := svc.d.Store.DB().Model(&store.GPU{}).Where(`"index" IN ?`, []int{0, 1}).Updates(
		map[string]any{"memory_total": int64(16) << 30, "scheduling_stopped": true},
	)
	if result.Error != nil || result.RowsAffected != 4 {
		t.Fatalf("stop GPUs: rows=%d, err=%v", result.RowsAffected, result.Error)
	}

	request.Placement = &placement.Document{TP: degree(4), PP: degree(1)}
	preview, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: request})
	if err != nil || !preview.OK || len(preview.RankCommands) != 2 {
		t.Fatalf("evaluate ranks=%d errors=%+v err=%v", len(preview.RankCommands), preview.Errors, err)
	}
	if _, err := svc.Create(t.Context(), testCaller, request); err != nil {
		t.Fatal(err)
	}
}

func setDistributedTemplateResolver(t *testing.T, svc *Service, name, resolver string) {
	t.Helper()
	encoded, err := json.Marshal(map[string]string{"language": "starlark", "resolver": resolver})
	if err != nil {
		t.Fatal(err)
	}
	updateDistributedTemplate(t, svc, name, "placement", string(encoded))
}

func updateDistributedTemplate(t *testing.T, svc *Service, name, column, value string) {
	t.Helper()
	result := svc.d.Store.DB().Model(&store.InferenceSpecRow{}).Where("name = ?", name).Update(column, value)
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("update template %s: rows=%d, err=%v", column, result.RowsAffected, result.Error)
	}
}

func distributedTemplateFixture(t *testing.T, followerCards int) (*Service, dto.DeployRequest) {
	t.Helper()
	return distributedTemplateFixtureWithCards(t, 8, followerCards)
}

func distributedTemplateFixtureWithCards(t *testing.T, leaderCards, followerCards int) (*Service, dto.DeployRequest) {
	t.Helper()
	st := newAcquisitionStore(t)
	compute, err := st.CreateNetwork(&store.Network{
		Name: "npu", Type: netplan.TypeAcceleratorRDMA,
		Roles: store.EncodeStringList([]string{netplan.RoleCompute}),
	})
	if err != nil {
		t.Fatal(err)
	}
	uuids := []string{"npu-a", "npu-b"}
	for rank, uuid := range uuids {
		node, err := st.RegisterNode(uuid, store.HashToken(uuid), uuid)
		if err != nil {
			t.Fatal(err)
		}
		status := proto.NodeStatus{
			Sys:     proto.SysInfo{Hostname: uuid, OS: "linux", Arch: "arm64", GPUVendor: "ascend", Framework: "cann", FrameworkVersion: "8.5", RuntimeDriver: "docker"},
			Network: testManagement(fmt.Sprintf("192.0.2.%d", rank+1)),
		}
		cards := leaderCards
		if rank == 1 {
			cards = followerCards
		}
		for card := range cards {
			status.GPUs = append(status.GPUs, proto.GPUInfo{
				Index: card, Name: "Ascend 910B4", Vendor: "ascend", MemoryTotalBytes: 32 << 30, Healthy: true,
			})
			status.Network.AcceleratorPorts = append(status.Network.AcceleratorPorts, proto.AcceleratorPort{
				Name: fmt.Sprintf("npu%d", card), Index: card, IP: fmt.Sprintf("198.51.100.%d", rank*8+card+1),
				Netmask: "255.255.255.0", State: "UP",
			})
		}
		if err := st.UpdateNodeStatus(uuid, status); err != nil {
			t.Fatal(err)
		}
		if _, err := st.CreateNetworkAttachment(&store.NetworkAttachment{NetworkID: compute.ID, NodeID: node.ID}); err != nil {
			t.Fatal(err)
		}
	}
	fixture := deploymentFlatFixture()
	fixture.Unsupported = ""
	spec := &fixture.Specs[0]
	spec.Name = "w8a8-vllm-910b4-tp16"
	spec.GPUs = `{"vendor":"ascend","name":"910B4"}`
	spec.Args = `["--max-model-len","1024"]`
	spec.Entrypoint = `["/opt/gpuworks/recipes/glm53-flash-ascend-tp16/launch.sh"]`
	spec.PreStartArgv = ""
	placement, err := json.Marshal(map[string]string{"language": "starlark", "resolver": `
def resolve(gpu):
    if gpu.nnodes != 2 or gpu.min_memory_gib < 32:
        return reject("Requires two nodes with at least 32 GiB per card")
    return {"TP_SIZE": 16}
`})
	if err != nil {
		t.Fatal(err)
	}
	spec.Placement = string(placement)
	if err := st.ReconcileInferenceCatalog([]store.InferenceModel{fixture}); err != nil {
		t.Fatal(err)
	}
	template, err := st.InferenceModelByModelID(fixture.ModelID)
	if err != nil {
		t.Fatal(err)
	}
	return New(Deps{Store: st}), dto.DeployRequest{
		Name: "template-tp16", Engine: "vllm", TemplateID: template.ID, TemplateSpecName: spec.Name,
		NNodes: 2, NodeUUIDs: uuids,
	}
}

func TestDistributedTemplatePreviewDoesNotLeakServedModelNameMarker(t *testing.T) {
	svc, req := distributedTemplateFixture(t, 8)
	req.ServedName = ""
	preview, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: req})
	if err != nil || !preview.OK {
		t.Fatalf("preview ok=%v errors=%v err=%v", preview.OK, preview.Errors, err)
	}
	if _, leaked := preview.EffectiveParams["served_model_name"]; leaked {
		t.Fatalf("effective_params leaked internal served_model_name marker: %v", preview.EffectiveParams)
	}
	if _, leaked := preview.FormValues["served_model_name"]; leaked {
		t.Fatalf("form_values leaked internal served_model_name marker: %v", preview.FormValues)
	}
}

func TestMultiNodeEditPreviewWithInvalidPlacementKeepsStoredTemplateSnapshot(t *testing.T) {
	svc, req := distributedTemplateFixture(t, 8)
	created, err := svc.Create(t.Context(), testCaller, req)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// Replace the live catalog with an unrelated entry so falling back to live
	// template resolution fails instead of reporting the malformed placement field error.
	replacement := deploymentFlatFixture()
	replacement.ModelID = "other/unrelated-model"
	replacement.Specs[0].Name = "other-spec"
	if err := svc.d.Store.ReconcileInferenceCatalog([]store.InferenceModel{replacement}); err != nil {
		t.Fatalf("replace catalog: %v", err)
	}
	editReq := dto.DeployRequest{
		Name:             created.Name,
		ModelID:          created.ModelID,
		TemplateID:       req.TemplateID,
		TemplateSpecName: req.TemplateSpecName,
		NNodes:           2,
		NodeUUIDs:        req.NodeUUIDs,
		Placement:        &placement.Document{GPUs: []int{0, 0}},
	}
	preview, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{
		DeployRequest: editReq,
		DeploymentID:  created.ID,
	})
	if err != nil {
		t.Fatalf("edit preview should report placement field error, not catalog lookup error: %v", err)
	}
	if preview.OK || len(preview.Errors) == 0 || preview.Errors[0].Code != messages.ErrorPlacementGPUDuplicate {
		t.Fatalf("preview errors = %+v, want %s", preview.Errors, messages.ErrorPlacementGPUDuplicate)
	}
}
