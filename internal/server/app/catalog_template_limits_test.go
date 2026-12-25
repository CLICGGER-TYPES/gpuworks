package app

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/templateexport"
)

// limitsTemplateFixture is a running deployment of a template spec whose
// snapshot is set with snapshot (a migrated one carries the memory limit
// as memory_limit_bytes).
func limitsTemplateFixture(t *testing.T) *templateFixture {
	t.Helper()
	f := newTemplateFixture(t)
	if err := f.st.ReconcileInferenceCatalog([]store.InferenceModel{{
		ModelID: "allenai/olmo-2-0425-1b-instruct", Source: "upstream",
		Specs: []store.InferenceSpecRow{{Name: "bf16-vllm", Source: "upstream", Engine: "vllm", Image: "runner:vllm", Quantization: "bf16",
			GPUs:          `{"vendor":"nvidia"}`,
			WeightSources: `[{"provider":"huggingface","repo_id":"allenai/OLMo-2-0425-1B-Instruct","revision":"` + templateCommit + `"}]`}},
	}}); err != nil {
		t.Fatal(err)
	}
	row, err := f.st.InferenceModelByModelID("allenai/olmo-2-0425-1b-instruct")
	if err != nil {
		t.Fatal(err)
	}
	f.update(t, "template_id", row.ID)
	f.update(t, "template_spec_name", "bf16-vllm")
	f.update(t, "template_spec_source", "upstream")
	return f
}

const limitsSnapshotHead = `{"template_id":1,"spec_name":"bf16-vllm","spec_source":"upstream","quantization":"bf16","weight_provider":"huggingface","weight_repo_id":"allenai/OLMo-2-0425-1B-Instruct","weight_revision":"` + templateCommit + `"`

// A deployment whose template stated --memory in docker args before the
// upgrade, and whose snapshot the upgrade migrated, exports a spec carrying
// the converted memory_limit_bytes (ADR 0121, 2026-12-04 amendment): replayed
// it starts the container under the limit the running instance has, whether
// that instance started before the upgrade (the limit in its docker args) or
// after (the limit as a field). A spec without the value would start it
// unlimited, and the export check refuses it.
func TestTemplateExportCarriesTheMigratedMemoryLimit(t *testing.T) {
	migrated := limitsSnapshotHead + `,"memory_limit_bytes":34359738368}`
	lost := limitsSnapshotHead + `}`
	for _, tc := range []struct {
		name     string
		launched string
	}{
		{"instance started before the upgrade", limitsSnapshotHead + `,"docker_args":["--memory=32g"]}`},
		{"instance started after the upgrade", migrated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := limitsTemplateFixture(t)
			f.update(t, "template_snapshot", tc.launched)
			f.persistRuntimeLaunch(t)
			f.update(t, "template_snapshot", migrated)
			source, err := f.deployments().TemplateSource(f.deployment.ID, nil)
			if err != nil {
				t.Fatalf("export of the migrated deployment: %v", err)
			}
			if spec := source.Input.TemplateSpec; spec == nil || spec.MemoryLimitBytes != 32<<30 || spec.CPULimitMillis != 0 || len(spec.DockerArgs) != 0 {
				t.Fatalf("exported spec = %+v", source.Input.TemplateSpec)
			}
			f.update(t, "template_snapshot", lost)
			_, err = f.deployments().TemplateSource(f.deployment.ID, nil)
			assertTemplateReason(t, err, templateexport.ReasonLaunchChanged)
		})
	}
}
