package app

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/templateexport"
)

func TestTemplateExportRejectsPartialAndMixedBoundCards(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "mixed"}[mixed], func(t *testing.T) {
			f := newTemplateFixture(t)
			mustCreateRow(t, f.st.DB().Model(&store.Instance{}).Where("id = ?", f.instance.ID).Update("gpu_idents", `["GPU-aaa","GPU-bbb"]`).Error)
			node, err := f.st.NodeByID(f.instance.NodeID)
			if err != nil {
				t.Fatal(err)
			}
			if mixed {
				node.GPUs[1].Name = "NVIDIA A100"
			} else {
				node.GPUs = node.GPUs[:1]
			}
			mustCreateRow(t, f.st.DB().Save(node).Error)
			if _, err := f.deployments().TemplateSource(f.deployment.ID, nil); err == nil {
				t.Fatal("accepted incomplete or heterogeneous facts as two identical tested cards")
			}
		})
	}
}

func TestTemplateExportRefusesSavedEditsThatTheInstanceHasNotRun(t *testing.T) {
	for _, field := range []string{"quick", "env", "image"} {
		t.Run(field, func(t *testing.T) {
			f := newTemplateFixture(t)
			read, err := f.st.GetDeployment(f.deployment.ID)
			if err != nil {
				t.Fatal(err)
			}
			next := *read
			switch field {
			case "quick":
				next.QuickParams = `{"max_model_len":8192,"gpu_memory_utilization":0.9}`
			case "env":
				next.ContainerOverrides = `{"env":{"HF_TOKEN":"different"}}`
			case "image":
				next.Image = "different:runner"
			}
			if _, err := f.st.EditDeployment(read, nil, store.DeploymentEdit{Next: &next, Apply: store.EditApplyNone}); err != nil {
				t.Fatal(err)
			}
			_, err = f.deployments().TemplateSource(read.ID, nil)
			assertTemplateReason(t, err, templateexport.ReasonLaunchChanged)
		})
	}
}

func TestTemplateExportRequiresTheImmutableExecutableAndRechecksAfterProbing(t *testing.T) {
	t.Run("missing executable", func(t *testing.T) {
		f := newTemplateFixture(t)
		mustCreateRow(t, f.st.DB().Model(&store.Instance{}).Where("id = ?", f.instance.ID).Update("spec", "").Error)
		_, err := f.deployments().TemplateSource(f.deployment.ID, nil)
		assertTemplateReason(t, err, templateexport.ReasonLaunchMissing)
	})
	t.Run("changed while probing", func(t *testing.T) {
		f := newTemplateFixture(t)
		exporter := catalogTemplates{store: f.st, probe: func(context.Context, uint, string, string, map[string]any) templateexport.ProbeReply {
			f.update(t, "extra_args", "--seed 999")
			return templateexport.ProbeReply{HTTPStatus: 200, InstanceUUID: f.instance.UUID}
		}}
		_, err := exporter.Export(context.Background(), f.deployment.ID, nil, false, true)
		assertTemplateReason(t, err, templateexport.ReasonLaunchChanged)
	})
}

func TestTemplateExportUsesTheExecutedSnapshotAfterCatalogChanges(t *testing.T) {
	f := newTemplateFixture(t)
	const modelID = "allenai/olmo-2-0425-1b-instruct"
	if err := f.st.ReconcileInferenceCatalog([]store.InferenceModel{{ModelID: modelID, Source: "upstream", Specs: []store.InferenceSpecRow{{
		Name: "original", Source: "upstream", Engine: "vllm", Image: "runner:vllm", Quantization: "bf16", GPUs: `{"vendor":"nvidia"}`,
		WeightSources: `[{"provider":"huggingface","repo_id":"original/weights","revision":"` + templateCommit + `"}]`,
	}}}}); err != nil {
		t.Fatal(err)
	}
	row, err := f.st.InferenceModelByModelID(modelID)
	if err != nil {
		t.Fatal(err)
	}
	f.update(t, "template_id", row.ID)
	f.update(t, "template_spec_name", "original")
	f.update(t, "template_spec_source", "upstream")
	f.update(t, "template_snapshot", `{"template_id":1,"unsupported":[{"gpus":{"vendor":"nvidia","name":"^NVIDIA V100$"},"reason":"original rule"}],"model_id":"`+modelID+`","spec_name":"original","spec_source":"upstream","scenario":"balanced","engine":"vllm","image":"runner:vllm","image_sources":["mirror:old"],"quantization":"bf16","weight_provider":"huggingface","weight_repo_id":"original/weights","weight_revision":"`+templateCommit+`","env":{"SERVICE_PORT":"${API_PORT}"},"pre_start_argv":["echo","original"],"api":{"operations":[{"type":"openai.chat","endpoint":"/v1/chat/completions"}]}}`)
	f.persistRuntimeLaunchAt(t, 31001)
	// A later catalog sync may remove/rename that spec and change its launch.
	mustCreateRow(t, f.st.DB().Model(&store.InferenceSpecRow{}).Where("model_id = ?", row.ID).Updates(map[string]any{"name": "replacement", "pre_start_argv": `["echo","changed"]`, "weight_sources": `[{"provider":"huggingface","repo_id":"changed/weights"}]`}).Error)
	mustCreateRow(t, f.st.DB().Model(&store.InferenceModel{}).Where("id = ?", row.ID).Update("unsupported", `[{"gpus":{"vendor":"nvidia","name":"^NVIDIA H20$"},"reason":"changed rule"}]`).Error)
	source, err := f.deployments().TemplateSource(f.deployment.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	out, err := templateexport.Build(source.Input)
	if err != nil {
		t.Fatal(err)
	}
	spec := out.Model.Specs[0]
	if len(out.Model.Unsupported) != 1 || out.Model.Unsupported[0].Reason != "original rule" {
		t.Fatalf("a later catalog replaced the original GPU restrictions: %v", out.Model.Unsupported)
	}
	if spec.Weights.Sources[0].RepoID != "original/weights" || strings.Join(spec.PreStartArgv, " ") != "echo original" {
		t.Fatalf("a later catalog replaced executed facts: %+v", spec)
	}
	if len(spec.ImageSources) != 0 {
		t.Fatalf("unrelated image aliases survived the deployment's image override: %v", spec.ImageSources)
	}
	if spec.Env["SERVICE_PORT"] != "${API_PORT}" {
		t.Fatalf("the old instance's concrete port reached the portable template: %v", spec.Env)
	}
	materialized, err := deploy.Materialize(deploy.MaterializeInput{Engine: spec.Engine, TemplateArgs: spec.Args})
	if err != nil {
		t.Fatal(err)
	}
	engine, err := deploy.SelectEngine(spec.Engine)
	if err != nil {
		t.Fatal(err)
	}
	again, err := deploy.ResolveLaunch(deploy.ResolveLaunchInput{Engine: engine, Image: spec.Image, Params: deploy.Params{ModelPath: "/model", ServedName: "new-model", APIPort: 31002, AssignedGPUs: 1, TensorParallel: 1, Quick: materialized.Quick, TemplateArgs: materialized.TemplateResidual, TemplateEnv: spec.Env}, Entrypoint: spec.Entrypoint, PreStartArgv: spec.PreStartArgv})
	if err != nil {
		t.Fatal(err)
	}
	if again.Env["SERVICE_PORT"] != "31002" {
		t.Fatalf("redeployment retained old port: %v", again.Env)
	}
	if _, err := inferencecatalog.ParseYAML([]byte(out.YAML)); err != nil {
		t.Fatalf("snapshot YAML cannot import: %v", err)
	}
}

func assertTemplateReason(t *testing.T, err error, reason string) {
	t.Helper()
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Params()["reason"] != reason {
		t.Fatalf("error %v, want %s", err, reason)
	}
}

func (f *templateFixture) installSnapshot(t *testing.T, selection deploy.CatalogSelection) {
	t.Helper()
	const modelID = "allenai/olmo-2-0425-1b-instruct"
	if selection.Engine == "" {
		selection.Engine = "vllm"
	}
	selection.ModelID, selection.SpecName, selection.SpecSource, selection.Scenario = modelID, "runtime", "upstream", "balanced"
	selection.Image, selection.WeightProvider, selection.WeightRepoID, selection.WeightRevision, selection.Quantization = f.instance.Image, "huggingface", f.model.SourceID, templateCommit, "bf16"
	if err := f.st.ReconcileInferenceCatalog([]store.InferenceModel{{ModelID: modelID, Source: "upstream", Specs: []store.InferenceSpecRow{{
		Name: "runtime", Source: "upstream", Engine: selection.Engine, Image: selection.Image, Quantization: selection.Quantization, GPUs: `{"vendor":"nvidia"}`,
		WeightSources: `[{"provider":"huggingface","repo_id":"` + f.model.SourceID + `","revision":"` + templateCommit + `"}]`,
	}}}}); err != nil {
		t.Fatal(err)
	}
	row, err := f.st.InferenceModelByModelID(modelID)
	if err != nil {
		t.Fatal(err)
	}
	selection.TemplateID = row.ID
	raw, err := selection.Encode()
	if err != nil {
		t.Fatal(err)
	}
	f.update(t, "engine", selection.Engine)
	f.update(t, "template_id", row.ID)
	f.update(t, "template_spec_name", selection.SpecName)
	f.update(t, "template_spec_source", selection.SpecSource)
	f.update(t, "template_snapshot", string(raw))
}

func TestTemplateExportSupportsAnExecutedCallableWithoutTopologyFlags(t *testing.T) {
	f := newTemplateFixture(t)
	f.installSnapshot(t, deploy.CatalogSelection{Engine: deploy.EngineCallable, Entrypoint: []string{"python3", "serve.py"}, ExtraArgs: []string{"--port", "${API_PORT}", "--model", "${MODEL_PATH}"}})
	f.persistRuntimeLaunch(t)
	exporter := catalogTemplates{store: f.st, probe: func(_ context.Context, _ uint, instance, _ string, _ map[string]any) templateexport.ProbeReply {
		return templateexport.ProbeReply{HTTPStatus: 200, InstanceUUID: instance}
	}}
	out, err := exporter.Export(context.Background(), f.deployment.ID, nil, false, true)
	if err != nil || !out.Verified || !out.Saveable {
		t.Fatalf("executed callable export: %+v %v", out, err)
	}
	parsed, err := inferencecatalog.ParseYAML([]byte(out.YAML))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(parsed.Models[0].Specs[0].Args, " ") != "--port ${API_PORT} --model ${MODEL_PATH} --seed 7" {
		t.Fatalf("callable parameters changed: %s", out.YAML)
	}
}

func TestTemplateExportDoesNotRestoreExplicitlyUnsetEnvironment(t *testing.T) {
	f := newTemplateFixture(t)
	f.installSnapshot(t, deploy.CatalogSelection{Env: map[string]string{"REMOVED": "template-value", "SERVICE_PORT": "${API_PORT}"}})
	f.update(t, "container_overrides", `{"env":{"HF_TOKEN":"secret"},"env_unset":["REMOVED"]}`)
	f.persistRuntimeLaunchAt(t, 31001)
	source, err := f.deployments().TemplateSource(f.deployment.ID, []string{"REMOVED"})
	if err != nil {
		t.Fatal(err)
	}
	out, err := templateexport.Build(source.Input)
	if err != nil {
		t.Fatal(err)
	}
	if _, present := out.Model.Specs[0].Env["REMOVED"]; present {
		t.Fatalf("an explicitly unset variable returned: %v", out.Model.Specs[0].Env)
	}
	if out.Model.Specs[0].Env["SERVICE_PORT"] != "${API_PORT}" {
		t.Fatal("remaining env lost its portable expression")
	}
}

func TestTemplateExportUsesCapturedTensorParallelismRatherThanGPUCount(t *testing.T) {
	f := newTemplateFixture(t)
	f.update(t, "quick_params", `{"max_model_len":4096,"gpu_memory_utilization":0.9,"data_parallel_size":2}`)
	f.persistAllocatedRuntimeLaunch(t, 30000, []int{0, 1}, parallelism.Spec{TP: 1, PP: 1, NNodes: 1})
	source, err := f.deployments().TemplateSource(f.deployment.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if source.Input.GPUCount != 2 {
		t.Fatalf("card count %d", source.Input.GPUCount)
	}
	var actual struct {
		Launch struct{ Entrypoint, Argv []string } `json:"launch"`
	}
	if err := json.Unmarshal([]byte(f.instance.DesiredStateJSON), &actual); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(append(actual.Launch.Entrypoint, actual.Launch.Argv...), " "), "--tensor-parallel-size 1") {
		t.Fatal("fixture did not exercise different TP and assigned-GPU counts")
	}
}

func TestTemplateExportKeepsUnsetTemplateDefaultsOutWhenUserEnvIsExcluded(t *testing.T) {
	f := newTemplateFixture(t)
	f.installSnapshot(t, deploy.CatalogSelection{Env: map[string]string{"REPLACED": "old-template-default"}})
	f.update(t, "container_overrides", `{"env_unset":["REPLACED"],"env":{"REPLACED":"new-user-value"}}`)
	f.persistRuntimeLaunch(t)
	for _, include := range [][]string{nil, {"REPLACED"}} {
		source, err := f.deployments().TemplateSource(f.deployment.ID, include)
		if err != nil {
			t.Fatal(err)
		}
		out, err := templateexport.Build(source.Input)
		if err != nil {
			t.Fatal(err)
		}
		value, present := out.Model.Specs[0].Env["REPLACED"]
		if len(include) == 0 && present {
			t.Fatalf("excluding user env restored an unset, untested template value: %q", value)
		}
		if len(include) > 0 && value != "new-user-value" {
			t.Fatalf("explicit user opt-in did not preserve the executed replacement: %q", value)
		}
	}
}

func TestTemplateExportRejectsChecksFromAnotherReplica(t *testing.T) {
	f := newTemplateFixture(t)
	exporter := catalogTemplates{store: f.st, probe: func(context.Context, uint, string, string, map[string]any) templateexport.ProbeReply {
		return templateexport.ProbeReply{HTTPStatus: 200, InstanceUUID: "another-replica"}
	}}
	out, err := exporter.Export(context.Background(), f.deployment.ID, nil, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if out.Verified || out.Saveable {
		t.Fatal("another replica verified the selected instance's hardware and weights")
	}
}

// An alias-less instance keeps the executable it was launched with. One
// launched before alias-less launches were named after the model mount, or on
// a host agent without proto.CapLaunchNameVerbatim, carries no
// --served-model-name; the export must re-plan with that naming instead of
// reporting a launch change.
func TestTemplateExportAcceptsAliasLessInstancesWhicheverWayTheyWereNamed(t *testing.T) {
	for _, implicit := range []bool{false, true} {
		t.Run(map[bool]string{false: "named after the mount", true: "no served-model-name"}[implicit], func(t *testing.T) {
			f := newTemplateFixture(t)
			f.update(t, "quick_params", `{"served_model_name":"","max_model_len":4096,"gpu_memory_utilization":0.9}`)
			f.implicitServedName = implicit
			f.persistRuntimeLaunch(t)
			instance, err := f.st.InstanceByUUID(f.instance.UUID)
			if err != nil {
				t.Fatal(err)
			}
			desired, err := instance.DesiredState()
			if err != nil {
				t.Fatal(err)
			}
			want := map[bool]string{false: "/model", true: ""}[implicit]
			if got := deploy.ServedModelName(desired.ResolvedLaunch); got != want {
				t.Fatalf("fixture launch names the model %q, want %q: %v", got, want, desired.Argv)
			}
			if _, err := f.deployments().TemplateSource(f.deployment.ID, nil); err != nil {
				t.Fatalf("export refused the instance's own launch: %v", err)
			}
		})
	}
}

// Older launch records may omit default operation fields or the entire API.
// Use the same snapshots and gateway replies as the regular export tests.
func TestTemplateExportResolvesLegacyAPIBeforeProbing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		launched string
		selected string
		want     string
	}{
		{name: "launch overrides template defaults", launched: `{"operations":[{"type":"openai.chat"}]}`,
			selected: `{"operations":[{"type":"openai.completions","request_defaults":{"temperature":0.2}}],"metrics":{"endpoint":"/custom-metrics"}}`, want: "/v1/chat/completions"},
		{name: "pinned spec before model", selected: `{"operations":[{"type":"openai.embeddings"}]}`, want: "/v1/embeddings"},
		{name: "model when both records omit API", want: "/v1/chat/completions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTemplateFixture(t)
			f.installSnapshot(t, deploy.CatalogSelection{APIContract: json.RawMessage(tc.selected)})
			f.persistRuntimeLaunch(t)
			desired, err := f.instance.DesiredState()
			mustCreateRow(t, err)
			desired.APIContract = json.RawMessage(tc.launched)
			if tc.launched == "" {
				desired.APIContract = nil
			}
			raw, err := json.Marshal(desired)
			mustCreateRow(t, err)
			mustCreateRow(t, f.st.UpdateInstanceDesiredState(f.instance.UUID, string(raw)))
			exporter := catalogTemplates{store: f.st, probe: func(_ context.Context, _ uint, id, path string, _ map[string]any) templateexport.ProbeReply {
				if id != f.instance.UUID || path != tc.want {
					t.Fatalf("unexpected probe %s %s", id, path)
				}
				return templateexport.ProbeReply{HTTPStatus: 200, InstanceUUID: id}
			}}
			out, err := exporter.Export(t.Context(), f.deployment.ID, nil, false, true)
			mustCreateRow(t, err)
			catalog, err := inferencecatalog.ParseYAML([]byte(out.YAML))
			mustCreateRow(t, err)
			api := catalog.Models[0].Specs[0].API
			if !out.Saveable || len(out.Checks) != 1 || out.Checks[0].Params.Endpoint != tc.want || api == nil || len(api.Operations) != 1 || api.Operations[0].Endpoint != tc.want {
				t.Fatalf("checks %+v, reimported API %+v", out.Checks, api)
			}
			if tc.launched != "" && (len(api.Operations[0].RequestDefaults) != 0 || api.Metrics == nil || api.Metrics.Endpoint != "/custom-metrics") {
				t.Fatalf("stale request defaults or missing metrics: %+v", api)
			}
		})
	}
}

func TestTemplateExportStreamOptionBelongsToDeclaredImage(t *testing.T) {
	const repo = "localhost:5500/acme/adapter"
	const digest = "@sha256:8010ebbf9540be29dcdf1021784a6dd5528c3619f8fb959f90e964d5509afcdc"
	const declared = repo + ":r2" + digest
	for _, tc := range []struct {
		name, actual string
		same         bool
	}{
		{"original", declared, true}, {"digest-only", repo + digest, true},
		{"different-digest", repo + "@sha256:" + strings.Repeat("0", 64), false},
		{"tag-only", repo + ":r2", false}, {"other-repository", repo + "-other" + digest, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTemplateFixture(t)
			f.instance.Image = tc.actual
			mustCreateRow(t, f.st.DB().Model(&f.instance).Update("image", tc.actual).Error)
			f.update(t, "image", tc.actual)
			selection := deploy.CatalogSelection{TemplateImage: declared, Engine: deploy.EngineCallable, Entrypoint: []string{"python3", "serve.py"}, ExtraArgs: []string{"--port", "${API_PORT}", "--model", "${MODEL_PATH}"}, APIContract: json.RawMessage(`{"chat_continuous_usage_stats":false,"operations":[{"type":"openai.chat"}]}`)}
			if tc.actual != declared {
				selection.DeviatedFields = []string{"image"}
			}
			f.installSnapshot(t, selection)
			f.persistRuntimeLaunch(t)
			exporter := catalogTemplates{store: f.st, probe: func(_ context.Context, _ uint, id, _ string, _ map[string]any) templateexport.ProbeReply {
				return templateexport.ProbeReply{HTTPStatus: 200, InstanceUUID: id}
			}}
			out, err := exporter.Export(context.Background(), f.deployment.ID, nil, false, true)
			if err != nil || !out.Verified || !out.Saveable {
				t.Fatalf("export verified=%t saveable=%t: %v", out.Verified, out.Saveable, err)
			}
			parsed, err := inferencecatalog.ParseYAML([]byte(out.YAML))
			if err != nil {
				t.Fatal(err)
			}
			spec := parsed.Models[0].Specs[0]
			if spec.Image != f.instance.Image || spec.API == nil || len(spec.API.Operations) != 1 || spec.API.Operations[0].Type != "openai.chat" {
				t.Fatalf("reimported image %q API %+v", spec.Image, spec.API)
			}
			option := spec.API.ChatContinuousUsageStats
			if !tc.same && option != nil || tc.same && (option == nil || *option) {
				t.Fatalf("unexpected stream option after reimport: %s", out.YAML)
			}
		})
	}
}

func TestTemplateExportRefusesUnreadableServingAPI(t *testing.T) {
	f := newTemplateFixture(t)
	desired, err := f.instance.DesiredState()
	mustCreateRow(t, err)
	desired.APIContract = json.RawMessage(`{"operations":"not a list"}`)
	raw, err := json.Marshal(desired)
	mustCreateRow(t, err)
	mustCreateRow(t, f.st.UpdateInstanceDesiredState(f.instance.UUID, string(raw)))
	exporter := catalogTemplates{store: f.st, probe: func(context.Context, uint, string, string, map[string]any) templateexport.ProbeReply {
		t.Fatal("probed a malformed launch contract")
		return templateexport.ProbeReply{}
	}}
	if out, err := exporter.Export(t.Context(), f.deployment.ID, nil, false, true); err == nil || out.Saveable || len(out.YAML) != 0 {
		t.Fatalf("malformed launch contract: saveable=%v, err=%v", out.Saveable, err)
	}
}

// A caller who may not edit the deployment gets a template env value only while
// the catalog's own spec, read from the store, has the same one and the caller
// may read the catalog.
//
//	go test ./internal/server/app -run '^TestTemplateExportKeepsOnlyEnvValuesTheStoredCatalogShows$' -count=1
func TestTemplateExportKeepsOnlyEnvValuesTheStoredCatalogShows(t *testing.T) {
	const name, value = "RUNTIME_MODE", "from-the-template"
	f := newTemplateFixture(t)
	f.installSnapshot(t, deploy.CatalogSelection{Env: map[string]string{name: value}})
	f.persistRuntimeLaunch(t)
	// A user spec of the same name is another spec: its value decides nothing.
	mustCreateRow(t, f.st.ImportUserInferenceCatalog([]store.InferenceModel{{ModelID: "allenai/olmo-2-0425-1b-instruct", Source: "user", Specs: []store.InferenceSpecRow{{
		Name: "runtime", Source: "user", Engine: "vllm", Image: f.instance.Image, Quantization: "bf16", GPUs: `{"vendor":"nvidia"}`, Env: `{"RUNTIME_MODE":"from-the-user-spec"}`,
		WeightSources: `[{"provider":"huggingface","repo_id":"` + f.model.SourceID + `","revision":"` + templateCommit + `"}]`,
	}}}}, false))
	exporter := catalogTemplates{store: f.st, probe: func(_ context.Context, _ uint, id, _ string, _ map[string]any) templateexport.ProbeReply {
		return templateexport.ProbeReply{HTTPStatus: 200, InstanceUUID: id}
	}}
	for _, tc := range []struct {
		name                   string
		catalog                string
		redact, readsTemplates bool
		want                   string
		saveable               bool
	}{
		{"the catalog has the value", value, true, true, value, true},
		{"the caller may not read the catalog", value, true, false, deploy.RedactedValue, false},
		{"the catalog has another value", "changed-since", true, true, deploy.RedactedValue, false},
		{"an editor", "changed-since", false, false, value, true},
	} {
		env, err := json.Marshal(map[string]string{name: tc.catalog})
		mustCreateRow(t, err)
		updated := f.st.DB().Model(&store.InferenceSpecRow{}).Where("name = ? AND source = ?", "runtime", "upstream").Update("env", string(env))
		if updated.Error != nil || updated.RowsAffected != 1 {
			t.Fatalf("%s: updated %d catalog specs, err %v", tc.name, updated.RowsAffected, updated.Error)
		}
		out, err := exporter.Export(t.Context(), f.deployment.ID, nil, tc.redact, tc.readsTemplates)
		mustCreateRow(t, err)
		catalog, err := inferencecatalog.ParseYAML([]byte(out.YAML))
		mustCreateRow(t, err)
		if got := catalog.Models[0].Specs[0].Env[name]; got != tc.want || out.Saveable != tc.saveable {
			t.Errorf("%s: %s = %q saveable %v, want %q %v", tc.name, name, got, out.Saveable, tc.want, tc.saveable)
		}
		if tc.want != value && strings.Contains(out.YAML+out.Evidence, value) {
			t.Errorf("%s: the export carries the value\n%s", tc.name, out.YAML)
		}
	}
}
