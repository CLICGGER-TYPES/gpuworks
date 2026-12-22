package deployment

import (
	"encoding/json"

	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// applyCurrentModelAPIContract makes the model row's editable operations the
// effective contract for this deployment request. Template specs still supply
// the initial contract when the resolved model predates model-level inference
// configuration, has empty operations ([] included), or holds a legacy bare
// chat or inferred video placeholder while the spec declares operations of its
// own. A spec without operations has nothing to supply, so the placeholder's
// normalized contract stays.
func applyCurrentModelAPIContract(selection *templateSelection, model *store.Model) {
	if selection == nil || model == nil || store.OperationsUnset(model.Operations) {
		return
	}
	if selection.Spec != nil && store.IsDefaultTemplateOperations(model.Operations) && declaresOperations(selection.APIContract) {
		return
	}
	contract := inferenceapi.ModelContract(model)
	var templateContract inferenceapi.Contract
	if json.Unmarshal(selection.APIContract, &templateContract) == nil {
		if selection.Spec != nil {
			contract = inferenceapi.WithTemplateUserTurnKwargs(contract, templateContract)
		}
		contract.TokenizerRef = templateContract.TokenizerRef
		// The template's metrics port is a launch fact (the instance reserves
		// it and the launch states it), so it stays in the snapshot. The rest
		// of api.metrics is read from the tier's current declaration.
		if templateContract.Metrics != nil && templateContract.Metrics.Port != "" {
			contract.Metrics = &inferenceapi.Metrics{Port: templateContract.Metrics.Port}
		}
		// Routes and the health endpoint and probe are the service's, which the
		// model row does not describe: they stay as the template declares (ADR 0139).
		contract.Routes = templateContract.Routes
		contract.HealthEndpoint, contract.HealthProbe = templateContract.HealthEndpoint, templateContract.HealthProbe
	}
	encoded, err := json.Marshal(contract)
	if err == nil {
		selection.APIContract = encoded
	}
}

func declaresOperations(raw json.RawMessage) bool {
	var contract inferenceapi.Contract
	return len(raw) > 0 && json.Unmarshal(raw, &contract) == nil && len(contract.Operations) > 0
}
