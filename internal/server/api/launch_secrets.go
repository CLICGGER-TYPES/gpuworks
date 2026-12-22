package api

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/aihelper"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A deployment's launch configuration holds what its deployer typed: a
// registry token in its environment, an engine key after --api-key. Who may
// edit the deployment reads it as it is stored, because the edit sends it
// back; every other caller reads it with the secrets masked (deploy.Redact*)
// and is refused the answers that exist to carry it, the draft and an export
// of named environment values (ADR 0133, 2026-12-22 supplement).

// launchSecretsEffect is what a token's scope has to reach to read launch
// secrets: the effect of the edit itself, PUT /deployments/{id}.
//
// It is not the declared effect of deployments.update, which is the most any
// route of that action does (it deletes schedule entries too, so it is
// irreversible): judged by that, a recoverable token could write an edit but
// not read the draft the edit sends back.
func launchSecretsEffect() aihelper.Effect {
	return routeEffect(http.MethodPut, "/api/v1/deployments/{id}", nil)
}

// readsLaunchSecrets reports whether an answer to r may carry a deployment's
// launch secrets: the caller may edit deployments - the role, the
// restrictions and the token's scope - and is not the assistant, whose reads
// go to a model. Ask once per request, not per row.
func (a *apiHandlers) readsLaunchSecrets(r *http.Request) bool {
	id, ok := r.Context().Value(identityKey{}).(identity)
	if !ok {
		var err error
		if id, err = a.authenticateIdentity(r); err != nil {
			return false
		}
	}
	return id.claims.May(auth.ActionDeploymentsUpdate) && tokenAllows(id.token, launchSecretsEffect()) && !isAssistantRead(r)
}

// requireLaunchSecrets is readsLaunchSecrets for an answer that is refused
// rather than masked, writing the refusal itself: the token's, the action's,
// or the assistant's, which MCP tools get too: their requests go through the
// same reader.
func (a *apiHandlers) requireLaunchSecrets(w http.ResponseWriter, r *http.Request) bool {
	id, ok := a.requestIdentity(w, r)
	if !ok {
		return false
	}
	if refusal := tokenRefusal(id.token, launchSecretsEffect()); refusal != nil {
		writeErr(w, http.StatusForbidden, refusal)
		return false
	}
	if !a.requireAction(w, r, auth.ActionDeploymentsUpdate) {
		return false
	}
	if isAssistantRead(r) {
		writeProductError(w, http.StatusForbidden, ErrorAssistantLaunchSecretsRefused, "the AI assistant and MCP do not read a deployment's environment values; an export without include_env works", nil)
		return false
	}
	return true
}

// deploymentAnswer is d with its instances as the caller of r reads it.
func (a *apiHandlers) deploymentAnswer(r *http.Request, d *store.Deployment) dto.Deployment {
	out := a.deploymentDTO(d, true)
	if !a.readsLaunchSecrets(r) {
		maskDeployment(&out)
	}
	return out
}

// maskDeployment masks the launch secrets of a deployment and its instances.
// It changes the DTO in place: the mapper decoded every value it holds from
// the row's text, so nothing else reads them.
func maskDeployment(d *dto.Deployment) {
	d.ExtraArgs = deploy.RedactLaunchArgsText(d.ExtraArgs)
	d.QuickParams = deploy.RedactLaunchValues(d.QuickParams)
	if snapshot, ok := d.CatalogSelectionSnapshot.(map[string]any); ok {
		for _, key := range []string{"extra_args", "entrypoint", "pre_start_argv", "docker_args", "env", "pre_start_script"} {
			if value, stated := snapshot[key]; stated {
				snapshot[key] = maskDecoded(value)
			}
		}
	}
	maskInstances(d.Instances)
}

// maskDecoded masks a decoded JSON value of a launch: a list of words as an
// argv, where a flag's secret is the next word, and anything else by its keys
// and its text.
func maskDecoded(value any) any {
	if list, ok := value.([]any); ok {
		words := make([]string, 0, len(list))
		for _, item := range list {
			if word, ok := item.(string); ok {
				words = append(words, word)
			}
		}
		if len(words) == len(list) {
			return deploy.RedactLaunchArgv(words)
		}
	}
	return deploy.RedactLaunchValues(map[string]any{"value": value})["value"]
}

// maskInstances masks the launch secrets of instances, in place.
func maskInstances(items []dto.Instance) {
	for i := range items {
		in := &items[i]
		in.Env = deploy.RedactLaunchEnv(in.Env)
		in.Entrypoint = deploy.RedactLaunchArgv(in.Entrypoint)
		in.Argv = deploy.RedactLaunchArgv(in.Argv)
		in.PreStartArgv = deploy.RedactLaunchArgv(in.PreStartArgv)
		in.PreStartScript = deploy.RedactLaunchText(in.PreStartScript)
		in.DockerArgs = deploy.RedactLaunchArgv(in.DockerArgs)
		in.ModelMount = deploy.RedactLaunchText(in.ModelMount)
		for j := range in.Mounts {
			mount := &in.Mounts[j]
			mount.Source = deploy.RedactLaunchText(mount.Source)
			mount.Volume = deploy.RedactLaunchText(mount.Volume)
			mount.Target = deploy.RedactLaunchText(mount.Target)
		}
	}
}

// maskChanges hides, in an edit's plan, the values of the launch fields that
// hold a secret, the way an environment variable's are hidden for everyone:
// masked, with no value on either side. A container override (a command, an
// entrypoint, docker arguments) is hidden whatever it holds.
func maskChanges(changes []dto.DeploymentChange) {
	for i := range changes {
		c := &changes[i]
		hidden := false
		switch {
		case c.Field == "extra_args":
			hidden = deploy.RedactLaunchArgsText(c.From) != c.From || deploy.RedactLaunchArgsText(c.To) != c.To
		case strings.HasPrefix(c.Field, "quick_params."):
			key := strings.TrimPrefix(c.Field, "quick_params.")
			hidden = deploy.RedactLaunchEnv(map[string]string{key: c.From})[key] != c.From ||
				deploy.RedactLaunchEnv(map[string]string{key: c.To})[key] != c.To
		case strings.HasPrefix(c.Field, "container_overrides."):
			hidden = true
		}
		if hidden {
			c.From, c.To, c.Masked = "", "", true
		}
	}
}

// benchmarkAnswers are runs as the caller of r reads them. A run's target
// snapshot records the command its instance ran with.
func (a *apiHandlers) benchmarkAnswers(r *http.Request, runs []benchmarkDTO) []benchmarkDTO {
	if a.readsLaunchSecrets(r) {
		return runs
	}
	for i := range runs {
		runs[i].TargetSnapshot = maskTargetSnapshot(runs[i].TargetSnapshot)
	}
	return runs
}

// benchmarkAnswer is benchmarkAnswers for one run.
func (a *apiHandlers) benchmarkAnswer(r *http.Request, run benchmarkDTO) benchmarkDTO {
	return a.benchmarkAnswers(r, []benchmarkDTO{run})[0]
}

// maskTargetSnapshot masks the launch secrets of a benchexec.Snapshot. One
// that holds none keeps its bytes, and so does text that is not JSON, which
// no answer can encode.
func maskTargetSnapshot(raw json.RawMessage) json.RawMessage {
	var document map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &document) != nil {
		return raw
	}
	changed := false
	for _, key := range []string{"entrypoint", "argv", "docker_args"} {
		value, stated := document[key]
		if !stated {
			continue
		}
		var words []string
		if json.Unmarshal(value, &words) != nil {
			delete(document, key)
			changed = true
			continue
		}
		masked := deploy.RedactLaunchArgv(words)
		if slices.Equal(masked, words) {
			continue
		}
		document[key], changed = json.RawMessage(jsonStr(masked)), true
	}
	if value, stated := document["env"]; stated {
		var env map[string]string
		if json.Unmarshal(value, &env) != nil {
			delete(document, "env")
			changed = true
		} else if masked := deploy.RedactLaunchEnv(env); !maps.Equal(masked, env) {
			document["env"], changed = json.RawMessage(jsonStr(masked)), true
		}
	}
	if !changed {
		return raw
	}
	return json.RawMessage(jsonStr(document))
}
