package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestSaveAsTemplateKeepsTheSelectedSpecTurnKwargs(t *testing.T) {
	const modelID = "google/translategemma-4b-it"
	raw, err := os.ReadFile("../inferencecatalog/seed/catalog/models/" + modelID + "/model.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var seed inferencecatalog.InferenceModel
	if err := yaml.Unmarshal(raw, &seed); err != nil {
		t.Fatal(err)
	}
	for _, spec := range seed.Specs {
		vendor := spec.GPUs.Vendor
		if vendor != "nvidia" && vendor != "ppu" {
			continue
		}
		t.Run(vendor, func(t *testing.T) {
			f := newTemplateFixture(t)
			rows, err := inferencecatalog.ToFlatStoreModels(inferencecatalog.FlatCatalog{Models: []inferencecatalog.InferenceModel{seed}})
			if err != nil {
				t.Fatal(err)
			}
			if err := f.st.ReconcileInferenceCatalog(rows); err != nil {
				t.Fatal(err)
			}
			template, err := f.st.InferenceModelByModelID(modelID)
			if err != nil {
				t.Fatal(err)
			}
			specIndex := slices.IndexFunc(template.Specs, func(row store.InferenceSpecRow) bool { return row.Name == spec.Name })
			if specIndex < 0 {
				t.Fatalf("missing stored seed spec %s", spec.Name)
			}
			f.model.SourceID, f.model.WeightBytes = modelID, spec.WeightBytes
			for _, source := range spec.Weights.Sources {
				if source.Provider == f.model.Source {
					f.model.Revision = source.Revision
				}
			}
			f.model.Operations = `[{"type":"openai.chat","request_defaults":{"temperature":0.35,"chat_template_kwargs":{"tone":"formal"}}}]`
			mustCreateRow(t, f.st.DB().Save(&f.model).Error)
			mustCreateRow(t, f.st.DB().Model(&store.ModelFile{}).Where("model_id = ?", f.model.ID).Update("revision", f.model.Revision).Error)
			if vendor == "ppu" {
				node, err := f.st.NodeByID(f.instance.NodeID)
				if err != nil {
					t.Fatal(err)
				}
				mustCreateRow(t, f.st.DB().Model(node).Update("gpu_vendor", "ppu").Error)
				card := &node.GPUs[0]
				card.Vendor, card.Name, card.ComputeCapability = "ppu", "PPU ZW810E", ""
				mustCreateRow(t, f.st.DB().Save(card).Error)
			}
			selection := deployment.SpecCatalogSelection(template, &template.Specs[specIndex], &f.model)
			selection.ExtraArgs, selection.PreStartArgv = spec.Args, spec.PreStartArgv
			var selectedContract inferenceapi.Contract
			if err := json.Unmarshal(selection.APIContract, &selectedContract); err != nil {
				t.Fatal(err)
			}
			snapshot, err := selection.Encode()
			if err != nil {
				t.Fatal(err)
			}
			f.update(t, "template_id", template.ID)
			f.update(t, "template_spec_name", spec.Name)
			f.update(t, "template_spec_source", selection.SpecSource)
			f.update(t, "template_snapshot", string(snapshot))
			f.update(t, "image", spec.Image)
			f.instance.Image = spec.Image
			mustCreateRow(t, f.st.DB().Model(&f.instance).Update("image", spec.Image).Error)

			status, body, response := exportThroughAPI(t, f, `{}`)
			if status != http.StatusOK || body["saveable"] != true {
				t.Fatalf("export status=%d body=%s", status, response)
			}
			exported := exportedSpec(t, body)
			signer, token := adminSession(t, f.st)
			router := api.Router(api.Deps{Store: f.st, AuthSigner: signer})
			req := httptest.NewRequest(http.MethodPost, "/api/v1/inference-templates/import", strings.NewReader(body["yaml"].(string)))
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("import status=%d body=%s", rec.Code, rec.Body)
			}
			saved, err := f.st.InferenceModelByModelID(modelID)
			if err != nil {
				t.Fatal(err)
			}
			savedIndex := slices.IndexFunc(saved.Specs, func(row store.InferenceSpecRow) bool { return row.Name == exported.Name && row.Source == "user" })
			if savedIndex < 0 {
				t.Fatalf("missing imported spec %s", exported.Name)
			}
			var contract inferenceapi.Contract
			if err := json.Unmarshal([]byte(saved.Specs[savedIndex].APIContract), &contract); err != nil {
				t.Fatal(err)
			}
			if contract.HealthEndpoint != selectedContract.HealthEndpoint || len(contract.Operations) != 1 {
				t.Fatalf("imported API contract = %+v", contract)
			}
			op := contract.Operations[0]
			kwargs, _ := op.RequestDefaults["chat_template_kwargs"].(map[string]any)
			if op.RequestDefaults["temperature"] != 0.35 || kwargs["tone"] != "formal" {
				t.Fatalf("lost model defaults: %s", saved.Specs[savedIndex].APIContract)
			}
			if !slices.Equal(exported.PreStartArgv, spec.PreStartArgv) {
				t.Fatalf("launch preparation changed: %v", exported.PreStartArgv)
			}
			if vendor == "ppu" {
				if op.UserTurnKwargs == nil || op.UserTurnKwargs.List != "translation_languages" ||
					!slices.Equal(op.UserTurnKwargs.Fields, []string{"source_lang_code", "target_lang_code"}) ||
					kwargs["source_lang_code"] != "en" || kwargs["target_lang_code"] != "es" {
					t.Fatalf("lost the selected PPU turn contract: %s", saved.Specs[savedIndex].APIContract)
				}
			} else if op.UserTurnKwargs != nil || kwargs["source_lang_code"] != nil || kwargs["target_lang_code"] != nil {
				t.Fatalf("non-PPU spec inherited PPU arguments: %s", saved.Specs[savedIndex].APIContract)
			}
		})
	}
}
