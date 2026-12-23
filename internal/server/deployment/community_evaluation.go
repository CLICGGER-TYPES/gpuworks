package deployment

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Only stable facts about selected resources enter the ticket. Heartbeats,
// cache access times and other nodes' scores cannot invalidate a review.
type communityRank struct {
	Node, Driver, Runtime      string
	ImageID                    uint
	ImageDigest, EngineVersion string
	Cards                      []communityCard
	Claim, PerGPU              int64
	Files                      []communityWeight
}

type communityCard struct {
	Index          int
	Identity, UUID string
	GPU            chipmatch.GPU
	Memory         int64
}

type communityWeight struct {
	Model, Storage, File uint
	Path, Revision       string
	Size                 int64
}

func (s *Service) communityRank(env evaluateRankEnv, rank int, image string, result scheduler.Result) (communityRank, error) {
	node, sel := env.rankNodes[rank], env.selection
	var facts communityRank
	hardwareError := productError(messages.ErrorCommunityHardware, "no verified placement on the selected hardware", nil)
	if node == nil || node.State != store.NodeStateOnline || !node.Scheduling.TakesReplicas() || s.d.Online != nil && !s.d.Online(node.UUID) ||
		!result.OK || result.Plan == nil || len(result.Plan.GPUIndexes) == 0 {
		return facts, hardwareError
	}
	facts.Node, facts.Driver, facts.Runtime = node.UUID, node.GPUDriver, node.RuntimeDriver
	facts.Claim, facts.PerGPU = result.Plan.ClaimBytes, result.Plan.PerGPUBytes
	for _, index := range result.Plan.GPUIndexes {
		card, ok := node.GPUByIndex(index)
		gpu := chipmatch.ReportedGPU(card.Name, node.VendorOf(card), card.ArchID, card.ComputeCapability)
		if !ok || index < 0 || !card.CanTakeWork() || card.MemoryTotal <= 0 || !s.review.Matches(gpu) {
			return facts, hardwareError
		}
		if _, _, err := selectAuthorizedSpec(*sel.Model, sel.Spec.Source, sel.Spec.Name, gpu, sel.Spec.Engine, sel.Spec.Scenario, s.verifiedSpecID()); err != nil {
			return facts, hardwareError
		}
		facts.Cards = append(facts.Cards, communityCard{index, card.Ident, card.UUID, gpu, card.MemoryTotal})
	}
	missingImage := productError(messages.ErrorCommunityImage, "the selected image is not available on the target node", nil)
	img, err := s.d.Store.ResolveImageRef(image)
	if err != nil || img == nil || !img.Enabled {
		return facts, missingImage
	}
	cached, err := s.d.Store.ImageNode(img.ID, node.ID)
	if err != nil || cached == nil || cached.State != store.ImageStatePresent {
		return facts, missingImage
	}
	if rank == 0 && env.nodeImageCached != nil && image == env.response.Image {
		if !*env.nodeImageCached {
			return facts, missingImage
		}
	} else if s.d.ImageExists != nil {
		present, err := s.d.ImageExists(env.ctx, image, node.UUID)
		if err != nil || !present {
			return facts, missingImage
		}
	}
	facts.ImageID, facts.ImageDigest, facts.EngineVersion = img.ID, cached.ImageDigestID, img.EngineVersion
	missingWeights := productError(messages.ErrorCommunityWeights, "the selected weights are not readable on the target node", nil)
	snapshot := env.rankSelection
	primary := env.model.ID
	if snapshot.RankScoped() {
		var ok bool
		if primary, ok = snapshot.RankWeightModelID(rank); !ok {
			return facts, missingWeights
		}
	}
	ids := []uint{primary}
	for _, component := range sel.Components {
		if component.Role == "primary" {
			continue
		}
		id, ok := component.RankModelID(rank)
		if !ok {
			return facts, missingWeights
		}
		ids = append(ids, id)
	}
	ids = append(ids, env.requestOverrides.ModelMountIDs()...)
	rules := store.SourceRules{Pinned: sel.StoragePins, SaveTo: s.previewSaveToStorageID(env.request.ModelSource, env.model, node)}
	for _, id := range ids {
		source, err := s.d.Store.ModelSourceOn(id, node, rules)
		file := source.Location.File
		if err != nil || id == 0 || source.Action != store.SourceReady || !file.Ready() || file.ModelID != id {
			return facts, missingWeights
		}
		facts.Files = append(facts.Files, communityWeight{id, file.StorageID, file.ID, source.Location.HostPath, file.Revision, file.SizeBytes})
	}
	return facts, env.ctx.Err()
}

func communityDigest(value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(encoded)), nil
}

// Recompute risk values using the final commands, not the UI's summary or
// the import acknowledgements. Several ranks may have the same exposure.
func (r *evaluateState) deploymentRisks() ([]officialspec.Exposure, error) {
	local, err := ic.FromFlatStoreModel(r.s.target.Model)
	if err != nil || len(local.Specs) != 1 {
		return nil, productError(messages.ErrorCommunityInvalid, "cannot reconstruct the selected spec", nil)
	}
	template := local.Specs[0]
	template.Weights.Sources = []ic.WeightSource{r.selection.Weight}
	// The selected model takes the place of the primary component's sources
	// too (resolveTemplateComponentModels).
	for i := range template.Components {
		if template.Components[i].Role == "primary" {
			template.Components[i].Weights.Sources = template.Weights.Sources
		}
	}
	written := template.Env
	ownEntrypoint := len(local.Specs[0].Entrypoint) > 0 || strings.TrimSpace(r.requestOverrides.EntrypointDisplay) != ""
	mounted, err := r.s.mountedModels(r.requestOverrides)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	risks := []officialspec.Exposure{}
	for _, cmd := range r.resp.RankCommands {
		template.PreStartArgv, template.PreStartScript = cmd.PreStartArgv, cmd.PreStartScript
		template.Env = launchedEnv(written, cmd.EnvLayers)
		launch := judgedLaunch{template: template, image: cmd.Image, launchedDockerArgs: cmd.DockerArgs, overrides: r.requestOverrides, mounted: mounted}
		if !ownEntrypoint {
			// The engine's own command (vllm serve, SGLang's launch_server) is
			// not a custom entrypoint, but may hold the arguments.
			launch.engine = engineCommandOf(template.Engine, deploy.ResolvedLaunch{Entrypoint: cmd.Entrypoint, Argv: cmd.Argv})
		} else if len(template.Entrypoint) > 0 && deploy.CommandMode(cmd.CommandMode) != deploy.CommandManual {
			// The template's entrypoint with its variables filled in; an
			// entrypoint of the deployment's own replaces it.
			launch.template.Entrypoint = cmd.Entrypoint
		}
		if ownEntrypoint {
			launch.engine.args = cmd.Argv
		}
		found, err := launch.risks()
		if err != nil {
			return nil, err
		}
		for _, risk := range found {
			if !seen[risk.ID] {
				risks = append(risks, risk)
				seen[risk.ID] = true
			}
		}
	}
	slices.SortFunc(risks, func(a, b officialspec.Exposure) int { return strings.Compare(a.ID, b.ID) })
	return risks, nil
}

// launchedEnv are the variables the template states with the values the rank
// gets: a value may hold variables of the launch, which the template's
// placement resolver can choose. A variable the platform adds is not in it.
func launchedEnv(written map[string]string, layers *dto.EnvLayers) map[string]string {
	out := maps.Clone(written)
	if layers == nil {
		return out
	}
	for key := range out {
		if value, ok := layers.Template[key]; ok {
			out[key] = value
		}
	}
	return out
}

func (r *evaluateState) communityCheck() (*dto.CommunityCheck, error) {
	if r.editing || r.resp.Skipped || len(r.out.ranks) == 0 || len(r.out.ranks) != r.req.NNodes || len(r.resp.RankCommands) != len(r.out.ranks) ||
		r.resp.Preflight != nil && !r.resp.Preflight.OK || len(r.resp.Eviction) != 0 {
		return nil, productError(messages.ErrorCommunityBlocked, "a complete new deployment plan is required", nil)
	}
	target, err := r.s.d.Store.InTenant(r.out.tenant).DeploymentTemplate(r.ctx, r.out.account, r.req.TemplateID, r.req.TemplateSpecSource, r.req.TemplateSpecName, r.req.StageID)
	if err != nil || !reflect.DeepEqual(target, r.s.target) {
		return nil, productError(messages.ErrorCommunityChanged, "template changed during evaluation", nil)
	}
	risks, err := r.deploymentRisks()
	if err != nil {
		return nil, err
	}
	config, err := communityDigest(struct {
		Request     *dto.DeployRequest
		Quick       deploy.LaunchConfig
		Selection   deploy.CatalogSelection
		Commands    []dto.EvaluateRankCommand
		Parallelism *dto.EvaluateParallelism
		Resources   *dto.ContainerResources
	}{r.req, r.quick, snapshotTemplateSelection(r.selection, r.resp.Image), r.resp.RankCommands, r.resp.Parallelism, r.resp.Resources})
	if err != nil {
		return nil, err
	}
	resources, err := communityDigest(struct {
		Release, Spec uint
		Ranks         []communityRank
		ModelMeta     string
		ModelBytes    int64
	}{target.Release.ID, r.selection.Spec.ID, r.out.ranks, r.model.Meta, r.model.WeightBytes})
	if err != nil {
		return nil, err
	}
	// Persisted launch fields exclude the scheduler's CPU/KV estimates.
	persisted := r.launch.Quick
	namedAfterModelMount(r.req, &persisted)
	r.out.confirmedParams = LaunchConfigJSON(persisted)
	return r.s.review.DeploymentCheck(r.ctx, config, resources, risks, r.req.CommunityConfirmation)
}
