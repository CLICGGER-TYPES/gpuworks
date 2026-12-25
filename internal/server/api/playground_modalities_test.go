package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/seed"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/templateexport"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestPlaygroundCatalogRespectsTheRunningReplicasImageLimit(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "playground_image_limit"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, _, _, err := st.EnsureAdmin("admin", "admin-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	node, err := st.RegisterNode("vision-node", store.HashToken("token"), "vision-node")
	if err != nil {
		t.Fatal(err)
	}
	const vision = `["text","image"]`
	catalog, err := seed.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(catalog.Models, func(model inferencecatalog.InferenceModel) bool {
		return model.ModelID == "google/translategemma-27b-it"
	})
	if index < 0 {
		t.Fatal("TranslateGemma 27B is missing from the built-in catalog")
	}
	rows, err := inferencecatalog.ToFlatStoreModels(inferencecatalog.FlatCatalog{Models: catalog.Models[index : index+1]})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ReconcileInferenceCatalog(rows); err != nil {
		t.Fatal(err)
	}
	template, err := st.InferenceModelByModelID("google/translategemma-27b-it")
	if err != nil {
		t.Fatal(err)
	}
	// Exercise save-as and import before checking the saved deployment's wire
	// declaration. The exported profile gets its own name and source.
	specs := catalog.Models[index].Specs
	optimizedIndex := slices.IndexFunc(specs, func(s inferencecatalog.InferenceSpec) bool {
		return s.Name == "bf16-vllm-optimized-vllm-nvidia-general"
	})
	if optimizedIndex < 0 {
		t.Fatal("optimized TranslateGemma profile is missing")
	}
	optimized := specs[optimizedIndex]
	launch, err := deploy.Materialize(deploy.MaterializeInput{Engine: optimized.Engine, TemplateArgs: optimized.Args})
	if err != nil {
		t.Fatal(err)
	}
	saved, err := templateexport.Build(templateexport.Input{
		DeploymentID: 1, DeploymentName: "saved-translation", Engine: optimized.Engine, Image: optimized.Image,
		Template: &catalog.Models[index], TemplateSpec: &optimized, TemplateEnv: optimized.Env,
		Quick: launch.Quick, TemplateArgs: launch.TemplateResidual, GPUCount: 1,
		GPUs: []templateexport.GPUFact{{Name: "Test Card", Vendor: "nvidia", MemoryMiB: 81920}},
	})
	if err != nil {
		t.Fatal(err)
	}
	imported, err := inferencecatalog.ParseYAML([]byte(saved.YAML))
	if err != nil {
		t.Fatal(err)
	}
	userRows, err := inferencecatalog.ToFlatStoreModels(imported)
	if err != nil {
		t.Fatal(err)
	}
	userSpec := userRows[0].Specs[0]
	userSpec.ModelID = template.ID
	if err := st.UpsertInferenceSpec(&userSpec); err != nil {
		t.Fatal(err)
	}
	if userSpec.Source != "user" || userSpec.Name == optimized.Name {
		t.Fatalf("saved spec %s/%s", userSpec.Source, userSpec.Name)
	}
	template.Specs = append(template.Specs, userSpec)
	for _, tc := range []struct {
		name, spec, declared, override, want       string
		snapshotJSON, defaultLimit, customTemplate string
		infomaniak                                 bool
		editTemplate, manual                       bool
		extra                                      []string
	}{
		{name: "google", spec: "bf16-default-vllm-nvidia-general", declared: vision, override: `{"image":1}`, want: `["text","image"]`},
		{name: "saved", infomaniak: true, spec: userSpec.Name, declared: vision, override: `{"image":1}`, want: `["text"]`},
		{name: "saved-vision", infomaniak: true, spec: userSpec.Name, declared: vision, override: `{"image":1}`, customTemplate: "/custom/vision.jinja", want: vision},
		{name: "saved-google", spec: userSpec.Name, declared: vision, override: `{"image":1}`, want: vision},
		{name: "dot-zero", spec: "bf16-default-vllm-nvidia-general", declared: vision, extra: []string{"--limit-mm-per-prompt.image", "0"}, want: `["text"]`},
		{name: "dot-positive", spec: "bf16-default-vllm-nvidia-general", declared: vision, extra: []string{"--limit-mm-per-prompt.image=1"}, want: vision},
		{name: "language-only", spec: "bf16-default-vllm-nvidia-general", declared: `["text","audio","image","video"]`, extra: []string{"--language-model-only"}, want: `["text"]`},
		{name: "optimized", infomaniak: true, spec: "bf16-vllm-optimized-vllm-nvidia-general", declared: vision, want: `["text"]`},
		{name: "optimized-overridden", infomaniak: true, spec: "bf16-vllm-optimized-vllm-nvidia-general", declared: vision, override: `{"image":1}`, want: `["text"]`},
		{name: "google-disabled", spec: "bf16-default-vllm-nvidia-general", declared: vision, override: `{"image":{"count":0}}`, want: `["text"]`},
		{name: "image-only-disabled", declared: `["image"]`, override: `{"image":0}`, want: `[]`},
		{name: "unknown"},
		{name: "unknown-from-catalog", declared: `[]`},
		{name: "legacy", declared: vision, want: `["text","image"]`},
		{name: "undeclared-model-optimized", infomaniak: true, spec: "bf16-vllm-optimized-vllm-nvidia-general", declared: `[]`, override: `{"image":1}`, want: `["text"]`},
		{name: "manual-zero", spec: "bf16-default-vllm-nvidia-general", declared: vision, override: `{"image":0}`, want: `["text"]`, manual: true},
		{name: "edit-catalog", spec: "bf16-default-vllm-nvidia-general", declared: vision, override: `{"image":1}`, want: vision, editTemplate: true},
		{name: "unknown-runtime-zero", declared: `[]`, override: `{"image":0}`, want: `["text","audio","video"]`},
		{name: "unknown-audio", declared: `[]`, override: `{"audio":1,"image":0}`, want: `["text","audio","video"]`},
		{name: "user-default-zero", spec: "bf16-default-vllm-nvidia-general", declared: vision, defaultLimit: `{"image":0}`, override: `{"image":1}`, want: vision},
		{name: "baseline-modelscope", spec: "bf16-vllm-optimized-vllm-nvidia-general", snapshotJSON: "modelscope", declared: vision, override: `{"image":1}`, want: vision},
		{name: "baseline-huggingface", spec: "bf16-vllm-optimized-vllm-nvidia-general", snapshotJSON: "huggingface", declared: vision, override: `{"image":1}`, want: `["text"]`},
		{name: "override-chat-template", infomaniak: true, spec: "bf16-vllm-optimized-vllm-nvidia-general", declared: vision, override: `{"image":1}`, customTemplate: "/custom/vision.jinja", want: vision},
		{name: "declared-audio", declared: `["audio","image"]`, override: `{"image":0}`, want: `["audio"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider, repoID, revision := "modelscope", "acme/"+tc.name, "main"
			if tc.infomaniak {
				provider, repoID, revision = "huggingface", "Infomaniak-AI/vllm-translategemma-27b-it", tc.name
			}
			storedModel, err := st.UpsertModel(&store.Model{
				Source: provider, SourceID: repoID, Revision: revision, Name: tc.name,
				Operations: `[{"type":"openai.chat"}]`, InputModalities: tc.declared,
			})
			if err != nil {
				t.Fatal(err)
			}
			depRow := &store.Deployment{ModelID: storedModel.ID, NodeID: node.ID,
				ServedName: tc.name, State: store.DeployActive, Engine: deploy.EngineVLLM}
			var args []string
			var spec store.InferenceSpecRow
			if tc.spec != "" {
				index := slices.IndexFunc(template.Specs, func(spec store.InferenceSpecRow) bool { return spec.Name == tc.spec })
				if index < 0 {
					t.Fatalf("built-in spec %s is missing", tc.spec)
				}
				spec = template.Specs[index]
				if tc.editTemplate || tc.defaultLimit != "" {
					spec.ID = 0
					spec.Source = "user"
					spec.Name = tc.name
					limit := tc.defaultLimit
					if limit == "" {
						limit = `{"image":1}`
					}
					encoded, err := json.Marshal([]string{"--limit-mm-per-prompt", limit})
					if err != nil {
						t.Fatal(err)
					}
					spec.Args = string(encoded)
					if err := st.UpsertInferenceSpec(&spec); err != nil {
						t.Fatal(err)
					}
				}
				depRow.TemplateID, depRow.TemplateSpecName, depRow.TemplateSpecSource = template.ID, spec.Name, spec.Source
				if err := json.Unmarshal([]byte(spec.Args), &args); err != nil {
					t.Fatal(err)
				}
				snapshot := deployment.SpecCatalogSelection(template, &spec, storedModel)
				encoded, err := snapshot.Encode()
				if err != nil {
					t.Fatal(err)
				}
				depRow.CatalogSelectionSnapshot = string(encoded)
				switch tc.snapshotJSON {
				case "modelscope", "huggingface":
					// The bed4ccab0 profile passed only the content-format flag.
					// Read a frozen snapshot of each selected native checkpoint.
					frozen, err := os.ReadFile("testdata/translategemma-27b-" + tc.snapshotJSON + ".json")
					if err != nil {
						t.Fatal(err)
					}
					depRow.CatalogSelectionSnapshot = string(frozen)
					args = []string{"--chat-template-content-format", "openai"}
				}
			}
			dep, err := createDeployment(st, depRow)
			if err != nil {
				t.Fatal(err)
			}
			instance := &store.Instance{UUID: tc.name, DeploymentID: dep.ID, NodeID: node.ID,
				State: proto.InstRunning, APIPort: 30000}
			if tc.override != "" || tc.spec != "" {
				var raw map[string]any
				if tc.override != "" {
					var limit map[string]any
					if err := json.Unmarshal([]byte(tc.override), &limit); err != nil {
						t.Fatal(err)
					}
					raw = map[string]any{"limit_mm_per_prompt": limit}
				}
				launch, err := deploy.Materialize(deploy.MaterializeInput{Engine: deploy.EngineVLLM, TemplateArgs: args, Raw: raw})
				if err != nil {
					t.Fatal(err)
				}
				built := deploy.BuildVLLM(deploy.Params{ModelPath: "/model", APIPort: 30000,
					Quick: launch.Quick, TemplateArgs: launch.TemplateResidual, ExtraArgs: launch.UserResidual})
				// The user's override must make it to the serving command.
				if tc.override != "" {
					params, _, err := deploy.ReverseArgs(deploy.EngineVLLM, built.Argv)
					encoded, marshalErr := json.Marshal(params["limit_mm_per_prompt"])
					if err != nil || marshalErr != nil || string(encoded) != tc.override {
						t.Fatalf("effective launch limit = %s, want %s (parse %v, marshal %v)", encoded, tc.override, err, marshalErr)
					}
				}
				resolved := proto.ResolvedLaunch{Argv: built.Argv}
				resolved.Argv = append(resolved.Argv, tc.extra...)
				if tc.customTemplate != "" {
					resolved.Argv = append(resolved.Argv, "--chat-template", tc.customTemplate)
				}
				if tc.manual {
					resolved = proto.ResolvedLaunch{
						CommandMode: string(deploy.CommandManual),
						Entrypoint:  []string{"/bin/sh"},
						Argv:        []string{"-c", "exec vllm serve /model --port 30000 --limit-mm-per-prompt '" + tc.override + "'"},
					}
				}
				state, err := json.Marshal(proto.InstanceDesiredState{ResolvedLaunch: resolved})
				if err != nil {
					t.Fatal(err)
				}
				instance.DesiredStateJSON = string(state)
			}
			if _, err := st.CreateInstance(instance); err != nil {
				t.Fatal(err)
			}
			if tc.editTemplate {
				spec.Args = `["--limit-mm-per-prompt","{\"image\":0}"]`
				if err := st.UpsertInferenceSpec(&spec); err != nil {
					t.Fatal(err)
				}
			}
			rec := httptest.NewRecorder()
			(&apiHandlers{d: Deps{Store: st}}).playgroundModels(rec, httptest.NewRequest(http.MethodGet, "/api/v1/playground/models", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			var wire struct {
				Models []struct {
					ID         string          `json:"id"`
					Modalities json.RawMessage `json:"input_modalities"`
				} `json:"models"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
				t.Fatal(err)
			}
			for _, item := range wire.Models {
				if item.ID == tc.name {
					if got := string(item.Modalities); got != tc.want {
						t.Errorf("input_modalities = %q, want %q", got, tc.want)
					}
					return
				}
			}
			t.Fatalf("missing %s in %s", tc.name, rec.Body.String())
		})
	}
}
