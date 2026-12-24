package deployment

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// judgedLaunch is what a deployment of a managed template runs, as far as its
// risks go. Its evaluation, the check of its create and an edit all judge the
// launch deploy.ResolveLaunch builds from input (spec), through risks or
// highRiskParts, so a setting that is a risk to one of them is a risk to all.
// Every field of ContainerOverrides is classified in community_launch_test.go.
type judgedLaunch struct {
	template ic.InferenceSpec // the template's content that input does not carry: weights, components, attachments
	input    deploy.ResolveLaunchInput
	mounted  map[uint]ic.Weights // the registered models the deployment mounts (mountedModels)
}

// risks are the risks of the launch (officialspec.LaunchRisks) and of what it
// mounts.
func (l judgedLaunch) risks() ([]officialspec.Exposure, error) {
	spec, launched, err := l.spec()
	if err != nil {
		return nil, err
	}
	out := officialspec.LaunchRisks(spec, launched)
	for _, mount := range l.input.ContainerOverrides.ExtraMounts {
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
	spec, _, err := l.spec()
	if err != nil {
		return nil, err
	}
	out := officialspec.HighRiskParts(spec)
	maps.Copy(out, l.unresolvedParts(spec))
	risks := l.modelMountRisks()
	for _, mount := range l.input.ContainerOverrides.ExtraMounts {
		if mount.ModelID == 0 {
			risks = append(risks, hostMountRisk(mount, mount.ReadOnly), hostMountRisk(mount, true))
		}
	}
	for _, risk := range risks {
		out[risk.ID] = risk.Field
	}
	return out, nil
}

// unresolvedParts are the parts of a launch whose template has variables with
// values nobody can state: those the resolver takes from the cards
// (resolverVariables), or all of them where there is no resolver to read. Each
// argument and variable that holds such a reference is a part. Since the
// reference may also stand for a repository or for the option that allows
// remote code, the arguments are judged as if it did.
func (l judgedLaunch) unresolvedParts(spec ic.InferenceSpec) map[string]string {
	params := l.input.Params
	names := placement.References(slices.Concat(params.TemplateArgs, slices.Collect(maps.Values(params.TemplateEnv)), l.input.Entrypoint)...)
	platform := func(name string) bool {
		// A resolver may state the counts in place of the platform. With one,
		// only a count it states from the cards is left as a reference.
		return placement.LaunchOwned(name) || l.input.PlacementVariables == nil && placement.PlatformVariable(name)
	}
	open := func(text string) bool {
		return slices.ContainsFunc(placement.References(text), func(name string) bool {
			// A bare name in a script the template does not use is the shell's.
			return !platform(name) && (strings.HasPrefix(name, placement.VariablePrefix) || slices.Contains(names, name))
		})
	}
	out := map[string]string{}
	add := func(field, text string) { out[unresolvedPart(field, text)] = field }
	for key, value := range spec.Env {
		if open(value) {
			add("spec.env", key+"="+value)
		}
	}
	command := slices.Concat(spec.Entrypoint, spec.Args)
	if !slices.ContainsFunc(command, open) {
		return out
	}
	for _, arg := range command {
		if open(arg) {
			add("spec.args", arg)
		}
	}
	for _, value := range []string{"unresolved", "unresolved/unresolved"} {
		stand := func(args []string) []string {
			args = slices.Clone(args)
			for i, arg := range args {
				for _, name := range placement.References(arg) {
					if reference := "${" + name + "}"; open(reference) {
						arg = strings.ReplaceAll(arg, reference, value)
					}
				}
				args[i] = arg
			}
			return args
		}
		assumed := spec
		assumed.Entrypoint, assumed.Args = stand(spec.Entrypoint), stand(spec.Args)
		maps.Copy(out, officialspec.HighRiskParts(assumed))
		assumed.Args = append(assumed.Args, "--trust-remote-code")
		for part, field := range officialspec.HighRiskParts(assumed) {
			if strings.HasPrefix(part, "trust_remote_code|") {
				out["unresolved|"+part] = field
			}
		}
	}
	return out
}

func unresolvedPart(field, text string) string { return "unresolved|" + field + "|" + text }

// modelMountRisks are the risks of where the deployment itself mounts weights:
// its own model at another path, and further registered models.
func (l judgedLaunch) modelMountRisks() []officialspec.Exposure {
	var out []officialspec.Exposure
	add := func(field string, weights ic.Weights, target string) {
		if risk, ok := officialspec.ModelMountRisk("container_overrides."+field, weights, target); ok {
			out = append(out, risk)
		}
	}
	overrides := l.input.ContainerOverrides
	add("model_mount_path", l.template.Weights, overrides.ModelMountPath)
	for _, mount := range overrides.ExtraMounts {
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

// spec is the launch as the risk rules (officialspec.LaunchRisks) read it, and
// the container options it starts with, the platform's own included.
func (l judgedLaunch) spec() (ic.InferenceSpec, []string, error) {
	spec, overrides := l.template, l.input.ContainerOverrides
	launch, err := deploy.ResolveStatedLaunch(l.input)
	if err != nil {
		return spec, nil, err
	}
	command, err := deploy.ResolveEffectiveCommand(overrides, l.input.Entrypoint)
	if err != nil {
		return spec, nil, err
	}
	spec.Image = l.input.Image
	spec.DockerArgs = slices.Concat(l.input.TemplateDockerArgs, overrides.DockerArgs)
	spec.Env, spec.PreStartArgv, spec.PreStartScript = launch.Env, launch.PreStartArgv, launch.PreStartScript
	// Where these models are mounted is judged by modelMountRisks.
	spec.Components = slices.Clone(l.template.Components)
	for _, id := range overrides.ModelMountIDs() {
		weights := l.weightsOf(id)
		spec.Components = append(spec.Components, ic.Component{Name: weights.Sources[0].RepoID, Weights: weights})
	}

	// The command. A template's script that does not run is not in it.
	spec.Entrypoint, spec.Args, spec.ManualCommand = nil, launch.Argv, ""
	stated := strings.TrimSpace(overrides.CmdDisplay) != ""
	program := launch.Entrypoint
	switch {
	case launch.Script != "":
		// A shell script, not an argument list. It runs in place of any
		// entrypoint.
		spec.ManualCommand, spec.Args = launch.Script, []string{launch.Script}
		return spec, launch.DockerArgs, nil
	case len(command.Entrypoint) > 0:
		spec.Entrypoint = launch.Entrypoint
	case command.Mode == deploy.CommandEngine:
		// The engine's own program is no custom entrypoint, but may hold the
		// arguments (SGLang). A complete command stands in front of them here:
		// its first argument may be the engine's positional model.
		var kept []string
		program, kept = deploy.SplitCommandForEngine(l.input.Engine.Name(), deploy.ResolvedLaunch{Entrypoint: launch.Entrypoint})
		if stated {
			spec.Args = slices.Concat(launch.Argv, kept)
		} else {
			spec.Args = slices.Concat(kept, launch.Argv)
		}
	case command.Mode == deploy.CommandManual && stated:
		// The command names its program itself.
		spec.Args = slices.Concat(launch.Entrypoint, launch.Argv)
	default:
		spec.ManualCommand = imageEntrypoint
	}
	if stated {
		text := deploy.FormatArgsText(slices.Concat(program, launch.Argv))
		spec.ManualCommand = strings.TrimSpace(spec.ManualCommand + " " + text)
	}
	return spec, launch.DockerArgs, nil
}
