package api

import (
	"encoding/json"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// declaredBenchmarkTokenizer reads the explicit tokenizer/weight association.
// The tokenizer belongs to the weights, so the declaration applies whenever
// the spec the deployment was created from still describes precisely the
// artifact actually mounted - also after its arguments, image or other launch
// settings were changed (a deviated deployment). A newer declaration can fill
// an old snapshot's missing annotation under the same condition. Neither a
// model name nor a README base_model is a tokenizer identity.
func (a *apiHandlers) declaredBenchmarkTokenizer(dep *store.Deployment, model *store.Model) string {
	if dep == nil || model == nil || dep.TemplateID == 0 {
		return ""
	}
	selected, err := deploy.DecodeCatalogSelection([]byte(dep.CatalogSelectionSnapshot))
	if err != nil || selected.TemplateID != dep.TemplateID || selected.ModelID == "" ||
		selected.SpecSource != dep.TemplateSpecSource || selected.SpecName != dep.TemplateSpecName ||
		selected.WeightProvider != model.Source || selected.WeightRepoID != model.SourceID ||
		selected.WeightRevision != model.Revision || !subfolderNamesModel(selected.WeightSubfolder, model) {
		return ""
	}
	var frozen inferenceapi.Contract
	if json.Unmarshal(selected.APIContract, &frozen) != nil {
		return ""
	}
	if strings.TrimSpace(frozen.TokenizerRef) != "" {
		if normalized, err := inferenceapi.NormalizeContract(frozen); err == nil {
			return normalized.TokenizerRef
		}
		return ""
	}
	catalog, err := a.d.Store.InferenceModelByID(dep.TemplateID)
	if err != nil || catalog.ModelID != selected.ModelID {
		return ""
	}
	for _, spec := range catalog.Specs {
		if spec.Source != selected.SpecSource || spec.Name != selected.SpecName {
			continue
		}
		for _, weight := range deployment.SpecWeightSources(&spec) {
			if weight.Provider != model.Source || weight.RepoID != model.SourceID || weight.Revision != model.Revision || !subfolderNamesModel(weight.Subfolder, model) {
				continue
			}
			var declared inferenceapi.Contract
			if json.Unmarshal([]byte(spec.APIContract), &declared) == nil {
				if normalized, err := inferenceapi.NormalizeContract(declared); err == nil {
					return normalized.TokenizerRef
				}
			}
		}
	}
	return ""
}

// subfolderNamesModel reports whether a template subfolder is the deployment
// model's artifact. A rank-scoped subfolder stays the template's in the
// snapshot and the catalog, while the deployment's model is rank 0's
// artifact (ADR 0076), so it is compared as rank 0 reads it.
func subfolderNamesModel(subfolder string, model *store.Model) bool {
	return deploy.ExpandRankSubfolder(subfolder, 0) == model.ArtifactSubfolder
}

// tokenizerRefForModel names the repository a benchmark can download this
// model's tokenizer from. Only the two repository APIs can serve one by
// repository id; a plain HTTP directory and a node-local path have no such
// reference, so they leave it empty and the caller falls back to an uploaded
// tokenizer or to none.
func tokenizerRefForModel(model *store.Model) string {
	if model == nil {
		return ""
	}
	scheme := map[string]string{"huggingface": "hf", "modelscope": "ms"}[model.Source]
	if scheme == "" || strings.TrimSpace(model.SourceID) == "" {
		return ""
	}
	ref := scheme + "://" + model.SourceID
	// An unqualified tokenizer ref resolves to main. Fetch from the same
	// revision as the weights when the model names another revision.
	if rev := strings.TrimSpace(model.Revision); rev != "" && rev != "main" {
		ref += "@" + rev
	}
	return ref
}
