package deployment

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// judgedLaunch is what a deployment of a managed template runs, as far as its
// risks go. The check of a create, its evaluation and an edit all apply the
// deployment's own container settings through risks or highRiskParts, so a
// setting that is a risk to one of them is a risk to all. Every field of
// ContainerOverrides is classified in community_launch_test.go.
type judgedLaunch struct {
	template ic.InferenceSpec // the template's own content
	image    string
	engine   engineCommand
	// launchedDockerArgs are the container options of the launch with the ones
	// the platform added; empty when only the stated ones are known.
	launchedDockerArgs []string
	overrides          deploy.ContainerOverrides
	mounted            map[uint]ic.Weights // the registered models overrides mounts (mountedModels)
}

// engineCommand is the command the engine adapter builds: the engine's own
// program, the arguments that stay behind it when the deployment states a
// complete command in engine mode, and the ones that command replaces.
type engineCommand struct {
	program, kept, args []string
}

func engineCommandOf(engine string, launch deploy.ResolvedLaunch) engineCommand {
	program, kept := deploy.SplitCommandForEngine(engine, deploy.ResolvedLaunch{Entrypoint: launch.Entrypoint})
	return engineCommand{program, kept, launch.Argv}
}

// risks are the risks of the launch (officialspec.LaunchRisks) and of what it
// mounts.
func (l judgedLaunch) risks() ([]officialspec.Exposure, error) {
	spec, err := l.spec()
	if err != nil {
		return nil, err
	}
	launched := l.launchedDockerArgs
	if len(launched) == 0 {
		launched = spec.DockerArgs
	}
	out := officialspec.LaunchRisks(spec, launched)
	for _, mount := range l.overrides.ExtraMounts {
		if mount.ModelID == 0 {
			out = append(out, hostMountRisk(mount, mount.ReadOnly))
		}
	}
	return append(out, l.modelMountRisks()...), nil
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
	risks := l.modelMountRisks()
	for _, mount := range l.overrides.ExtraMounts {
		if mount.ModelID == 0 {
			risks = append(risks, hostMountRisk(mount, mount.ReadOnly), hostMountRisk(mount, true))
		}
	}
	for _, risk := range risks {
		out[risk.ID] = risk.Field
	}
	// What the template's placement resolver puts into a variable is not known
	// to an edit. Such a variable is a part of its own, so an edit that brings
	// back one the deployment left out is refused.
	for key, value := range l.template.Env {
		if spec.Env[key] == value && slices.ContainsFunc(placement.References(value), func(name string) bool { return !placement.PlatformVariable(name) }) {
			out["resolver_env|spec.env|"+key+"="+value] = "spec.env"
		}
	}
	return out, nil
}

// modelMountRisks are the risks of where the deployment itself mounts weights:
// its own model at another path, and further registered models.
func (l judgedLaunch) modelMountRisks() []officialspec.Exposure {
	var out []officialspec.Exposure
	add := func(field string, weights ic.Weights, target string) {
		if risk, ok := officialspec.ModelMountRisk("container_overrides."+field, weights, target); ok {
			out = append(out, risk)
		}
	}
	add("model_mount_path", l.template.Weights, l.overrides.ModelMountPath)
	for _, mount := range l.overrides.ExtraMounts {
		if mount.ModelID != 0 {
			add("extra_mounts", l.weightsOf(mount.ModelID), mount.ContainerPath)
		}
	}
	return out
}

// weightsOf are the weights of a mounted model. One that mountedModels did not
// describe has an unknown publisher.
func (l judgedLaunch) weightsOf(id uint) ic.Weights {
	if weights, ok := l.mounted[id]; ok {
		return weights
	}
	return unknownWeights("model", id, "")
}

func unknownWeights(source string, id uint, name string) ic.Weights {
	return ic.Weights{Sources: []ic.WeightSource{{Provider: source, RepoID: strings.TrimSpace(fmt.Sprintf("#%d %s", id, name))}}}
}

func hostMountRisk(mount deploy.ContainerMount, readOnly bool) officialspec.Exposure {
	source := strings.TrimSpace(mount.HostPath)
	if source == "" {
		source = "volume " + mount.Volume
	}
	return officialspec.HostMountRisk(source, strings.TrimSpace(mount.ContainerPath), readOnly)
}

// mountedModels are the weights of the registered models the deployment
// mounts, by model: the engine loads code from them as from the template's own.
// Only the ID of a Hugging Face or ModelScope repository says who published a
// model; any other model, and one that is no longer registered, is named so
// that it does not read as a repository.
func (s *Service) mountedModels(overrides deploy.ContainerOverrides) (map[uint]ic.Weights, error) {
	out := map[uint]ic.Weights{}
	for _, id := range overrides.ModelMountIDs() {
		model, err := s.d.Store.GetModel(id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			out[id] = unknownWeights("model", id, "")
		case err != nil:
			return nil, internal(err)
		case model.Source == "huggingface" || model.Source == "modelscope":
			out[id] = ic.Weights{Sources: []ic.WeightSource{{Provider: model.Source, RepoID: model.SourceID, Revision: model.Revision, Subfolder: model.ArtifactSubfolder}}}
		default:
			out[id] = unknownWeights(model.Source, id, model.DisplayName())
		}
	}
	return out, nil
}

// imageEntrypoint stands for the program an image starts by itself, which is
// not known here: the engine, or a wrapper that runs any program.
const imageEntrypoint = "<image entrypoint>"

// spec is the launch as the risk rules (officialspec.LaunchRisks) read it.
func (l judgedLaunch) spec() (ic.InferenceSpec, error) {
	spec := l.template
	spec.Image, spec.Args = l.image, slices.Concat(l.engine.kept, l.engine.args)
	spec.DockerArgs = slices.Concat(l.template.DockerArgs, l.overrides.DockerArgs)
	// Where these models are mounted is judged by modelMountRisks.
	spec.Components = slices.Clone(l.template.Components)
	for _, id := range l.overrides.ModelMountIDs() {
		weights := l.weightsOf(id)
		spec.Components = append(spec.Components, ic.Component{Name: weights.Sources[0].RepoID, Weights: weights})
	}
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
	script, argv, err := l.overrides.CompleteCommand()
	switch {
	case err != nil:
		return spec, err
	case script != "":
		// A shell script, not an argument list. Only a script takes over the
		// template's preparation, whatever the overrides say.
		if l.overrides.CommandIncludesPreparation {
			spec.PreStartArgv, spec.PreStartScript = nil, ""
		}
		spec.ManualCommand, spec.Args = script, []string{script}
		return spec, nil
	case len(argv) == 0 && (command.Mode == deploy.CommandEngine || len(command.Entrypoint) > 0):
		// The engine's own command, or its arguments behind the entrypoint,
		// which is a risk of its own.
		return spec, nil
	}
	program, prefix := command.Entrypoint, ""
	switch {
	case len(program) > 0:
	case command.Mode == deploy.CommandEngine && len(l.engine.program) > 0:
		program = l.engine.program
	case command.Mode != deploy.CommandManual || len(argv) == 0:
		// A manual command without an entrypoint names its program itself.
		prefix = imageEntrypoint + " "
	}
	spec.ManualCommand = strings.TrimSpace(prefix + deploy.FormatArgsText(slices.Concat(program, argv)))
	if len(argv) > 0 {
		// The complete command replaces the arguments behind the program. The
		// first one may be the engine's positional model, so it stays first.
		spec.Args = argv
		if command.Mode == deploy.CommandEngine && len(command.Entrypoint) == 0 {
			spec.Args = slices.Concat(argv, l.engine.kept)
		}
	}
	return spec, nil
}
