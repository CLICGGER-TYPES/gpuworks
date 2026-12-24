package api

import (
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

func TestPoolingEditExpectedGeneratedTaskArgs(t *testing.T) {
	for _, tc := range []struct {
		name, from, to         string
		ops, afterOps          string
		stored, preview, final string
	}{
		{"task changes", poolingImageNew, poolingImageOld, poolingEmbedOps, poolingRankOps, "--runner pooling", "--task embed", "--task score"},
		{"task appears", poolingImageNew, poolingImageOld, poolingChatOps, poolingEmbedOps, "", "", "--task embed"},
		{"task disappears", poolingImageNew, poolingImageOld, poolingEmbedOps, poolingChatOps, "--runner pooling", "--task embed", ""},
		{"same task", poolingImageOld, poolingImageNew, poolingEmbedOps, poolingRankOps, "--task embed", "--runner pooling", "--runner pooling"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, modelID, id := poolingFixture(t, tc.ops, tc.from, "")
			poolingWantStored(t, h, id, tc.stored, tc.stored)
			draft, _ := getDraft(t, h, id)
			draft.Deployment.Image = tc.to
			edit := dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision}
			status, raw := putEdit(t, h, id, edit, true)
			if status != http.StatusOK {
				t.Fatalf("preview = %d %s", status, raw)
			}
			if tc.preview == "" && decodeMap(t, []byte(raw))["generated_task_args"] != "" {
				t.Fatalf("preview omitted empty generated_task_args: %s", raw)
			}
			plan := decodePlan(t, raw)
			if plan.GeneratedTaskArgs != tc.preview {
				t.Fatalf("preview generated_task_args = %q, want %q", plan.GeneratedTaskArgs, tc.preview)
			}
			if _, err := h.d.Store.SetModelInferenceConfig(modelID, tc.afterOps, ""); err != nil {
				t.Fatal(err)
			}
			edit.ExpectedGeneratedTaskArgs = &plan.GeneratedTaskArgs
			if tc.preview != tc.final {
				status, raw = putEdit(t, h, id, edit, false)
				if status != http.StatusConflict || decodeMap(t, []byte(raw))["code"] != ErrorDeploymentChanged {
					t.Fatalf("stale save = %d %s, want 409 %s", status, raw, ErrorDeploymentChanged)
				}
				poolingWantStored(t, h, id, tc.stored, tc.stored)
				row, err := h.d.Store.GetDeployment(id)
				if err != nil {
					t.Fatal(err)
				}
				if row.Image != tc.from {
					t.Fatalf("stale save stored image %q, want %q", row.Image, tc.from)
				}
				replan := poolingPut(t, h, id, draft, true)
				if replan.GeneratedTaskArgs != tc.final {
					t.Fatalf("re-preview generated_task_args = %q, want %q", replan.GeneratedTaskArgs, tc.final)
				}
				edit.ExpectedGeneratedTaskArgs = &replan.GeneratedTaskArgs
			}
			status, raw = putEdit(t, h, id, edit, false)
			if status != http.StatusOK {
				t.Fatalf("save = %d %s", status, raw)
			}
			poolingWantStored(t, h, id, tc.final, tc.final)
		})
	}
}
