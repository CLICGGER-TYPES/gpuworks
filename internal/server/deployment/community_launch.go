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
	resolver resolverReading     // the placement resolver of the template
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
	unresolved, err := l.unresolvedParts(spec)
	if err != nil {
		return nil, err
	}
	maps.Copy(out, unresolved)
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

// openSetting is a setting of a launch that refers to variables of the
// placement resolver.
type openSetting struct {
	field string
	name  string // what the reference belongs to: "KEY=" of a variable, "--option " of an argument (ownOptions)
	text  string // as the template or the deployment wrote it
}

func (o openSetting) part() string { return "unresolved|" + o.field + "|" + o.name + o.text }

// opens reports whether a setting of the launch gets a value nobody can state
// for all cards where its text refers to name. With a resolver that is any
// variable the platform does not state itself; in a script it is one the
// resolver can answer with, because another name belongs to the shell. So does
// a bare name in a command of the deployment that the template does not use.
func (l judgedLaunch) opens(script bool) func(name string) bool {
	params := l.input.Params
	names := placement.References(slices.Concat(params.TemplateArgs, slices.Collect(maps.Values(params.TemplateEnv)), l.input.Entrypoint, l.input.PreStartArgv)...)
	return func(name string) bool {
		switch {
		case l.resolver.present && (script || placement.PlatformVariable(name)):
			return l.resolver.states(name)
		case placement.PlatformVariable(name):
			return false
		}
		return strings.HasPrefix(name, placement.VariablePrefix) || slices.Contains(names, name) || l.resolver.present && l.resolver.states(name)
	}
}

// ownOptions are the options the template and the deployment write in front of
// a reference. What the platform puts there is no option of the reference, and
// changes with settings that have nothing to do with it.
func (l judgedLaunch) ownOptions() map[string]bool {
	overrides := l.input.ContainerOverrides
	lists := [][]string{l.input.Params.TemplateArgs, l.input.Params.ExtraArgs, l.input.Entrypoint, l.input.PreStartArgv}
	for _, text := range []string{overrides.EntrypointDisplay, overrides.CmdDisplay} {
		if args, err := deploy.ParseArgsText(text); err == nil { // a script has no options
			lists = append(lists, args)
		}
	}
	out := map[string]bool{}
	for _, args := range lists {
		for i, arg := range args {
			if i > 0 && strings.HasPrefix(args[i-1], "-") && !strings.HasPrefix(arg, "-") && !strings.Contains(args[i-1], "=") && len(placement.References(arg)) > 0 {
				out[args[i-1]] = true
			}
		}
	}
	return out
}

// openSettings are the settings of a launch, spec, whose references are still
// there. A script is one setting for each variable it refers to. The launch is
// one keepingOwn gives, so that a reference the platform never fills in is none.
func (l judgedLaunch) openSettings(spec ic.InferenceSpec) []openSetting {
	var out []openSetting
	add := func(field, name, text string) {
		if slices.ContainsFunc(placement.References(text), l.opens(false)) {
			out = append(out, openSetting{field, name, text})
		}
	}
	script := func(field, text string, manual bool) {
		opens := l.opens(true)
		for _, name := range placement.References(text) {
			// A manual script is given the prefixed names, and the prefix may
			// stand in front of those again (placement.Prefixed, placement.Lookup).
			if opens(name) || manual && opens(placement.Canonical(name)) {
				out = append(out, openSetting{field, "", "${" + name + "}"})
			}
		}
	}
	options := l.ownOptions()
	list := func(field string, args []string) {
		for i, arg := range args {
			option := ""
			if i > 0 && options[args[i-1]] && !strings.HasPrefix(arg, "-") {
				option = args[i-1] + " "
			}
			add(field, option, arg)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(spec.Env)) {
		add("spec.env", key+"=", spec.Env[key])
	}
	list("spec.entrypoint", spec.Entrypoint)
	if len(spec.Args) == 1 && spec.Args[0] == spec.ManualCommand {
		script("spec.args", spec.ManualCommand, true)
	} else {
		list("spec.args", spec.Args)
	}
	list("spec.pre_start_argv", spec.PreStartArgv)
	script("spec.pre_start_script", spec.PreStartScript, false)
	return out
}

// unresolvedParts are the parts of a launch for the settings whose value
// nobody can state (openSettings). Since a reference in the command may also
// stand for a repository or for the option that allows remote code, the
// arguments are judged as if it did.
func (l judgedLaunch) unresolvedParts(spec ic.InferenceSpec) (map[string]string, error) {
	l, err := l.keepingOwn()
	if err != nil {
		return nil, err
	}
	marked, _, err := l.spec()
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	command := false
	for _, setting := range l.openSettings(marked) {
		out[setting.part()] = setting.field
		command = command || setting.field == "spec.args" || setting.field == "spec.entrypoint"
	}
	if !command {
		return out, nil
	}
	opens := l.opens(false)
	for _, value := range []string{"unresolved", "unresolved/unresolved"} {
		stand := func(args []string) []string {
			args = slices.Clone(args)
			for i, arg := range args {
				for _, name := range placement.References(arg) {
					if opens(name) {
						arg = strings.ReplaceAll(arg, "${"+name+"}", value)
					}
				}
				args[i] = unmarkWritten(arg)
			}
			return args
		}
		assumed := spec
		assumed.Entrypoint, assumed.Args = stand(marked.Entrypoint), stand(marked.Args)
		maps.Copy(out, officialspec.HighRiskParts(assumed))
		assumed.Args = append(assumed.Args, "--trust-remote-code")
		for part, field := range officialspec.HighRiskParts(assumed) {
			if strings.HasPrefix(part, "trust_remote_code|") {
				out["unresolved|"+part] = field
			}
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
