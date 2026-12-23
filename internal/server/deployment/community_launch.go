package deployment

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// judgedLaunch is what a deployment of a managed template runs, as far as its
// risks go. The check of a create, its evaluation and an edit all apply the
// deployment's own container settings through risks or highRiskParts, so a
// setting that is a risk to one of them is a risk to all.
type judgedLaunch struct {
	template   ic.InferenceSpec // the template's own content
	image      string
	args       []string // the engine's arguments when no complete command replaces them
	dockerArgs []string // the template's and the deployment's
	overrides  deploy.ContainerOverrides
	mounted    []ic.Component // the registered models overrides mounts (mountedModels)
}

// risks are the risks of the launch (officialspec.DeploymentRisks) and of the
// host directories and volumes it mounts.
func (l judgedLaunch) risks() ([]officialspec.Exposure, error) {
	spec, err := l.spec()
	if err != nil {
		return nil, err
	}
	out := officialspec.DeploymentRisks(spec)
	for _, mount := range l.overrides.ExtraMounts {
		if mount.ModelID == 0 {
			out = append(out, hostMountRisk(mount, mount.ReadOnly))
		}
	}
	return out, nil
}

// highRiskParts are the high risks by what makes each of them one
// (officialspec.HighRiskParts), a mount being one part. A writable mount also
// has the part of the read-only one, which it includes.
func (l judgedLaunch) highRiskParts() (map[string]string, error) {
	spec, err := l.spec()
	if err != nil {
		return nil, err
	}
	out := officialspec.HighRiskParts(spec)
	for _, mount := range l.overrides.ExtraMounts {
		if mount.ModelID != 0 {
			continue
		}
		for _, risk := range []officialspec.Exposure{hostMountRisk(mount, mount.ReadOnly), hostMountRisk(mount, true)} {
			out[risk.ID] = risk.Field
		}
	}
	return out, nil
}

func hostMountRisk(mount deploy.ContainerMount, readOnly bool) officialspec.Exposure {
	source := strings.TrimSpace(mount.HostPath)
	if source == "" {
		source = "volume " + mount.Volume
	}
	return officialspec.HostMountRisk(source, strings.TrimSpace(mount.ContainerPath), readOnly)
}

// mountedModels are the registered models the deployment mounts, as components
// of its launch: the engine loads code from them as from the template's own.
// Only the ID of a Hugging Face or ModelScope repository says who published a
// model; any other model, and one that is no longer registered, is named so
// that it does not read as a repository.
func (s *Service) mountedModels(overrides deploy.ContainerOverrides) ([]ic.Component, error) {
	var out []ic.Component
	for _, id := range overrides.ModelMountIDs() {
		source := ic.WeightSource{Provider: "model", RepoID: fmt.Sprintf("#%d", id)}
		model, err := s.d.Store.GetModel(id)
		switch {
		case errors.Is(err, store.ErrNotFound):
		case err != nil:
			return nil, internal(err)
		case model.Source == "huggingface" || model.Source == "modelscope":
			source = ic.WeightSource{Provider: model.Source, RepoID: model.SourceID, Revision: model.Revision, Subfolder: model.ArtifactSubfolder}
		default:
			source.Provider, source.RepoID = model.Source, fmt.Sprintf("#%d %s", id, model.DisplayName())
		}
		out = append(out, ic.Component{Name: source.RepoID, Weights: ic.Weights{Sources: []ic.WeightSource{source}}})
	}
	return out, nil
}

// spec is the launch as the risk rules (officialspec.DeploymentRisks) read it.
func (l judgedLaunch) spec() (ic.InferenceSpec, error) {
	spec := l.template
	spec.Image, spec.Args, spec.DockerArgs = l.image, l.args, l.dockerArgs
	spec.Components = slices.Concat(l.template.Components, l.mounted)
	spec.Env = make(map[string]string, len(l.template.Env)+len(l.overrides.Env))
	for key, value := range l.template.Env {
		if !slices.ContainsFunc(l.overrides.EnvUnset, func(unset string) bool { return strings.TrimSpace(unset) == key }) {
			spec.Env[key] = value
		}
	}
	for key, value := range l.overrides.Env {
		spec.Env[key] = value
	}
	command, err := deploy.ResolveEffectiveCommand(l.overrides, l.template.Entrypoint)
	if err != nil {
		return spec, err
	}
	spec.Entrypoint = command.Entrypoint
	display := strings.TrimSpace(l.overrides.CmdDisplay)
	if display == "" {
		return spec, nil
	}
	if l.overrides.CommandIncludesPreparation {
		spec.PreStartArgv, spec.PreStartScript = nil, ""
	}
	// The complete command replaces the engine's arguments.
	if command.Mode == deploy.CommandManual {
		// A shell script, not an argument list.
		spec.ManualCommand, spec.Args = display, []string{display}
		return spec, nil
	}
	if spec.Args, err = deploy.ParseCommandDisplay(deploy.ParamFieldContainerCmd, display); err != nil {
		return spec, err
	}
	// Whether the image's own entrypoint is the engine or only a wrapper that
	// runs any program is not known here.
	if command.Mode == deploy.CommandImageEntry {
		spec.ManualCommand = display
	}
	return spec, nil
}
