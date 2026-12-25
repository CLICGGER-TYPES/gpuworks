package deployment

import (
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Creation preflights before resolving/registering template weights. Defer
// contract-derived defaults until the existing resolver has selected the actual
// model (including ready mirrors and primary component substitutions).
func (s *Service) materializeCreateLaunch(engine string, req *dto.DeployRequest, selection templateSelection, cards []deploy.CardFacts, version string) (deploy.Materialized, error) {
	selection.APIContract = nil
	return materializeDeployRequest(engine, req, selection, cards, version)
}

// EditableExtraArgs projects only the stored row. Older rows have no marker
// and are intentionally indistinguishable from hand-written arguments.
func EditableExtraArgs(dep *store.Deployment) string {
	text, _ := deploy.SplitStoredTaskArgs(dep.Engine, dep.ExtraArgs, dep.GeneratedTaskArgs)
	return text
}

func newEditLaunchBase(dep *store.Deployment, quick deploy.LaunchConfig) *editLaunchBase {
	text, generated := deploy.SplitStoredTaskArgs(dep.Engine, dep.ExtraArgs, dep.GeneratedTaskArgs)
	return &editLaunchBase{
		Quick: quick, Stored: dep, Generated: generated,
		Args: deploy.StoredLaunchConfig{Engine: dep.Engine, ExtraArgsText: text},
	}
}

// MaterializeEditedLaunch uses the same preparation as evaluation, with the
// stored recipe and the request path used by PUT and its dry run.
func (s *Service) MaterializeEditedLaunch(engine string, req *dto.DeployRequest, dep *store.Deployment, model *store.Model, snapshot deploy.CatalogSelection, node *store.Node, quick deploy.LaunchConfig) (deploy.Materialized, error) {
	base := newEditLaunchBase(dep, quick)
	base.FieldRoot = "deployment."
	selection := restoreTemplateSelection(snapshot)
	if selection.Spec == nil {
		applyCurrentModelAPIContract(&selection, model)
	} else {
		// PUT keeps the stored template layer verbatim.
		selection.APIContract = nil
	}
	image := strings.TrimSpace(req.Image)
	if image == "" {
		image = dep.Image
	}
	return materializeDeployRequestWithBase(engine, req, selection, DeployTargetCards(node, req.Placement), s.imageEngineVersion(engine, image), base)
}

func requestPoolingTask(engine, version string, req *dto.DeployRequest, selection templateSelection, command deploy.EffectiveCommand, extra []string, base *editLaunchBase) ([]string, []messages.Warning) {
	cmd, _ := req.ContainerOverrides["cmd_display"].(string)
	if !usesTaskArgs(command, cmd) {
		return nil, nil
	}
	if version == "" && req.Image != "" {
		version = deploy.PoolingVersionFromTag(engine, req.Image)
	}
	if selection.Spec != nil {
		return deploy.PoolingTaskArgs(engine, version, selection.APIContract, selection.ExtraArgs, extra), nil
	}
	sameTarget := base != nil && base.sameTaskTarget(engine, req.Image)
	if deploy.OverridesPoolingTask(engine, extra) {
		if sameTarget && sameStoredExtraArgs(engine, extra, &base.Args) {
			return nil, nil // Do not require confirmation for an unrelated edit.
		}
		return nil, deploy.PoolingTaskWarnings(engine, version, extra)
	}
	if sameTarget {
		// Changes to the model's metadata must not reconfigure an existing
		// deployment. Re-derive only when an explicit selector was removed.
		previous, err := deploy.ParseArgsText(base.Args.ExtraArgsText)
		if err == nil && !deploy.OverridesPoolingTask(engine, previous) {
			return base.Generated, nil
		}
	}
	var previous []string
	if base != nil && base.Args.Engine == engine {
		previous = base.Generated
	}
	task, warnings := deploy.ResolvePoolingTask(engine, version, selection.APIContract, previous, selection.ExtraArgs)
	if base != nil && !slices.Equal(base.Generated, task) {
		warnings = append(warnings, messages.NewWarning(messages.WarningPoolingTaskChanged, map[string]any{
			"from": deploy.FormatArgsText(base.Generated), "to": deploy.FormatArgsText(task),
		}))
	}
	return task, warnings
}

// Both engine and image-entry modes take the generated parameter vector.
func usesTaskArgs(command deploy.EffectiveCommand, cmd string) bool {
	return command.InterpretEngineDialect && len(command.Entrypoint) == 0 && strings.TrimSpace(cmd) == ""
}

func (b *editLaunchBase) sameTaskTarget(engine, image string) bool {
	was := planning.LaunchSourceFromDeployment(b.Stored)
	command, err := deploy.ResolveEffectiveCommand(was.Overrides, nil)
	return err == nil && usesTaskArgs(command, was.Overrides.CmdDisplay) && engine == b.Args.Engine &&
		(strings.TrimSpace(image) == "" || strings.TrimSpace(image) == was.Image)
}
