package deployment

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/manifest"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// An unpinned create has no runtime to judge: the runtime-dependent rules wait
// for the controller, which checks the node it picks.
func TestCreatePreflightWithoutANodeSkipsRuntimeRules(t *testing.T) {
	engine, err := deploy.SelectEngine("vllm")
	if err != nil {
		t.Fatal(err)
	}
	base := deploy.ResolveLaunchInput{
		Engine: engine, Image: "quay.io/ascend/vllm-ascend:v0.30.0rc2-a3", PreStartArgv: []string{"prepare-tool"},
		Params:          deploy.Params{ModelPath: "/model", APIPort: 30000, AssignedGPUs: 1, TensorParallel: 1},
		AllowUnresolved: true,
	}
	imageFor := func(*store.Node) string { return base.Image }
	if err := preflightCreateRuntimes(base, nil, nil, "/model", nil, nil, nil, imageFor, nil, deploy.CatalogSelection{}, nil, nil); err != nil {
		t.Fatalf("unpinned create was refused: %v", err)
	}
	pinned := &store.Node{UUID: "tpl-node", RuntimeDriver: "udocker"}
	err = preflightCreateRuntimes(base, nil, nil, "/model", pinned, nil, nil, imageFor, nil, deploy.CatalogSelection{}, nil, nil)
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Code() != messages.ErrorAscendV1CompatPreStart {
		t.Fatalf("pinned udocker create = %v, want %s", err, messages.ErrorAscendV1CompatPreStart)
	}
	// The request's own image field is empty: the node's resolved image is what
	// decides.
	base.Image = ""
	err = preflightCreateRuntimes(base, nil, nil, "/model", pinned, nil, nil, func(*store.Node) string {
		return "quay.io/ascend/vllm-ascend:v0.30.0rc2-a3"
	}, nil, deploy.CatalogSelection{}, nil, nil)
	if !errors.As(err, &product) || product.Code() != messages.ErrorAscendV1CompatPreStart {
		t.Fatalf("create with a resolved compat image = %v, want %s", err, messages.ErrorAscendV1CompatPreStart)
	}
}

func TestOmniImageFindingAllowsEvaluatedDeployment(t *testing.T) {
	svc, st, req := driverRig(t, "omni", "official", driverNode("omni-node", "580.126.09", "13.0"))
	catalog := deploymentFlatFixture()
	const compatible = "gpuworks/gpuworks-runner:cuda13.0-vllm-omni0.30.0-r4"
	// Read the same manifest an installed server imports, including the
	// compatible template version and the selected plain version.
	seed := imagecatalog.SeedJSON()
	if _, err := imagecatalog.ImportManifest(st.ImageCatalogRepo(), seed); err != nil {
		t.Fatal(err)
	}
	catalog.Specs[0].Image, catalog.Specs[0].Args = compatible, `["--omni"]`
	if err := st.ReconcileInferenceCatalog([]store.InferenceModel{catalog}); err != nil {
		t.Fatal(err)
	}
	req.NodeUUID = "omni-node"
	preset, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: req})
	if err != nil || !preset.OK || preset.Image != compatible || hasWarningCode(preset.Warnings, messages.WarningVLLMOmniMissing) || hasWarningCode(preset.Warnings, messages.WarningVLLMOmniUnverified) {
		t.Fatalf("template default image=%s ok=%v warnings=%v errors=%v: %v", preset.Image, preset.OK, preset.Warnings, preset.Errors, err)
	}
	req.Image = cuda13Runner
	preview, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: req})
	if err != nil {
		t.Fatal(err)
	}
	hasWarning := slices.ContainsFunc(preview.Warnings, func(w messages.Warning) bool {
		return w.Code == messages.WarningVLLMOmniMissing && w.Severity == messages.SeverityError && w.Params["image"] == cuda13Runner
	})
	if !hasWarning || !preview.OK || preview.Image != cuda13Runner || !slices.Contains(preview.Command, "--omni") {
		t.Fatalf("ok=%v errors=%v warnings=%v image=%s cmd=%v", preview.OK, preview.Errors, preview.Warnings, preview.Image, preview.Command)
	}
	created, err := svc.Create(t.Context(), testCaller, req)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := st.InTenant(testCaller.Tenant).Deployment(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Image != cuda13Runner {
		t.Fatalf("stored image %q, want the selected %q", stored.Image, cuda13Runner)
	}

	// A later catalog can change the declaration while this service is running.
	updated, err := manifest.Parse(seed)
	if err != nil {
		t.Fatal(err)
	}
	for _, series := range updated.Series {
		for i := range series.Versions {
			if series.Versions[i].ImageRef == cuda13Runner {
				series.Versions[i].VLLMOmni = new(true)
			}
		}
	}
	updated.CatalogVersion = "updated-omni-declaration"
	updated.SHA256 = manifest.ComputeSHA256(updated)
	body, err := json.Marshal(updated)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := imagecatalog.ImportManifest(st.ImageCatalogRepo(), body); err != nil {
		t.Fatal(err)
	}
	again, err := svc.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: req})
	if err != nil || !again.OK || again.Image != cuda13Runner || hasWarningCode(again.Warnings, messages.WarningVLLMOmniMissing) || hasWarningCode(again.Warnings, messages.WarningVLLMOmniUnverified) {
		t.Fatalf("evaluation after catalog update: %+v, %v", again, err)
	}
}
