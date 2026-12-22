package inferenceapi

import (
	"encoding/json"
	"maps"
	"strings"
)

// OperationsSource provides a model's persisted editable operations JSON.
// Implementations with pointer receivers should tolerate a nil receiver.
type OperationsSource interface {
	ModelOperationsJSON() string
}

// RawOperations adapts a raw operations JSON string to OperationsSource.
type RawOperations string

func (r RawOperations) ModelOperationsJSON() string { return string(r) }

// DeploymentModelSource identifies the model ID behind a deployment.
// Implementations with pointer receivers should tolerate a nil receiver.
type DeploymentModelSource interface {
	DeploymentModelID() uint
}

// DeploymentSnapshotSource provides a deployment's catalog selection snapshot.
// Implementations with pointer receivers should tolerate a nil receiver.
type DeploymentSnapshotSource interface {
	DeploymentSelectionSnapshot() string
}

// TemplateSpecSource identifies the catalog template spec a deployment came from.
// Implementations with pointer receivers should tolerate a nil receiver.
type TemplateSpecSource interface {
	DeploymentTemplateSpec() (templateID uint, source, name string)
}

// TemplateRef is a pure value implementation of TemplateSpecSource.
type TemplateRef struct {
	TemplateID uint
	Source     string
	Name       string
}

func (r TemplateRef) DeploymentTemplateSpec() (uint, string, string) {
	return r.TemplateID, r.Source, r.Name
}

// ModelOperationsReader resolves a model's editable operations JSON by ID.
type ModelOperationsReader interface {
	ModelOperations(modelID uint) (string, error)
}

// TemplateAPIContractReader resolves a catalog template spec's raw API contract JSON.
type TemplateAPIContractReader interface {
	TemplateSpecAPIContract(templateID uint, source, name string) (string, error)
}

// EmptyContract returns a contract with the default health endpoint and no operations.
func EmptyContract() Contract {
	return emptyModelContract()
}

// ResolveModelContract resolves the operation contract for modelID from reader.
func ResolveModelContract(reader ModelOperationsReader, modelID uint) Contract {
	if reader == nil || modelID == 0 {
		return emptyModelContract()
	}
	ops, err := reader.ModelOperations(modelID)
	if err != nil {
		return emptyModelContract()
	}
	return ModelContractFromJSON(ops)
}

// ResolveDeploymentContract resolves the operation contract from the model's
// current editable configuration, so operation changes take effect
// immediately for proxy, Playground, and deployment views. It reads only the
// deployment's model: the Playground calls it once per request, which must
// not read the deployment's instances.
func ResolveDeploymentContract(reader ModelOperationsReader, deployment DeploymentModelSource) Contract {
	if reader == nil || deployment == nil {
		return emptyModelContract()
	}
	return ResolveModelContract(reader, deployment.DeploymentModelID())
}

// WithTemplateSpeechExamples fills missing usage-only voices from the selected
// catalog spec. Model operations can predate an update to the spec's examples.
func WithTemplateSpeechExamples(reader TemplateAPIContractReader, dep TemplateSpecSource, contract Contract) Contract {
	if reader == nil || dep == nil {
		return contract
	}
	templateID, specSource, specName := dep.DeploymentTemplateSpec()
	if templateID == 0 || specName == "" || specSource == "" {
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
			raw, err := reader.TemplateSpecAPIContract(templateID, specSource, specName)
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
func ModelContract(model OperationsSource) Contract {
	if model == nil {
		return emptyModelContract()
	}
	return ModelContractFromJSON(model.ModelOperationsJSON())
}

// ModelContractFromJSON parses and normalizes a model's raw editable operations JSON.
func ModelContractFromJSON(operationsJSON string) Contract {
	if strings.TrimSpace(operationsJSON) == "" {
		return emptyModelContract()
	}
	var operations []Operation
	if json.Unmarshal([]byte(operationsJSON), &operations) != nil {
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
func DeploymentRoutes(deployment DeploymentSnapshotSource) []Route {
	if deployment == nil {
		return nil
	}
	return DeploymentRoutesFromSnapshot(deployment.DeploymentSelectionSnapshot())
}

// DeploymentRoutesFromSnapshot decodes declared routes from a catalog selection snapshot JSON string.
func DeploymentRoutesFromSnapshot(snapshot string) []Route {
	if !strings.Contains(snapshot, `"routes"`) {
		return nil
	}
	var selection struct {
		API *Contract `json:"api"`
	}
	if json.Unmarshal([]byte(snapshot), &selection) != nil || selection.API == nil {
		return nil
	}
	routes, err := NormalizeRoutes(selection.API.Routes)
	if err != nil {
		return nil
	}
	return routes
}
