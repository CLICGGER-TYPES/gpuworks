package deployment

import (
	"encoding/json"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// snapshotTemplateSelection captures the selected spec, publication and launch
// inputs at creation. Every reader uses the same typed deploy.CatalogSelection.
func snapshotTemplateSelection(selection templateSelection, image string) deploy.CatalogSelection {
	if selection.Model == nil || selection.Spec == nil {
		return deploy.CatalogSelection{}
	}
	return deploy.CatalogSelection{
		CatalogChannel: selection.Spec.CatalogChannel, CatalogVersion: selection.Spec.CatalogVersion,

		TemplateID: selection.Model.ID, ModelID: selection.Model.ModelID, SpecSource: selection.Spec.Source, SpecName: selection.Spec.Name,
		Scenario: selection.Spec.Scenario, Engine: selection.Spec.Engine, Image: image, TemplateImage: overriddenTemplateImage(selection, image),
		Quantization: selection.Spec.Quantization, WeightProvider: selection.Weight.Provider,
		WeightRepoID: selection.Weight.RepoID, WeightRevision: selection.Weight.Revision, WeightSubfolder: selection.Weight.Subfolder, WeightBytes: selection.Spec.WeightBytes, RuntimeWeightBytes: selection.Spec.RuntimeWeightBytes,
		GPUs: json.RawMessage(selection.Spec.GPUs), Unsupported: json.RawMessage(selection.Model.Unsupported), ExtraArgs: selection.ExtraArgs, Env: selection.Env,
		PreStartArgv: selection.PreStartArgv, PreStartScript: selection.PreStartScript,
		RuntimeAssets: selection.Assets, Entrypoint: selection.Entrypoint,
		Placement: selection.Placement, APIContract: selection.APIContract,
		Components: selection.Components, RankWeights: selection.RankWeights, PDMode: pdmode.CanonicalName(selection.Spec.PDMode), ShmBytes: selection.Spec.ShmBytes, MemlockUnlimited: selection.Spec.MemlockUnlimited, StartTimeoutSec: selection.Spec.StartTimeoutSec, DockerArgs: selection.DockerArgs, Dirs: selection.Dirs, ImageSources: templateImageSources(selection, image),
		CPULimitMillis: selection.Spec.CPULimitMillis, MemoryLimitBytes: selection.Spec.MemoryLimitBytes,
		DeviatedFields: selection.Diff, MatchedBy: selection.MatchedBy,
		ImageDigestWarning: strings.Contains(strings.ToLower(image), "@sha256:"),
	}
}

// SpecCatalogSelection is the catalog selection a deployment of model stores
// when its request takes spec of template as it stands: the snapshot of the
// spec's own contract merged with the model's (applyCurrentModelAPIContract).
func SpecCatalogSelection(template *store.InferenceModel, spec *store.InferenceSpecRow, model *store.Model) deploy.CatalogSelection {
	live := templateSelection{
		Model: template, Spec: spec, APIContract: json.RawMessage(spec.APIContract),
		Weight: weightSource{Provider: model.Source, RepoID: model.SourceID, Revision: model.Revision, Subfolder: model.ArtifactSubfolder},
	}
	applyCurrentModelAPIContract(&live, model)
	return snapshotTemplateSelection(live, spec.Image)
}

// restoreTemplateSelection supplies the stored template layer to an edit.
// The deployment's runtime image comes from the draft or deployment row;
// Spec.Image identifies the image the template itself was validated on.
func restoreTemplateSelection(snapshot deploy.CatalogSelection) templateSelection {
	selection := templateSelection{
		Weight: weightSource{
			Provider: snapshot.WeightProvider, RepoID: snapshot.WeightRepoID,
			Revision: snapshot.WeightRevision, Subfolder: snapshot.WeightSubfolder,
		},
		ExtraArgs: snapshot.ExtraArgs, Env: snapshot.Env, Entrypoint: snapshot.Entrypoint,
		PreStartArgv: snapshot.PreStartArgv, PreStartScript: snapshot.PreStartScript, Assets: snapshot.RuntimeAssets,
		DockerArgs: snapshot.DockerArgs, Dirs: snapshot.Dirs, ImageSources: snapshot.ImageSources,
		Placement: snapshot.Placement, APIContract: snapshot.APIContract,
		Components: snapshot.Components, RankWeights: snapshot.RankWeights,
		Diff: snapshot.DeviatedFields, Deviated: len(snapshot.DeviatedFields) > 0, MatchedBy: snapshot.MatchedBy,
	}
	if snapshot.TemplateID != 0 {
		selection.Match = "spec-name"
		selection.Model = &store.InferenceModel{
			ID: snapshot.TemplateID, ModelID: snapshot.ModelID, Unsupported: string(snapshot.Unsupported),
		}
		selection.Spec = &store.InferenceSpecRow{
			CatalogChannel: snapshot.CatalogChannel, CatalogVersion: snapshot.CatalogVersion,
			Source: snapshot.SpecSource, Name: snapshot.SpecName, Scenario: snapshot.Scenario,
			Engine: snapshot.Engine, Image: snapshot.ValidatedImage(), Quantization: snapshot.Quantization,
			GPUs: string(snapshot.GPUs), PDMode: snapshot.PDMode,
			WeightBytes: snapshot.WeightBytes, RuntimeWeightBytes: snapshot.RuntimeWeightBytes,
			ShmBytes: snapshot.ShmBytes, MemlockUnlimited: snapshot.MemlockUnlimited, StartTimeoutSec: snapshot.StartTimeoutSec,
			CPULimitMillis: snapshot.CPULimitMillis, MemoryLimitBytes: snapshot.MemoryLimitBytes,
		}
	}
	return selection
}

func (s templateSelection) resourceLayer() deploy.ResourceLayer {
	if s.Spec == nil {
		return deploy.ResourceLayer{}
	}
	return deploy.ResourceLayer{CPUMillis: s.Spec.CPULimitMillis, MemoryBytes: s.Spec.MemoryLimitBytes}
}
