package deployment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// forEvaluation binds an evaluation to the template it runs: the release a
// managed deployment is pinned to for an edit of it, else the caller's
// current selection (forTemplate).
func (s *Service) forEvaluation(ctx context.Context, caller Caller, req *dto.EvaluateRequest) (*Service, error) {
	scoped, err := s.forManagedEdit(ctx, caller.Tenant, req)
	if scoped != nil || err != nil {
		return scoped, err
	}
	return s.forTemplate(ctx, caller, &req.DeployRequest)
}

// forManagedEdit is the service an edit preview of a managed deployment runs
// on; nil for any other request, and for one that names another template,
// which an edit cannot change and which gets no access to the pinned release.
// What the draft leaves unstated reads as the deployment's own, as on save.
func (s *Service) forManagedEdit(ctx context.Context, tenantID store.TenantID, req *dto.EvaluateRequest) (*Service, error) {
	if req.DeploymentID == 0 {
		return nil, nil
	}
	tenant := s.d.Store.InTenant(tenantID)
	dep, err := tenant.Deployment(req.DeploymentID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, internal(err)
	}
	target, err := s.pinnedTemplate(ctx, tenantID, dep)
	if err != nil {
		return nil, err
	}
	draft := &req.DeployRequest
	source, name := strings.ToLower(strings.TrimSpace(draft.TemplateSpecSource)), strings.TrimSpace(draft.TemplateSpecName)
	if !target.Managed() || draft.TemplateID != 0 && draft.TemplateID != dep.TemplateID ||
		source != "" && source != dep.TemplateSpecSource || name != "" && name != dep.TemplateSpecName {
		return nil, nil
	}
	draft.TemplateID, draft.TemplateSpecSource, draft.TemplateSpecName = dep.TemplateID, dep.TemplateSpecSource, dep.TemplateSpecName
	draft.StageID = ""
	if draft.ModelID == 0 {
		draft.ModelID = dep.ModelID
	}
	if strings.TrimSpace(draft.Image) == "" {
		draft.Image = dep.Image
	}
	return &Service{d: s.d, target: target, edited: dep}, nil
}

// CheckManagedEdit refuses an edit of a managed deployment that the release's
// signature or the risks confirmed at launch do not cover: next is stored
// with the edit applied. An edit that leaves the launch as it is passes, so a
// deployment of a revoked release can still be renamed or scaled down. The
// preview applies the same check (checkPreviewedEdit).
func (s *Service) CheckManagedEdit(ctx context.Context, caller Caller, stored, next *store.Deployment) error {
	managed, err := s.d.Store.ManagedDeploymentsAcrossTenants([]*store.Deployment{stored})
	if err != nil {
		return internal(err)
	}
	if !managed[stored.ID] {
		return nil
	}
	return s.checkEditedLaunch(ctx, caller, stored, next)
}

// pinnedTemplate is the release a managed deployment runs, nil for any other
// deployment.
func (s *Service) pinnedTemplate(ctx context.Context, tenant store.TenantID, dep *store.Deployment) (*store.DeploymentTemplate, error) {
	target, err := s.d.Store.InTenant(tenant).PinnedDeploymentTemplate(ctx, dep)
	if errors.Is(err, store.ErrNotFound) {
		return nil, invalid(productError(messages.ErrorCommunityNotFound, "the release the deployment runs is not available", nil))
	}
	return target, internal(err)
}

// checkPreviewedEdit is CheckManagedEdit for the launch the preview
// materialized, which is what a save of the draft writes.
func (r *evaluateState) checkPreviewedEdit() error {
	next := *r.s.edited
	next.Image = r.req.Image
	next.QuickParams = LaunchConfigJSON(r.launch.Quick)
	next.ExtraArgs = deploy.FormatArgsText(r.launch.UserResidual)
	overrides, err := json.Marshal(r.req.ContainerOverrides)
	if err != nil {
		return internal(err)
	}
	next.ContainerOverrides = string(overrides)
	return r.s.checkEditedLaunch(r.ctx, Caller{Tenant: r.out.tenant, Account: r.out.account}, r.s.edited, &next)
}

func (s *Service) checkEditedLaunch(ctx context.Context, caller Caller, stored, next *store.Deployment) error {
	// The stored row may hold docker args a write now refuses; the edit that
	// corrects them must not fail on reading them.
	before, err := editedLaunchOf(stored, deploy.DecodeStoredContainerOverrides)
	if err != nil {
		return internal(err)
	}
	after, err := editedLaunchOf(next, func(raw string) (deploy.ContainerOverrides, error) {
		return deploy.DecodeContainerOverrides([]byte(raw))
	})
	if err != nil {
		return invalid(err)
	}
	if same, err := before.equal(after); same || err != nil {
		return internal(err)
	}
	if err := s.verifyPinned(ctx, caller, stored); err != nil {
		return err
	}
	snapshot, err := planning.DeploymentTemplate(stored)
	if err != nil {
		return internal(err)
	}
	mountedBefore, err := s.mountedModels(before.Overrides)
	if err != nil {
		return err
	}
	mountedAfter, err := s.mountedModels(after.Overrides)
	if err != nil {
		return err
	}
	placements, err := s.placementVariables(ctx, stored, snapshot)
	if err != nil {
		return err
	}
	// A stored launch that cannot be built any more has nothing to compare
	// with: every high risk of the edited one then counts as added.
	confirmed, _ := before.highRisks(snapshot, mountedBefore, placements)
	wanted, err := after.highRisks(snapshot, mountedAfter, placements)
	if err != nil {
		return invalid(err)
	}
	return refuseAddedRisks(confirmed, wanted)
}

// placementVariables are the variables the template's placement resolver
// states for the deployment, one set per placement: those its instances were
// launched with, else the resolver's answer for the cards the deployment
// names on the nodes it names. It has neither while it has no instance, being
// stopped or not placed yet, and leaves the choice of a card to the scheduler;
// the one set is then empty and the launch keeps the references
// (judgedLaunch.unresolvedParts).
func (s *Service) placementVariables(ctx context.Context, dep *store.Deployment, snapshot deploy.CatalogSelection) ([]map[string]any, error) {
	none := []map[string]any{nil}
	resolver := snapshot.PlacementResolver()
	if resolver == "" {
		return none, nil
	}
	var out []map[string]any
	add := func(variables map[string]any) {
		if len(variables) > 0 && !slices.ContainsFunc(out, func(known map[string]any) bool { return maps.Equal(known, variables) }) {
			out = append(out, variables)
		}
	}
	tenant := s.d.Store.InTenant(dep.TenantID)
	instances, err := tenant.InstancesForDeploymentContext(ctx, dep.ID)
	if err != nil {
		return nil, internal(err)
	}
	for i := range instances {
		launched, err := instances[i].DesiredState()
		if err != nil {
			continue // an instance without a launch says nothing about it
		}
		for name, value := range launched.PlacementVariables {
			if number, ok := value.(float64); ok {
				// A resolver states integers; the stored JSON reads as floats.
				launched.PlacementVariables[name] = int64(number)
			}
		}
		add(launched.PlacementVariables)
	}
	if len(out) > 0 {
		return out, nil
	}
	requirements, err := tenant.DeploymentRequirements(dep.ID)
	if err != nil {
		return nil, internal(err)
	}
	for _, uuid := range planning.NamedNodes(requirements) {
		node, err := s.d.Store.NodeWithGPUs(uuid)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, internal(err)
		}
		launch, _, _, err := planning.DeploymentLaunch(dep, requirements, node, nil, nil)
		if err != nil {
			return nil, internal(err)
		}
		if len(launch.Placement.GPUIndexes) == 0 {
			continue
		}
		parallel, err := planning.DeploymentParallelism(dep, launch.Placement)
		if err != nil {
			return nil, internal(err)
		}
		if variables, err := planning.ResolveRankPlacement(ctx, node, launch.Placement, launch.Placement.GPUIndexes, parallel, resolver); err == nil {
			add(variables)
		}
	}
	if len(out) == 0 {
		return none, nil
	}
	return out, nil
}

// verifyPinned checks the release a managed deployment runs again: its
// signature, withdrawal and trust expiry.
func (s *Service) verifyPinned(ctx context.Context, caller Caller, dep *store.Deployment) error {
	if s.d.Marketplace == nil {
		return invalid(productError(messages.ErrorCommunityUnavailable, "local verification unavailable", nil))
	}
	target, err := s.pinnedTemplate(ctx, caller.Tenant, dep)
	if err != nil {
		return err
	}
	_, err = s.d.Marketplace.VerifyDeployment(ctx, ReviewRequest{Caller: caller, Template: target})
	return invalid(err)
}

// refuseAddedRisks refuses a change that brings a high risk nobody confirmed
// when the template was deployed. Both maps are high risk parts
// (officialspec.HighRiskParts, judgedLaunch.highRiskParts).
func refuseAddedRisks(confirmed, wanted map[string]string) error {
	var fields []string
	for part, field := range wanted {
		if _, ok := confirmed[part]; !ok && !slices.Contains(fields, field) {
			fields = append(fields, field)
		}
	}
	if len(fields) == 0 {
		return nil
	}
	slices.Sort(fields)
	return invalid(productError(messages.ErrorDeploymentEditRisk,
		"the edit adds high risks that were not confirmed when the template was deployed; deploy the template again to confirm them",
		map[string]any{"fields": strings.Join(fields, ", ")}))
}

// editedLaunch is the part of a deployment's launch an edit can change.
type editedLaunch struct {
	Image     string
	Quick     deploy.LaunchConfig
	ExtraArgs []string
	Overrides deploy.ContainerOverrides
}

// editedLaunchOf reads the launch of a row, its container overrides with
// decode: strictly for one about to be written, as stored for one that is.
func editedLaunchOf(dep *store.Deployment, decode func(string) (deploy.ContainerOverrides, error)) (editedLaunch, error) {
	out := editedLaunch{Image: strings.TrimSpace(dep.Image)}
	var err error
	if out.Quick, err = StoredLaunchConfig(dep); err != nil {
		return out, err
	}
	if out.ExtraArgs, err = deploy.ParseArgsText(dep.ExtraArgs); err != nil {
		return out, err
	}
	out.Overrides, err = decode(dep.ContainerOverrides)
	return out, err
}

// equal compares what the two launches state. Their JSON is compared, so an
// absent list and an empty one are the same.
func (l editedLaunch) equal(other editedLaunch) (bool, error) {
	if len(l.ExtraArgs)+len(other.ExtraArgs) == 0 {
		l.ExtraArgs, other.ExtraArgs = nil, nil
	}
	a, err := json.Marshal(l)
	if err != nil {
		return false, err
	}
	b, err := json.Marshal(other)
	return bytes.Equal(a, b), err
}

// highRisks are the high risks of the launch on any of the placements, judged
// as a create of it is (judgedLaunch).
func (l editedLaunch) highRisks(snapshot deploy.CatalogSelection, mounted map[uint]ic.Weights, placements []map[string]any) (map[string]string, error) {
	launch, err := l.judged(snapshot, mounted)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, variables := range placements {
		launch.input.PlacementVariables = variables
		parts, err := launch.highRiskParts()
		if err != nil {
			return nil, err
		}
		maps.Copy(out, parts)
	}
	return out, nil
}

// judged is the launch without the settings that belong to a node, which an
// edit is not judged by. Of what the template fixes beside the command, it
// holds only what an edit can turn into a risk: remote code is one or not by
// the weights it is loaded from, those of the components included.
func (l editedLaunch) judged(snapshot deploy.CatalogSelection, mounted map[uint]ic.Weights) (judgedLaunch, error) {
	engine, err := deploy.SelectEngine(snapshot.Engine)
	if err != nil {
		return judgedLaunch{}, err
	}
	template := ic.InferenceSpec{
		Engine: snapshot.Engine,
		Weights: ic.Weights{Sources: []ic.WeightSource{{
			Provider: snapshot.WeightProvider, RepoID: snapshot.WeightRepoID, Revision: snapshot.WeightRevision, Subfolder: snapshot.WeightSubfolder,
		}}},
	}
	for _, component := range snapshot.Components {
		template.Components = append(template.Components, ic.Component{Name: component.Name, Role: component.Role, MountPath: component.MountPath, Weights: ic.Weights{Sources: []ic.WeightSource{{
			Provider: component.Provider, RepoID: component.RepoID, Revision: component.Revision, Subfolder: component.Subfolder,
		}}}})
	}
	input := deploy.ResolveLaunchInput{
		Engine: engine, Image: l.Image, ContainerOverrides: l.Overrides,
		Params:     deploy.Params{Quick: l.Quick, TemplateArgs: snapshot.ExtraArgs, TemplateEnv: snapshot.Env, ExtraArgs: l.ExtraArgs},
		Entrypoint: snapshot.Entrypoint, PreStartArgv: snapshot.PreStartArgv, PreStartScript: snapshot.PreStartScript,
		TemplateDockerArgs: snapshot.DockerArgs, TemplateShmBytes: snapshot.ShmBytes,
		AllowUnresolved: true, StoredLaunch: true,
	}
	if primary, ok := deploy.PrimaryComponent(snapshot.Components); ok {
		input.ComponentModelMount = primary.MountPath
	}
	return judgedLaunch{template: template, input: input, mounted: mounted}, nil
}

// checkRefreshedSources is CheckManagedEdit for a refresh of the image
// sources: a private copy's owner may have added a registry since the
// deployment's risks were confirmed.
func (s *Service) checkRefreshedSources(ctx context.Context, caller Caller, dep *store.Deployment, before, after []string) error {
	managed, err := s.d.Store.ManagedDeploymentsAcrossTenants([]*store.Deployment{dep})
	if err != nil {
		return internal(err)
	}
	if !managed[dep.ID] {
		return nil
	}
	if err := s.verifyPinned(ctx, caller, dep); err != nil {
		return err
	}
	return refuseAddedRisks(officialspec.HighRiskParts(ic.InferenceSpec{ImageSources: before}), officialspec.HighRiskParts(ic.InferenceSpec{ImageSources: after}))
}
