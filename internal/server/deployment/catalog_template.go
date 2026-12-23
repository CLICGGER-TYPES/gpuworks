package deployment

import (
	"encoding/json"
	"fmt"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/templateexport"
)

// TemplateSource reads the deployment and verifies its current allocation.
// Only the serving leader supplies the public API and launch environment.
func (s *Service) TemplateSource(id uint, includeEnv []string) (templateexport.Source, error) {
	st := s.d.Store
	dep, err := st.GetDeployment(id)
	if err != nil {
		return templateexport.Source{}, err
	}
	if dep.State != store.DeployActive {
		return templateexport.Source{}, templateexport.Unavailable(templateexport.ReasonNotRunning, nil)
	}
	placement, err := planning.ParsePlacement(dep.Placement)
	if err != nil {
		return templateexport.Source{}, fmt.Errorf("deployment %d placement: %w", dep.ID, err)
	}
	ranks, err := templateRanks(st, dep, placement.PD)
	if err != nil {
		return templateexport.Source{}, err
	}
	instance := ranks[0].instance
	in, unset, err := templateLaunchInput(dep, instance.Image, includeEnv)
	if err != nil {
		return templateexport.Source{}, err
	}
	if err := templateLayout(dep, placement, ranks, &in); err != nil {
		return templateexport.Source{}, err
	}
	model, err := st.GetModel(dep.ModelID)
	if err != nil {
		return templateexport.Source{}, templateexport.Unavailable(templateexport.ReasonModelMissing, nil)
	}
	selection, err := planning.DeploymentTemplate(dep)
	if err != nil {
		return templateexport.Source{}, err
	}
	if dep.TemplateID != 0 {
		if err := loadTemplateSpec(st, dep, selection, &in); err != nil {
			return templateexport.Source{}, err
		}
	} else if err := loadTemplateModel(st, model, ranks, &in); err != nil {
		return templateexport.Source{}, err
	}

	requirements, err := st.DeploymentRequirements(dep.ID)
	if err != nil {
		return templateexport.Source{}, err
	}
	replay := templateReplay{
		dep: dep, requirements: requirements, model: model, image: in.Image, command: in.Command, multiNode: in.MultiNode,
		site: planning.SiteResourceDefault(st.ContainerResourcePolicy()),

		imageKV: planning.ImageKVOffloadOf(st, in.Image),
	}
	members := make(map[string]string, len(ranks))
	for _, rank := range ranks {
		allocation, err := loadTemplateCards(st, rank.instance)
		if err != nil {
			return templateexport.Source{}, err
		}
		desired, err := rank.instance.DesiredState()
		if err != nil {
			return templateexport.Source{}, templateexport.Unavailable(templateexport.ReasonLaunchMissing, nil)
		}
		if err := replay.verify(rank, allocation, &desired); err != nil {
			return templateexport.Source{}, err
		}
		if rank.instance.UUID == instance.UUID {
			if err := captureServingLaunch(&in, desired.ResolvedLaunch, unset, model, &selection); err != nil {
				return templateexport.Source{}, err
			}
		}
		in.GPUs = append(in.GPUs, allocation.gpus...)
		if rank.instance.Headless {
			members[rank.instance.UUID] = "follower"
		} else {
			members[rank.instance.UUID] = rank.instance.Role
		}
	}
	in.GPUCount = len(in.GPUs)
	return templateexport.Source{Input: in, InstanceUUID: instance.UUID, Members: members}, nil
}

func templateLaunchInput(dep *store.Deployment, image string, includeEnv []string) (templateexport.Input, []string, error) {
	overrides, err := deploy.DecodeContainerOverrides([]byte(dep.ContainerOverrides))
	if err != nil {
		return templateexport.Input{}, nil, fmt.Errorf("deployment %d container overrides: %w", dep.ID, err)
	}
	command, err := templateexport.CommandOf(overrides)
	if err != nil {
		return templateexport.Input{}, nil, err
	}
	in := templateexport.Input{
		DeploymentID: dep.ID, DeploymentName: dep.Name, Engine: dep.Engine, Image: image,
		UserEnv: overrides.Env, IncludeEnv: includeEnv, VRAMLimitBytes: dep.VRAMLimitBytes, Command: command,
		HasContainerOverrides: len(overrides.ExtraMounts) > 0 || len(overrides.DockerArgs) > 0 || len(overrides.EnvUnset) > 0 ||
			overrides.ShmBytes > 0 || overrides.ModelMountPath != "" || dep.CPULimitMillis != 0 || dep.MemoryLimitBytes != 0,
	}
	if in.Image == "" {
		in.Image = dep.Image
	}
	if strings.TrimSpace(dep.QuickParams) != "" {
		if err := json.Unmarshal([]byte(dep.QuickParams), &in.Quick); err != nil {
			return templateexport.Input{}, nil, fmt.Errorf("deployment %d quick_params: %w", dep.ID, err)
		}
	}
	if in.UserArgs, err = deploy.ParseArgsText(dep.ExtraArgs); err != nil {
		return templateexport.Input{}, nil, fmt.Errorf("deployment %d extra_args: %w", dep.ID, err)
	}
	return in, overrides.EnvUnset, nil
}

// The order in the launch's GPU binding determines the resolver indexes.
type templateAllocation struct {
	node    *store.Node
	idents  []string
	indexes []int
	gpus    []templateexport.GPUFact
}

func loadTemplateCards(st *store.Store, instance store.Instance) (templateAllocation, error) {
	var idents []string
	if strings.TrimSpace(instance.GPUIdents) != "" {
		if err := json.Unmarshal([]byte(instance.GPUIdents), &idents); err != nil {
			return templateAllocation{}, fmt.Errorf("instance %s gpu_idents: %w", instance.UUID, err)
		}
	}
	if len(idents) == 0 {
		return templateAllocation{}, templateexport.Unavailable(templateexport.ReasonNoGPUFacts, nil)
	}
	node, err := st.NodeByID(instance.NodeID)
	if err != nil {
		return templateAllocation{}, templateexport.Unavailable(templateexport.ReasonNoGPUFacts, nil)
	}
	driver := node.NvidiaDriver
	if driver == "" {
		driver = node.GPUDriver
	}
	positions := make(map[string]int, len(idents))
	for i, ident := range idents {
		positions[ident] = i
	}
	allocation := templateAllocation{node: node, idents: idents, indexes: make([]int, len(idents))}
	for _, card := range node.GPUs {
		i, held := positions[card.Ident]
		if !held {
			continue
		}
		allocation.indexes[i] = card.Index
		allocation.gpus = append(allocation.gpus, templateexport.GPUFact{
			Name: card.Name, Vendor: card.Vendor, MemoryMiB: card.MemoryTotal >> 20,
			ComputeCap: card.ComputeCapability, DriverVersion: driver,
		})
	}
	if len(positions) != len(idents) || len(allocation.gpus) != len(idents) {
		return templateAllocation{}, templateexport.Unavailable(templateexport.ReasonNoGPUFacts, nil)
	}
	return allocation, nil
}

// loadTemplateSpec reads the catalog spec the deployment was created from and
// the template layers its snapshot recorded.
func loadTemplateSpec(st *store.Store, dep *store.Deployment, selection deploy.CatalogSelection, in *templateexport.Input) error {
	row, err := st.InferenceModelByID(dep.TemplateID)
	if err != nil {
		return templateexport.Unavailable(templateexport.ReasonTemplateMissing, nil)
	}
	template, err := inferencecatalog.FromFlatStoreModel(*row)
	if err != nil {
		return err
	}
	template.Unsupported = nil
	if len(selection.Unsupported) > 0 {
		if err := json.Unmarshal(selection.Unsupported, &template.Unsupported); err != nil {
			return err
		}
	}
	spec, err := templateSpecFromSnapshot(selection, in.Image)
	if err != nil {
		return err
	}
	in.Template, in.TemplateSpec = &template, &spec
	if selection.ModelID != "" {
		in.Template.ModelID = selection.ModelID
	}
	in.RuntimeAssets = selection.RuntimeAssets
	in.TemplateArgs = append([]string(nil), selection.ExtraArgs...)
	in.TemplateEnv = selection.Env
	// The snapshot records no manual command: the deployment's own command
	// override holds the script it started on (applySpecManualCommand).
	for i, stored := range row.Specs {
		if stored.Name == selection.SpecName && (selection.SpecSource == "" || stored.Source == selection.SpecSource) {
			in.SourceManualCommand = stored.ManualCommand
			in.CatalogSpec = &template.Specs[i]
		}
	}
	return nil
}

// loadTemplateModel reads the facts of a model the catalog may not have: its row,
// and the copies the running instance reads, which say which commit it ran.
func loadTemplateModel(st *store.Store, model *store.Model, ranks []templateRank, in *templateexport.Input) error {
	facts := templateexport.ModelFacts{
		Source: model.Source, RepoID: model.SourceID, Subfolder: model.ArtifactSubfolder, Name: model.Name,
		Quantization: firstNonEmptyText(model.QuantLabel, model.Precision, model.Dtype),
		WeightBytes:  model.WeightBytes, ContextLength: model.ContextLength, ConfigJSON: model.Meta,
	}
	if strings.TrimSpace(model.InputModalities) != "" {
		if err := json.Unmarshal([]byte(model.InputModalities), &facts.InputModalities); err != nil {
			return fmt.Errorf("model %d input_modalities: %w", model.ID, err)
		}
	}
	ids := make([]uint, 0, len(ranks))
	for _, rank := range ranks {
		ids = append(ids, rank.instance.ID)
	}
	reads, err := st.InstanceModelFiles(ids)
	if err != nil {
		return err
	}
	for _, id := range ids {
		before := len(facts.ResolvedRevisions)
		for _, read := range reads[id] {
			if read.ModelID != model.ID {
				continue
			}
			file, err := st.ModelFileByID(read.ModelFileID)
			if err != nil {
				return err
			}
			facts.ResolvedRevisions = append(facts.ResolvedRevisions, file.Revision)
			if facts.WeightBytes == 0 {
				facts.WeightBytes = file.SizeBytes
			}
		}
		if len(facts.ResolvedRevisions) == before {
			facts.ResolvedRevisions = append(facts.ResolvedRevisions, model.Revision)
		}
	}
	in.Model = facts
	in.KVBytesPerToken = planning.CatalogKVBytesPerToken(st, nil, model, in.Engine)
	return nil
}

func firstNonEmptyText(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
