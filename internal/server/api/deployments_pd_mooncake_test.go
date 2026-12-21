package api

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/seed"
)

func TestHygonMooncakeImageAdmission(t *testing.T) {
	r := newAutoRig(t, 1)
	if _, err := imagecatalog.SyncSeed(r.st.ImageCatalogRepo()); err != nil {
		t.Fatal(err)
	}
	status := nodeStatusTwoGPUs("au-1", 1)
	status.Sys.GPUVendor = "hygon"
	status.Sys.Framework = "dtk"
	status.Sys.FrameworkVersion = "26.04"
	for i := range status.GPUs {
		status.GPUs[i].Vendor = "hygon"
		status.GPUs[i].Name = "K100_AI"
		status.GPUs[i].ArchID = "k100"
		status.GPUs[i].ComputeCapability = ""
	}
	if err := r.st.UpdateNodeStatus("au-1", status); err != nil {
		t.Fatal(err)
	}

	const modelID = "qwen/qwen3-0.6b"
	catalog, err := seed.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(catalog.Models, func(m inferencecatalog.InferenceModel) bool { return m.ModelID == modelID })
	if index < 0 {
		t.Fatal("missing Qwen3 template")
	}
	rows, err := inferencecatalog.ToFlatStoreModels(inferencecatalog.FlatCatalog{Models: catalog.Models[index : index+1]})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.st.ReconcileInferenceCatalog(rows); err != nil {
		t.Fatal(err)
	}
	template, err := r.st.InferenceModelByModelID(modelID)
	if err != nil {
		t.Fatal(err)
	}
	request := func(image string) string {
		if image != "" {
			image = fmt.Sprintf(`"image":%q,`, image)
		}
		return fmt.Sprintf(`{"name":"hygon-pd","template_id":%d,"template_spec_name":"bf16-vllm-hygon-4cb0dcc8",
			"engine":"vllm",%s"placement":{"pd":{"mode":"vllm-mooncake","roles":{
			"prefill":{"units":[{"node_uuid":"au-1","gpus":[0]}]},
			"decode":{"units":[{"node_uuid":"au-1","gpus":[1]}]}}}}}`, template.ID, image)
	}
	supported := request("gpuworks/gpuworks-runner:dtk26.04-vllm0.21.0-r4")
	if got := r.evaluateBody(t, supported); !got.OK {
		t.Fatalf("Mooncake override rejected: %+v", got.Errors)
	}
	const code = "PD_MOONCAKE_IMAGE_UNSUPPORTED"
	mirror := request("quay.io/gpuworks/gpuworks-runner:dtk26.04-vllm0.18.1-r2")
	if got := r.evaluateBody(t, mirror); got.OK || len(got.Errors) != 1 || got.Errors[0].Code != code {
		t.Errorf("registry alias bypassed Mooncake check: ok=%v errors=%+v", got.OK, got.Errors)
	}
	body := request("")
	if got := r.evaluateBody(t, body); got.OK || len(got.Errors) != 1 || got.Errors[0].Code != code ||
		got.Errors[0].Field != "image" || got.Errors[0].Params["image"] != got.Image || got.Errors[0].Params["mode"] != "vllm-mooncake" {
		t.Errorf("default image: ok=%v image=%s errors=%+v", got.OK, got.Image, got.Errors)
	}
	if rec, _ := r.create(t, body); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), code) {
		t.Fatalf("expected rejection before scheduling: %d %.300s", rec.Code, rec.Body.String())
	}
	created := r.mustCreate(t, supported)
	draft := multiReplicaDraft(t, r, created.ID)
	edit := draft.Deployment
	edit.Image = "quay.io/gpuworks/gpuworks-runner:dtk26.04-vllm0.18.1-r2"
	for _, omitted := range []bool{false, true} {
		if omitted {
			edit.Placement = nil
		}
		rec := r.do(r.session, http.MethodPut, fmt.Sprintf("/api/v1/deployments/%d", created.ID), jsonOf(t, dto.DeploymentEditRequest{Deployment: edit, BaseRevision: draft.Revision, Apply: "none"}))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), code) {
			t.Fatalf("omitted=%t edit: %d %.320s", omitted, rec.Code, rec.Body)
		}
		if after := r.storedDeployment(t, created.ID); after.Image != draft.Deployment.Image {
			t.Fatal("rejected edit changed stored image")
		}
	}
}
