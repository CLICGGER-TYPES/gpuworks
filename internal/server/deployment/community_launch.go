package deployment

import (
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
)

// judgedLaunch is what a deployment of a managed template runs, as far as its
// risks go. The check of a create, its evaluation and an edit all apply the
// deployment's own container settings through spec, so a setting that is a
// risk to one of them is a risk to all.
type judgedLaunch struct {
	template   ic.InferenceSpec // the template's own content
	image      string
	args       []string // the engine's arguments when no complete command replaces them
	dockerArgs []string // the template's and the deployment's
	overrides  deploy.ContainerOverrides
}

// spec is the launch as the risk rules (officialspec.DeploymentRisks) read it.
func (l judgedLaunch) spec() (ic.InferenceSpec, error) {
	spec := l.template
	spec.Image, spec.Args, spec.DockerArgs = l.image, l.args, l.dockerArgs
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
