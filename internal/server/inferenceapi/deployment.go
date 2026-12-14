package inferenceapi

import (
	"encoding/json"
	"maps"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// ResolveDeploymentContract resolves the operation contract from the model's
// current editable configuration, so operation changes take effect
// immediately for proxy, Playground, and deployment views. It reads only the
// deployment's model: the Playground calls it once per request, which must
// not read the deployment's instances.
func ResolveDeploymentContract(st *store.Store, deployment *store.Deployment) Contract {
	if st == nil || deployment == nil || deployment.ModelID == 0 {
		return emptyModelContract()
	}
	model, err := st.GetModel(deployment.ModelID)
	if err != nil {
		return emptyModelContract()
	}
	return ModelContract(model)
}

// WithTemplateSpeechExamples fills missing usage-only voices from the selected
// catalog spec. Model operations can predate an update to the spec's examples.
func WithTemplateSpeechExamples(st *store.Store, dep *store.Deployment, contract Contract) Contract {
	if dep.TemplateID == 0 || dep.TemplateSpecName == "" || dep.TemplateSpecSource == "" {
		return contract
	}
	for i, op := range contract.Operations {
		if op.Type != OperationAudioSpeech || op.ExampleInput["voice"] != "" || op.RequestDefaults["voice"] != nil {
			continue
		}
		for _, field := range op.Inputs {
			if field.Name != "voice" || field.Kind != "select" || field.Multiple || field.Default != nil {
				continue
			}
			raw, err := st.TemplateSpecAPIContract(dep.TemplateID, dep.TemplateSpecSource, dep.TemplateSpecName)
			if err != nil {
				return contract
			}
			template, ok := contractFromJSON(json.RawMessage(raw))
			if !ok {
				return contract
			}
			for _, templateOp := range template.Operations {
				voice := templateOp.ExampleInput["voice"]
				if templateOp.Type == op.Type && templateOp.Endpoint == op.Endpoint && voice != "" && validateInputValue(field, voice) == nil {
					op.ExampleInput = map[string]string{"voice": voice}
					maps.Copy(op.ExampleInput, contract.Operations[i].ExampleInput)
					contract.Operations[i] = op
					return contract
				}
			}
		}
	}
	return contract
}

// ModelContract parses and normalizes a model's current editable operations.
// Empty or malformed persisted values deliberately produce no operations;
// callers must not silently infer Chat from legacy capability metadata.
func ModelContract(model *store.Model) Contract {
	if model == nil || strings.TrimSpace(model.Operations) == "" {
		return emptyModelContract()
	}
	var operations []Operation
	if json.Unmarshal([]byte(model.Operations), &operations) != nil {
		return emptyModelContract()
	}
	if len(operations) == 0 {
		return emptyModelContract()
	}
	contract, err := NormalizeContract(Contract{Operations: operations})
	if err != nil {
		return emptyModelContract()
	}
	return contract
}

func emptyModelContract() Contract {
	return Contract{HealthEndpoint: "/health", Operations: []Operation{}}
}

// contractFromJSON decodes and validates a persisted API contract. It remains
// a small compatibility helper for callers and tests that read legacy JSON
// snapshots; model-level deployment resolution itself uses ModelContract.
func contractFromJSON(raw json.RawMessage) (Contract, bool) {
	raw = json.RawMessage(strings.TrimSpace(string(raw)))
	if len(raw) == 0 || string(raw) == "null" {
		return Contract{}, false
	}
	var contract Contract
	if err := json.Unmarshal(raw, &contract); err != nil {
		return Contract{}, false
	}
	normalized, err := NormalizeContract(contract)
	if err != nil {
		return Contract{}, false
	}
	return normalized, true
}

// DeploymentRoutes are the declared routes (routes.go) of the API contract a
// deployment was created with, in its catalog selection snapshot: routes are
// serving behaviour, so a template edit reaches a deployment when it is
// updated, not before. A snapshot that names no routes is not decoded, and
// one that cannot be read has none.
func DeploymentRoutes(deployment *store.Deployment) []Route {
	if deployment == nil || !strings.Contains(deployment.CatalogSelectionSnapshot, `"routes"`) {
		return nil
	}
	var selection struct {
		API *Contract `json:"api"`
	}
	if json.Unmarshal([]byte(deployment.CatalogSelectionSnapshot), &selection) != nil || selection.API == nil {
		return nil
	}
	routes, err := NormalizeRoutes(selection.API.Routes)
	if err != nil {
		return nil
	}
	return routes
}
