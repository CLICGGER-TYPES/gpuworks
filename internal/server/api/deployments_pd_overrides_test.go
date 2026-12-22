package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/seed"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestCreatePDStoresContainerOverrides(t *testing.T) {
	h, modelID, st := pdAPIFixture(t)
	extra := `,"container_overrides":{"env":{"PD_OVERRIDE_TEST":"enabled"},"shm_bytes":4294967296,"docker_args":["--ulimit","nofile=65536:65536"],"extra_mounts":[{"host_path":"/srv/data","container_path":"/data","read_only":true}],"command_mode":"manual","cmd_display":"echo ${GPUWORKS_PD_ROLE}; exec vllm serve /model"}`
	rec := httptest.NewRecorder()
	h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(pdBody(modelID, pdOneEach, extra)))))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	dep, err := st.GetDeployment(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := deploy.DecodeContainerOverrides([]byte(dep.ContainerOverrides))
	if err != nil {
		t.Fatal(err)
	}
	if got.Env["PD_OVERRIDE_TEST"] != "enabled" || got.ShmBytes != 4<<30 || len(got.DockerArgs) != 2 || len(got.ExtraMounts) != 1 || got.CommandMode != "manual" || !strings.Contains(got.CmdDisplay, "${GPUWORKS_PD_ROLE}") {
		t.Fatalf("stored container overrides = %+v", got)
	}
	if got.DockerArgs[0] != "--ulimit" || got.DockerArgs[1] != "nofile=65536:65536" || got.ExtraMounts[0].HostPath != "/srv/data" || got.ExtraMounts[0].ContainerPath != "/data" || !got.ExtraMounts[0].ReadOnly {
		t.Fatalf("stored docker arguments or mount = %+v", got)
	}
}

func TestCreateAutoPDTemplateStoresContainerOverrides(t *testing.T) {
	catalog, err := seed.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		legacyMode, mode, model, vendor, gpu, arch, framework, version string
	}{
		{"sglang-ppu-ipc", "sglang-ppu-mooncake-ipc", "qwen/qwen3-0.6b", "ppu", "PPU-ZW810E", "zw810e", "hggc", "13.0"},
		{"vllm-mooncake", "vllm-mooncake", "qwen/qwen3.5-0.8b", "hygon", "K100_AI", "k100", "dtk", "26.04"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			r := newAutoRig(t, 1)
			status := nodeStatusTwoGPUs("au-1", 1)
			status.Sys.GPUVendor = tc.vendor
			status.Sys.Framework = tc.framework
			status.Sys.FrameworkVersion = tc.version
			for i := range status.GPUs {
				status.GPUs[i].Vendor = tc.vendor
				status.GPUs[i].Name = tc.gpu
				status.GPUs[i].ArchID = tc.arch
				status.GPUs[i].ComputeCapability = ""
			}
			if err := r.st.UpdateNodeStatus("au-1", status); err != nil {
				t.Fatal(err)
			}

			index := slices.IndexFunc(catalog.Models, func(model inferencecatalog.InferenceModel) bool { return model.ModelID == tc.model })
			if index < 0 {
				t.Fatalf("built-in catalog has no model %s", tc.model)
			}
			rows, err := inferencecatalog.ToFlatStoreModels(inferencecatalog.FlatCatalog{Models: catalog.Models[index : index+1]})
			if err != nil {
				t.Fatal(err)
			}
			if err := r.st.ReconcileInferenceCatalog(rows); err != nil {
				t.Fatal(err)
			}
			template, err := r.st.InferenceModelByModelID(tc.model)
			if err != nil {
				t.Fatal(err)
			}
			gpu := chipmatch.ReportedGPU(tc.gpu, tc.vendor, tc.arch, "")
			var matching []store.InferenceSpecRow
			for _, spec := range template.Specs {
				if spec.PDMode != tc.mode || spec.Quantization != "bf16" {
					continue
				}
				predicate, err := chipmatch.DecodePredicate(spec.GPUs)
				if err != nil {
					t.Fatal(err)
				}
				if chipmatch.ValidateSpec(gpu, chipmatch.Spec{Name: spec.Name, GPUs: predicate}, nil) == nil {
					matching = append(matching, spec)
				}
			}
			if len(matching) != 1 {
				t.Fatalf("built-in model %s has %d matching BF16 %s specs for %s, want one", tc.model, len(matching), tc.mode, tc.gpu)
			}
			spec := matching[0]
			var overrides map[string]any
			if err := json.Unmarshal([]byte(`{"env":{"PD_OVERRIDE_TEST":"enabled"},"shm_bytes":4294967296,"docker_args":["--ulimit","nofile=65536:65536"],"extra_mounts":[{"host_path":"/srv/data","container_path":"/data","read_only":true}],"command_mode":"manual","entrypoint_display":"/bin/bash","cmd_display":"echo ${GPUWORKS_PD_ROLE}"}`), &overrides); err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf(`{"name":%q,"template_id":%d,"template_spec_source":%q,"template_spec_name":%q,"engine":%q,"image":%q,"target_vendor":%q,"placement_mode":"auto","placement":{"pd":{"mode":%q,"roles":{"prefill":{"tp":1,"units":[{}]},"decode":{"tp":1,"units":[{}]}}}},"container_overrides":%s}`,
				tc.mode, template.ID, spec.Source, spec.Name, spec.Engine, spec.Image, tc.vendor, tc.legacyMode, jsonOf(t, overrides))
			out := r.mustCreate(t, body)
			dep := r.storedDeployment(t, out.ID)
			if !dep.UnitsAuto {
				t.Fatal("deployment was not stored with automatic placement")
			}
			if dep.TemplateID != template.ID || dep.TemplateSpecName != spec.Name {
				t.Fatalf("stored template = %d/%s, want %d/%s", dep.TemplateID, dep.TemplateSpecName, template.ID, spec.Name)
			}
			for _, role := range []string{"prefill", "decode"} {
				if got := pdNodes(t, out, role); !slices.Equal(got, []string{"au-1"}) {
					t.Fatalf("%s nodes = %v, want one unit on au-1", role, got)
				}
			}
			var stored map[string]any
			if err := json.Unmarshal([]byte(dep.ContainerOverrides), &stored); err != nil {
				t.Fatal(err)
			}
			if got, want := jsonOf(t, stored), jsonOf(t, overrides); got != want {
				t.Fatalf("stored container_overrides = %s, want %s", got, want)
			}
		})
	}
}
