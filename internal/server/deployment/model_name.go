package deployment

import (
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// trimServedName settles the request's public name. Left empty, the
// deployment is served under the model's name and its engine answers under
// its default (namedAfterModelMount).
func trimServedName(req *dto.DeployRequest) {
	req.ServedName = strings.TrimSpace(req.ServedName)
}

// editServedName keeps an explicit served name on an edit and falls back to
// the deployment's stored name when the draft leaves it unset.
func editServedName(requested, stored string) string {
	if requested = strings.TrimSpace(requested); requested != "" {
		return requested
	}
	return stored
}

// distributedServedName supplies the public name to the rank's template
// while preserving the engine's model-mount default when the user left the
// name empty. The model is already resolved or was read without registering it.
func distributedServedName(req *dto.DeployRequest, model *store.Model, quick *deploy.LaunchConfig) string {
	if servedName := strings.TrimSpace(req.ServedName); servedName != "" || model == nil {
		return servedName
	}
	namedAfterModelMount(req, quick)
	return model.Name
}

// namedAfterModelMount records in a new deployment's launch configuration
// that it has no alias, so its engine is named after the model mount rather
// than the public name (deploy.Params.EngineServedName). It is the server's
// to write: a request names the engine with served_name, and the key in
// quick_params is refused (deploy.RequestQuickParams). An edit keeps what
// the deployment stored.
func namedAfterModelMount(req *dto.DeployRequest, quick *deploy.LaunchConfig) {
	if strings.TrimSpace(req.ServedName) == "" {
		cleared := ""
		quick.ServedModelName = &cleared
	}
}
