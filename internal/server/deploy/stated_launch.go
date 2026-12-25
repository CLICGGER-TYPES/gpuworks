package deploy

import placementeval "gpuworks.ai/gpuworks/internal/server/placement"

// StatedLaunch is a resolved launch reduced to what its template and its
// deployment state, for judging what it runs. The preparation and the
// environment leave out what the platform adds itself. Facts that belong to
// one rank or that the platform chooses (ports, addresses, the model's mount
// and its served name) are written as their ${GPUWORKS_NAME} references, so
// launches that differ only in them read the same. DockerArgs are the whole
// launch's. Nothing waits for such a launch to start, so it has no startup
// budget, its tensor degree is not compared with the resolver's, and it is not
// refused for a preparation that cannot run (rejectUnrunnableLaunch).
type StatedLaunch struct {
	ResolvedLaunch
	// Script is the complete manual script with its variables filled in, ""
	// for any other command.
	Script string
}

// ResolveStatedLaunch is ResolveLaunch for judging the launch of input instead
// of starting it. With AllowUnresolved, a variable of the template that
// PlacementVariables does not have stays as its ${NAME} reference.
func ResolveStatedLaunch(input ResolveLaunchInput) (StatedLaunch, error) {
	params := &input.Params
	params.Symbolic = true
	params.ModelPath = variableReference(placementeval.VarModelPath)
	params.ServedName = variableReference(placementeval.VarServedModelName)
	params.Quick.ServedModelName = nil
	if params.MasterAddr != "" {
		params.MasterAddr = variableReference(placementeval.VarMasterAddr)
	}
	input.TargetValidation = CollectTargetCapabilities
	var stated StatedLaunch
	input.stated = &stated
	launch, err := ResolveLaunch(input)
	if err != nil {
		return StatedLaunch{}, err
	}
	launch.PreStartScript = stated.PreStartScript
	env := map[string]string{}
	for _, layer := range []map[string]string{input.Params.TemplateEnv, input.ContainerOverrides.Env} {
		for key := range layer {
			if value, ok := launch.Env[key]; ok {
				env[key] = value
			}
		}
	}
	launch.Env = env
	stated.ResolvedLaunch = launch
	return stated, nil
}
