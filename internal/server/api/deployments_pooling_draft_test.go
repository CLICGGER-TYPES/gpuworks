package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

const (
	poolingEmbedOps = `[{"type":"openai.embeddings"}]`
	poolingChatOps  = `[{"type":"openai.chat"}]`
	poolingRankOps  = `[{"type":"openai.rerank"}]`
	poolingImageNew = "vllm/vllm-openai:v0.30.0"
	poolingImageOld = "vllm/vllm-openai:v0.9.0"
	poolingSGLang   = "lmsysorg/sglang:v0.5.21"
)

func poolingWantFlag(t *testing.T, argv []string, flag, want string) {
	t.Helper()
	if got, _ := flagValue(argv, flag); got != want {
		t.Fatalf("%s = %q in %v, want %q", flag, got, argv, want)
	}
}

func poolingNoFlag(t *testing.T, argv []string, flag string) {
	t.Helper()
	if countFlag(argv, flag) != 0 {
		t.Fatalf("%s present in %v", flag, argv)
	}
}

func poolingWantStored(t *testing.T, h *apiHandlers, id uint, wantExtra, wantGenerated string) []string {
	t.Helper()
	row, err := h.d.Store.GetDeployment(id)
	if err != nil {
		t.Fatal(err)
	}
	if row.ExtraArgs != wantExtra || row.GeneratedTaskArgs != wantGenerated {
		t.Fatalf("stored extra=%q generated=%q, want %q / %q", row.ExtraArgs, row.GeneratedTaskArgs, wantExtra, wantGenerated)
	}
	args, err := deploy.ParseArgsText(row.ExtraArgs)
	if err != nil {
		t.Fatal(err)
	}
	return args
}

func poolingPut(t *testing.T, h *apiHandlers, id uint, draft dto.DeploymentDraft, dryRun bool) dto.DeploymentEditPlan {
	t.Helper()
	status, raw := putEdit(t, h, id, dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision}, dryRun)
	if status != http.StatusOK {
		t.Fatalf("edit dryRun=%v = %d %s", dryRun, status, raw)
	}
	if !dryRun {
		return dto.DeploymentEditPlan{}
	}
	return decodePlan(t, raw)
}

func poolingSave(t *testing.T, h *apiHandlers, id uint, draft dto.DeploymentDraft) {
	t.Helper()
	if plan := poolingPut(t, h, id, draft, true); plan.Restart {
		t.Fatalf("edit marked restart: %+v", plan)
	}
	poolingPut(t, h, id, draft, false)
}

func poolingFixture(t *testing.T, ops, image, extraArgs string) (*apiHandlers, uint, uint) {
	t.Helper()
	h, modelID := engineArgsFixture(t)
	if _, err := h.d.Store.SetModelInferenceConfig(modelID, ops, ""); err != nil {
		t.Fatal(err)
	}
	dep := createTemplateDeployment(t, h, map[string]any{
		"model_id": modelID, "name": "pooling-dep", "served_name": "pooling-dep",
		"node_uuid": "engine-args-node", "engine": "vllm", "image": image,
		"extra_args": extraArgs, "quick_params": map[string]any{"max_model_len": 512},
	})
	return h, modelID, dep.ID
}

func poolingWantTaskChanged(t *testing.T, resp dto.EvaluateResponse, from, to string) {
	t.Helper()
	if w := findWarning(resp, messages.WarningPoolingTaskChanged); w == nil || w.Params["from"] != from || w.Params["to"] != to {
		t.Fatalf("warnings = %+v, want %s from %q to %q", resp.Warnings, messages.WarningPoolingTaskChanged, from, to)
	}
}

func TestPoolingDraftDefaultsFollowImage(t *testing.T) {
	h, _, id := poolingFixture(t, poolingEmbedOps, poolingImageNew, "--revision main")
	launch := poolingWantStored(t, h, id, "--revision main --runner pooling", "--runner pooling")
	poolingWantFlag(t, launch, "--runner", "pooling")
	poolingWantFlag(t, launch, "--revision", "main")
	draft, _ := getDraft(t, h, id)
	if draft.Deployment.ExtraArgs != "--revision main" {
		t.Fatalf("draft extra = %q, want user text only", draft.Deployment.ExtraArgs)
	}

	// Switching engines drops the vLLM flag from preview and stored launch.
	sglang := draft.Deployment
	sglang.Name, sglang.ServedName = "pooling-sglang", "pooling-sglang"
	sglang.Engine, sglang.Image = "sglang", poolingSGLang
	sglangPreview := evaluatePD(t, h, jsonStr(dto.EvaluateRequest{DeployRequest: sglang}))
	if !sglangPreview.OK {
		t.Fatalf("SGLang preview not ok: %+v", sglangPreview.Errors)
	}
	sglangArgv := append(append([]string(nil), sglangPreview.Entrypoint...), sglangPreview.Argv...)
	poolingNoFlag(t, sglangArgv, "--runner")
	poolingWantFlag(t, sglangArgv, "--revision", "main")
	copied := createTemplateDeployment(t, h, decodeMap(t, []byte(jsonStr(sglang))))
	poolingNoFlag(t, poolingWantStored(t, h, copied.ID, "--revision main", ""), "--runner")
	copiedDraft, _ := getDraft(t, h, copied.ID)
	if copiedDraft.Deployment.ExtraArgs != "--revision main" {
		t.Fatalf("SGLang draft extra = %q", copiedDraft.Deployment.ExtraArgs)
	}
	upgrade := copiedDraft.Deployment
	upgrade.Name, upgrade.ServedName = "pooling-sglang-vllm", "pooling-sglang-vllm"
	upgrade.Engine, upgrade.Image = "vllm", poolingImageNew
	poolingWantFlag(t, previewDraftArgs(t, h, 0, upgrade), "--runner", "pooling")

	// The same draft on the old vLLM image gets that image's task dialect.
	older := draft.Deployment
	older.Name, older.ServedName = "pooling-old", "pooling-old"
	older.Image = poolingImageOld
	olderArgv := previewDraftArgs(t, h, 0, older)
	poolingWantFlag(t, olderArgv, "--task", "embed")
	poolingNoFlag(t, olderArgv, "--runner")
	olderCopy := createTemplateDeployment(t, h, decodeMap(t, []byte(jsonStr(older))))
	poolingWantFlag(t, poolingWantStored(t, h, olderCopy.ID, "--revision main --task embed", "--task embed"), "--task", "embed")

	// Editing the original down to the old image replaces the saved suffix.
	editDraft, _ := getDraft(t, h, id)
	editDraft.Deployment.Image = poolingImageOld
	poolingWantFlag(t, previewDraftArgs(t, h, id, editDraft.Deployment), "--task", "embed")
	poolingPut(t, h, id, editDraft, false)
	poolingNoFlag(t, poolingWantStored(t, h, id, "--revision main --task embed", "--task embed"), "--runner")
	if d, _ := getDraft(t, h, id); d.Deployment.ExtraArgs != "--revision main" {
		t.Fatalf("draft after edit = %q, want user text only", d.Deployment.ExtraArgs)
	}
}

func TestPoolingExplicitAndLegacyRowsStayVerbatim(t *testing.T) {
	h, modelID, id := poolingFixture(t, poolingEmbedOps, poolingImageNew, "--runner pooling --revision main")
	const explicit = "--runner pooling --revision main"
	poolingWantStored(t, h, id, explicit, "")
	draft, _ := getDraft(t, h, id)
	if draft.Deployment.ExtraArgs != explicit {
		t.Fatalf("explicit draft = %q, want %q", draft.Deployment.ExtraArgs, explicit)
	}

	// A first switch to SGLang warns and still creates with the explicit text.
	clone := draft.Deployment
	clone.Name, clone.ServedName = "pooling-explicit-sglang", "pooling-explicit-sglang"
	clone.Engine, clone.Image = "sglang", poolingSGLang
	preview := evaluatePD(t, h, jsonStr(dto.EvaluateRequest{DeployRequest: clone}))
	if !preview.OK || !hasWarning(preview, messages.WarningPoolingTaskIncompatible) {
		t.Fatalf("SGLang clone ok=%v warnings=%+v, want %s", preview.OK, preview.Warnings, messages.WarningPoolingTaskIncompatible)
	}
	previewCommand := append(append([]string(nil), preview.Entrypoint...), preview.Argv...)
	poolingWantFlag(t, previewCommand, "--runner", "pooling")
	poolingWantFlag(t, previewCommand, "--revision", "main")
	copied := createTemplateDeployment(t, h, decodeMap(t, []byte(jsonStr(clone))))
	poolingWantStored(t, h, copied.ID, explicit, "")

	// Renaming the saved SGLang deployment needs no reconfirmation or restart.
	same, _ := getDraft(t, h, copied.ID)
	same.Deployment.Name = "pooling-explicit-sglang-renamed"
	samePreview := evaluatePD(t, h, jsonStr(dto.EvaluateRequest{DeployRequest: same.Deployment, DeploymentID: copied.ID}))
	if !samePreview.OK || hasWarning(samePreview, messages.WarningPoolingTaskIncompatible) {
		t.Fatalf("saved SGLang rename ok=%v warnings=%+v, want no %s", samePreview.OK, samePreview.Warnings, messages.WarningPoolingTaskIncompatible)
	}
	sameCommand := append(append([]string(nil), samePreview.Entrypoint...), samePreview.Argv...)
	poolingWantFlag(t, sameCommand, "--runner", "pooling")
	poolingWantFlag(t, sameCommand, "--revision", "main")
	poolingSave(t, h, copied.ID, same)
	poolingWantStored(t, h, copied.ID, explicit, "")

	// Unmarked legacy rows keep their stored text instead of adopting a suffix.
	legacy := h
	legacyDep := createTemplateDeployment(t, h, map[string]any{
		"model_id": modelID, "name": "pooling-legacy-dep", "served_name": "pooling-legacy-dep",
		"node_uuid": "engine-args-node", "engine": "vllm", "image": poolingImageNew,
		"extra_args": "--runner pooling", "quick_params": map[string]any{"max_model_len": 512},
	})
	legacyID := legacyDep.ID
	poolingWantStored(t, legacy, legacyID, "--runner pooling", "")
	if d, _ := getDraft(t, legacy, legacyID); d.Deployment.ExtraArgs != "--runner pooling" {
		t.Fatalf("legacy draft = %q", d.Deployment.ExtraArgs)
	}
}

func TestPoolingVersionDowngradeAndUpgrade(t *testing.T) {
	for _, tc := range []struct{ name, ops, oldTask string }{
		{"embedding", poolingEmbedOps, "embed"},
		{"rerank", poolingRankOps, "score"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, id := poolingFixture(t, tc.ops, poolingImageNew, "")
			poolingWantStored(t, h, id, "--runner pooling", "--runner pooling")
			draft, _ := getDraft(t, h, id)
			draft.Deployment.Image = poolingImageOld
			preview := evaluatePD(t, h, jsonStr(dto.EvaluateRequest{DeployRequest: draft.Deployment, DeploymentID: id}))
			if !preview.OK {
				t.Fatalf("downgrade preview not ok: %+v", preview.Errors)
			}
			poolingWantFlag(t, preview.Argv, "--task", tc.oldTask)
			poolingNoFlag(t, preview.Argv, "--runner")
			poolingWantTaskChanged(t, preview, "--runner pooling", "--task "+tc.oldTask)
			poolingPut(t, h, id, draft, false)
			poolingWantStored(t, h, id, "--task "+tc.oldTask, "--task "+tc.oldTask)
			upgrade, _ := getDraft(t, h, id)
			upgrade.Deployment.Image = poolingImageNew
			preview = evaluatePD(t, h, jsonStr(dto.EvaluateRequest{DeployRequest: upgrade.Deployment, DeploymentID: id}))
			if !preview.OK {
				t.Fatalf("upgrade preview not ok: %+v", preview.Errors)
			}
			poolingWantFlag(t, preview.Argv, "--runner", "pooling")
			poolingWantTaskChanged(t, preview, "--task "+tc.oldTask, "--runner pooling")
			poolingPut(t, h, id, upgrade, false)
			poolingWantStored(t, h, id, "--runner pooling", "--runner pooling")
		})
	}
}

func TestPoolingUnknownImageEditAndClone(t *testing.T) {
	for _, tc := range []struct{ name, ops, from, to, generated string }{
		{"digest", poolingRankOps, poolingImageNew, "vllm/vllm-openai@sha256:" + strings.Repeat("a", 64), "--runner pooling"},
		{"private tag", poolingEmbedOps, poolingImageOld, "registry.local/vllm-openai:prod", "--task embed"},
		{"legacy score", poolingRankOps, poolingImageOld, "vllm/vllm-openai:latest", "--task score"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, id := poolingFixture(t, tc.ops, tc.from, "--revision main")
			draft, _ := getDraft(t, h, id)
			draft.Deployment.Image = tc.to
			preview := evaluatePD(t, h, jsonStr(dto.EvaluateRequest{DeployRequest: draft.Deployment, DeploymentID: id}))
			flag, value, _ := strings.Cut(tc.generated, " ")
			w := findWarning(preview, messages.WarningPoolingTaskUnverified)
			if !preview.OK || w == nil || w.Params["flag"] != flag || w.Severity != messages.SeverityWarning || hasWarning(preview, messages.WarningPoolingTaskChanged) {
				t.Fatalf("edit ok=%v warnings=%+v", preview.OK, preview.Warnings)
			}
			poolingWantFlag(t, preview.Argv, flag, value)
			plan := poolingPut(t, h, id, draft, true)
			if plan.GeneratedTaskArgs != tc.generated {
				t.Fatalf("dry run generated %q, want %q", plan.GeneratedTaskArgs, tc.generated)
			}
			poolingPut(t, h, id, draft, false)
			poolingWantStored(t, h, id, "--revision main "+tc.generated, tc.generated)
			saved, _ := getDraft(t, h, id)
			if saved.Deployment.ExtraArgs != "--revision main" {
				t.Fatalf("generated task leaked into draft: %q", saved.Deployment.ExtraArgs)
			}

			// Clone and create share a request without the source deployment.
			clone := saved.Deployment
			clone.Name, clone.ServedName = "pooling-copy", "pooling-copy"
			p := evaluatePD(t, h, jsonStr(dto.EvaluateRequest{DeployRequest: clone}))
			if !p.OK || !hasWarning(p, messages.WarningPoolingTaskUnselected) || hasWarning(p, messages.WarningPoolingTaskUnverified) {
				t.Fatalf("clone ok=%v warnings=%+v", p.OK, p.Warnings)
			}
			poolingNoFlag(t, p.Argv, "--runner")
			poolingNoFlag(t, p.Argv, "--task")
			copy := createTemplateDeployment(t, h, decodeMap(t, []byte(jsonStr(clone))))
			poolingWantStored(t, h, copy.ID, "--revision main", "")
		})
	}
}

func TestPoolingTaskSourceSwapSameValueSavesWithoutRestart(t *testing.T) {
	for _, tc := range []struct{ name, ops, image, auto string }{
		{"runner", poolingEmbedOps, poolingImageNew, "--runner pooling"},
		{"legacy embed", poolingEmbedOps, poolingImageOld, "--task embed"},
		{"legacy score", poolingRankOps, poolingImageOld, "--task score"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, id := poolingFixture(t, tc.ops, tc.image, "")
			poolingWantStored(t, h, id, tc.auto, tc.auto)
			draft, _ := getDraft(t, h, id)
			draft.Deployment.ExtraArgs = tc.auto
			poolingSave(t, h, id, draft)
			poolingWantStored(t, h, id, tc.auto, "")
			draft, _ = getDraft(t, h, id)
			if draft.Deployment.ExtraArgs != tc.auto {
				t.Fatalf("explicit choice lost: %q", draft.Deployment.ExtraArgs)
			}
			draft.Deployment.ExtraArgs = ""
			poolingSave(t, h, id, draft)
			poolingWantStored(t, h, id, tc.auto, tc.auto)
			if d, _ := getDraft(t, h, id); d.Deployment.ExtraArgs != "" {
				t.Fatalf("automatic choice leaked into draft: %q", d.Deployment.ExtraArgs)
			}
		})
	}
}

func TestPoolingRenameIgnoresModelMetadataChanges(t *testing.T) {
	for _, tc := range []struct{ name, initial, later, want string }{
		{"chat to embed", poolingChatOps, poolingEmbedOps, ""},
		{"embed to chat", poolingEmbedOps, poolingChatOps, "--runner pooling"},
		{"embed unchanged", poolingEmbedOps, poolingEmbedOps, "--runner pooling"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, modelID, id := poolingFixture(t, tc.initial, poolingImageNew, "")
			if _, err := h.d.Store.SetModelInferenceConfig(modelID, tc.later, ""); err != nil {
				t.Fatal(err)
			}
			draft, _ := getDraft(t, h, id)
			draft.Deployment.Name = "pooling-rename"
			poolingSave(t, h, id, draft)
			poolingWantStored(t, h, id, tc.want, tc.want)
			if d, _ := getDraft(t, h, id); d.Deployment.ExtraArgs != "" {
				t.Fatalf("rename leaked suffix into draft: %q", d.Deployment.ExtraArgs)
			}
		})
	}
}

func TestPoolingImageClearAndHistoricalTokens(t *testing.T) {
	t.Run("clear image keeps existing dialect", func(t *testing.T) {
		h, _, id := poolingFixture(t, poolingEmbedOps, poolingImageOld, "")
		poolingWantStored(t, h, id, "--task embed", "--task embed")
		draft, _ := getDraft(t, h, id)
		draft.Deployment.Image = ""
		poolingWantFlag(t, previewDraftArgs(t, h, id, draft.Deployment), "--task", "embed")
		poolingPut(t, h, id, draft, false)
		poolingWantStored(t, h, id, "--task embed", "--task embed")
	})
	t.Run("historical tokens stay exempt", func(t *testing.T) {
		h, _, id := poolingFixture(t, poolingEmbedOps, poolingImageNew, "")
		row, err := h.d.Store.GetDeployment(id)
		if err != nil {
			t.Fatal(err)
		}
		const historical = "--kv-cache-dtype future_dtype --runner pooling"
		if err := h.d.Store.UpdateDeploymentLaunchConfig(id, row.QuickParams, historical, row.CatalogSelectionSnapshot); err != nil {
			t.Fatal(err)
		}
		draft, _ := getDraft(t, h, id)
		if draft.Deployment.ExtraArgs != "--kv-cache-dtype future_dtype" {
			t.Fatalf("historical draft extra = %q", draft.Deployment.ExtraArgs)
		}
		draft.Deployment.Name = "pooling-historical-renamed"
		poolingPut(t, h, id, draft, false)
		poolingWantStored(t, h, id, historical, "--runner pooling")
	})
}

func TestPoolingMultiNodePreviewAndRename(t *testing.T) {
	r := newAutoRig(t, 2)
	if _, err := r.st.SetModelInferenceConfig(r.modelID, poolingEmbedOps, ""); err != nil {
		t.Fatal(err)
	}
	dep := r.mustCreate(t, r.pinnedMultiBody("pooling-multi", ""))
	before := r.storedDeployment(t, dep.ID)
	if before.ExtraArgs != "--runner pooling" || before.GeneratedTaskArgs != "--runner pooling" {
		t.Fatalf("multi stored extra=%q generated=%q", before.ExtraArgs, before.GeneratedTaskArgs)
	}
	draft := r.draft(t, dep.ID)
	draft.Deployment.Name = "pooling-multi-renamed"
	preview := r.evaluateBody(t, jsonOf(t, dto.EvaluateRequest{DeployRequest: draft.Deployment, DeploymentID: dep.ID}))
	if !preview.OK || len(preview.RankCommands) != 2 {
		t.Fatalf("multi preview ok=%v errors=%+v ranks=%d", preview.OK, preview.Errors, len(preview.RankCommands))
	}
	for _, rank := range preview.RankCommands {
		poolingWantFlag(t, rank.Argv, "--runner", "pooling")
	}
	rec := r.do(r.session, http.MethodPut, fmt.Sprintf("/api/v1/deployments/%d", dep.ID), jsonOf(t, dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision}))
	if rec.Code != http.StatusOK {
		t.Fatalf("multi edit = %d %s", rec.Code, rec.Body.String())
	}
	after := r.storedDeployment(t, dep.ID)
	if after.ExtraArgs != "--runner pooling" || after.GeneratedTaskArgs != "--runner pooling" {
		t.Fatalf("multi after extra=%q generated=%q", after.ExtraArgs, after.GeneratedTaskArgs)
	}
	if updated := r.draft(t, dep.ID); updated.Deployment.ExtraArgs != "" {
		t.Fatalf("multi draft extra = %q, want generated suffix hidden", updated.Deployment.ExtraArgs)
	}

	// Unlike a rename, a new image needs the model's current operations
	// to select the task for every rank and for the persisted launch.
	draft = r.draft(t, dep.ID)
	draft.Deployment.Image = poolingImageOld
	preview = r.evaluateBody(t, jsonOf(t, dto.EvaluateRequest{DeployRequest: draft.Deployment, DeploymentID: dep.ID}))
	if !preview.OK || len(preview.RankCommands) != 2 {
		t.Fatalf("downgrade ok=%v errors=%+v ranks=%d", preview.OK, preview.Errors, len(preview.RankCommands))
	}
	for _, rank := range preview.RankCommands {
		poolingWantFlag(t, rank.Argv, "--task", "embed")
		poolingNoFlag(t, rank.Argv, "--runner")
	}
	rec = r.do(r.session, http.MethodPut, fmt.Sprintf("/api/v1/deployments/%d", dep.ID), jsonOf(t, dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision}))
	if rec.Code != http.StatusOK {
		t.Fatalf("multi downgrade = %d %s", rec.Code, rec.Body.String())
	}
	after = r.storedDeployment(t, dep.ID)
	if after.ExtraArgs != "--task embed" || after.GeneratedTaskArgs != "--task embed" {
		t.Fatalf("multi downgrade extra=%q generated=%q", after.ExtraArgs, after.GeneratedTaskArgs)
	}
}

func TestPoolingOmniManualCloneToSGLangWarnsPerFlag(t *testing.T) {
	const handWritten = "--omni --runner pooling --task embed"
	h, _, id := poolingFixture(t, poolingEmbedOps, poolingImageNew, handWritten)
	poolingWantStored(t, h, id, handWritten, "")

	draft, _ := getDraft(t, h, id)
	clone := draft.Deployment
	clone.Name, clone.ServedName = "pooling-omni-sglang", "pooling-omni-sglang"
	clone.Engine, clone.Image = "sglang", poolingSGLang
	preview := evaluatePD(t, h, jsonStr(dto.EvaluateRequest{DeployRequest: clone}))
	if !preview.OK {
		t.Fatalf("SGLang clone preview not ok: %+v", preview.Errors)
	}
	conflicts := map[string]int{}
	for _, w := range preview.Warnings {
		if w.Code != messages.WarningPoolingTaskIncompatible {
			continue
		}
		if w.Severity != messages.SeverityError || w.Params["engine"] != "sglang" {
			t.Fatalf("unexpected conflict warning: %+v", w)
		}
		conflicts[fmt.Sprint(w.Params["flag"])]++
	}
	if len(conflicts) != 2 || conflicts["--runner"] != 1 || conflicts["--task"] != 1 {
		t.Fatalf("conflict flags = %v, warnings = %+v", conflicts, preview.Warnings)
	}
	command := append(append([]string(nil), preview.Entrypoint...), preview.Argv...)
	poolingWantFlag(t, command, "--runner", "pooling")
	poolingWantFlag(t, command, "--task", "embed")
	if countFlag(command, "--omni") != 1 {
		t.Fatalf("preview command = %v, want handwritten --omni", command)
	}

	cloned := createTemplateDeployment(t, h, decodeMap(t, []byte(jsonStr(clone))))
	poolingWantStored(t, h, cloned.ID, handWritten, "")
}
