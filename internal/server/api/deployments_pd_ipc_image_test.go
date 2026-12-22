package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"

	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
)

func TestPPUIPCRequiresPatchedImageBeforeCreationAndEdits(t *testing.T) {
	r := newAutoRig(t, 1)
	st, modelID := r.st, r.modelID
	h := &apiHandlers{d: Deps{Store: st}}
	if _, err := imagecatalog.SyncSeed(st.ImageCatalogRepo()); err != nil {
		t.Fatal(err)
	}
	status := nodeStatusTwoGPUs("au-1", 0)
	status.Sys.GPUVendor = "ppu"
	status.Sys.Framework = "hggc"
	status.Sys.FrameworkVersion = "13.0"
	for i := range status.GPUs {
		gpu := &status.GPUs[i]
		gpu.Vendor, gpu.Name, gpu.ArchID, gpu.ComputeCapability = "ppu", "PPU", "", ""
	}
	if err := st.UpdateNodeStatus("au-1", status); err != nil {
		t.Fatal(err)
	}
	body := func(image string) string {
		return fmt.Sprintf(`{"name":"ppu-ipc","model_id":%d,"engine":"sglang","image":%q,"target_vendor":"ppu","placement":{"pd":{"mode":"sglang-ppu-mooncake-ipc","fallback":"fail","roles":{"prefill":{"tp":1,"units":[{"node_uuid":"au-1","gpus":[0]}]},"decode":{"tp":1,"units":[{"node_uuid":"au-1","gpus":[1]}]}}}}}`, modelID, image)
	}
	const unpatched = "swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:hggc13.0-sglang0.5.23-r1"
	const unpatchedR6 = "gpuworks/gpuworks-runner:hggc13.0-sglang0.5.23-r6"
	const code = "PD_IMAGE_UNSUPPORTED"
	for _, tt := range []struct{ name, image, resolved string }{
		{"explicit r1", unpatched, unpatched},
		{"explicit r6", unpatchedR6, unpatchedR6},
		{"automatic", "", unpatchedR6},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request := body(tt.image)
			status, raw := evaluateForFieldErrors(t, h, request)
			if status != http.StatusOK || string(raw["ok"]) != "false" {
				t.Fatalf("evaluate status=%d ok=%s, want a refusal", status, raw["ok"])
			}
			errs := fieldErrorsOf(t, raw)
			if len(errs) != 1 || errs[0].Field != "image" || errs[0].Code != code || errs[0].Params["image"] != tt.resolved || errs[0].Params["mode"] != "sglang-ppu-mooncake-ipc" {
				t.Fatalf("image error = %+v", errs)
			}
			requireCreateRefusalWithoutDeployment(t, h, st, request, code)
		})
	}
	requireCreateRefusalWithoutDeployment(t, h, st, body("quay.io/gpuworks/gpuworks-runner:hggc13.0-sglang0.5.23-r1"), code)
	for _, image := range []string{"gpuworks/gpuworks-runner:hggc13.0-sglang0.5.13-r3", "example.com/custom/sglang:patched"} {
		status, raw := evaluateForFieldErrors(t, h, body(image))
		if status != http.StatusOK || string(raw["ok"]) != "true" {
			t.Errorf("evaluate %s: %d errors=%s", image, status, raw["errors"])
		}
	}

	created := r.mustCreate(t, body("gpuworks/gpuworks-runner:hggc13.0-sglang0.5.13-r3"))
	draft := multiReplicaDraft(t, r, created.ID)
	for _, omit := range []bool{false, true} {
		edit := draft.Deployment
		edit.Image = unpatched
		if omit {
			edit.Placement = nil
		}
		rec := r.do(r.session, http.MethodPut, fmt.Sprintf("/api/v1/deployments/%d", created.ID), jsonOf(t, dto.DeploymentEditRequest{Deployment: edit, BaseRevision: draft.Revision, Apply: "none"}))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), code) {
			t.Fatalf("omitted=%t edit: %d %.320s", omit, rec.Code, rec.Body)
		}
		if after := r.storedDeployment(t, created.ID); after.Image != draft.Deployment.Image {
			t.Fatal("rejected edit changed the saved image")
		}
	}
}
