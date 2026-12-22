package deployment

import (
	"encoding/json"
	"errors"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// RequestExample is how to call deployment dep: the first operation its
// model declares (inferenceapi.ModelContract, in the model's own order), or,
// when it declares none, the first route of the deployment's own interface
// (inferenceapi.DeploymentRoutes), as
// inferenceapi.BuildExample renders it for the deployment's served name -
// the one source of example requests, the playground's too. baseURL is the
// origin the snippets send to ("": the GPUWORKS_URL environment variable the
// playground's snippets read); the API key stays a placeholder either way.
//
// A base URL that is not an http or https origin is a wrong request; a model
// that declares no operation has no request to show, which is the
// deployment's present state.
func RequestExample(st *store.Store, dep *store.Deployment, model *store.Model, baseURL string) (inferenceapi.Example, error) {
	var at *inferenceapi.ExampleBaseURL
	if baseURL != "" {
		parsed, err := inferenceapi.ParseExampleBaseURL(baseURL)
		if err != nil {
			return inferenceapi.Example{}, invalid(productError(messages.ErrorDeploymentExampleBaseURLInvalid,
				"base_url must be an http or https origin (scheme and host only)", map[string]any{"max_length": inferenceapi.MaxExampleBaseURLLength}))
		}
		at = &parsed
	}
	contract := inferenceapi.WithTemplateSpeechExamples(st, dep, RequestCompositionContract(dep, model))
	if len(contract.Operations) == 0 {
		// A callable engine with interfaces of its own: its first declared
		// route, on the deployment's own address.
		if routes := inferenceapi.DeploymentRoutes(dep); len(routes) > 0 {
			example, err := inferenceapi.BuildRouteExample(routes[0], dep.ServedName, at)
			if err != nil {
				return inferenceapi.Example{}, internal(errors.Join(errors.New("build the deployment's request example"), err))
			}
			return example, nil
		}
		name := ""
		if model != nil {
			name = model.Name
		}
		return inferenceapi.Example{}, conflict(productError(messages.ErrorDeploymentOperationsUndeclared,
			"the deployment's model declares no inference operation", map[string]any{"model": name}))
	}
	operation := contract.Operations[0]
	var (
		example inferenceapi.Example
		err     error
	)
	if at != nil {
		example, err = inferenceapi.BuildExampleAt(operation, dep.ServedName, *at)
	} else {
		example, err = inferenceapi.BuildExample(operation, dep.ServedName)
	}
	if err != nil {
		return inferenceapi.Example{}, internal(errors.Join(errors.New("build the deployment's request example"), err))
	}
	return example, nil
}

// RequestCompositionContract combines the current model operations with the
// per-turn arguments accepted by the runner chosen when the deployment was
// created. This snapshot carries the startup template serving those arguments.
func RequestCompositionContract(dep *store.Deployment, model *store.Model) inferenceapi.Contract {
	contract := inferenceapi.ModelContract(model)
	if dep == nil || dep.TemplateID == 0 {
		return contract
	}
	return inferenceapi.WithTemplateUserTurnKwargs(contract, selectedTurnKwargsContract(dep.CatalogSelectionSnapshot))
}

func selectedTurnKwargsContract(snapshot string) inferenceapi.Contract {
	// Existing deployments and most templates have no per-turn arguments.
	if !strings.Contains(snapshot, `"user_turn_kwargs"`) {
		return inferenceapi.Contract{}
	}
	var selection struct {
		API inferenceapi.Contract `json:"api"`
	}
	if err := json.Unmarshal([]byte(snapshot), &selection); err != nil {
		return inferenceapi.Contract{}
	}
	contract, err := inferenceapi.NormalizeContract(selection.API)
	if err != nil {
		return inferenceapi.Contract{}
	}
	return contract
}
