package api

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func (a *apiHandlers) playgroundModels(w http.ResponseWriter, r *http.Request) {
	catalog := dto.PlaygroundCatalog{
		Models:        []dto.PlaygroundModel{},
		Parameters:    playgroundParameters(),
		StreamOptions: playgroundStreamOptions(),
		HTMLPreview:   dto.PlaygroundHTMLPreview{AllowNetwork: a.d.Store.SecurityPolicy().PlaygroundPreviewNetwork},
	}

	// The caller's tenant's deployments only (ADR 0099 decision 6).
	var filter func(*store.Deployment, []store.Instance) []store.Instance
	if a.d.Gateway.PlaygroundFilter != nil {
		filter = a.d.Gateway.PlaygroundFilter()
	}
	rollouts, err := deployment.PlaygroundRollouts(a.inTenant(r), filter, a.d.Store.GetModel)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	for _, rollout := range rollouts {
		dep, model, sleeping := rollout.Deployment, rollout.Model, rollout.Sleeping
		contract := deployment.RequestCompositionContract(dep, model)
		contract = inferenceapi.WithTemplateSpeechExamples(a.d.Store, dep, contract)
		contract.Operations = omitUnservedTranscription(contract.Operations, rollout.Instances)
		if len(contract.Operations) == 0 {
			// An explicitly empty or invalid model operation configuration has no
			// callable Playground entry. Do not synthesize Chat as a fallback.
			continue
		}
		hasChat := false
		for _, operation := range contract.Operations {
			if operation.Type == inferenceapi.OperationChat {
				hasChat = true
				break
			}
		}
		var unsupportedStreamOptions []string
		if hasChat && !rollout.ContinuousUsageStats {
			unsupportedStreamOptions = []string{playgroundContinuousUsageOption}
		}
		catalog.Models = append(catalog.Models, dto.PlaygroundModel{
			ID: dep.ServedName, Label: dep.ServedName, Operations: playgroundOperations(contract, dep.ServedName),
			InputModalities: rollout.InputModalities, ContextLength: model.ContextLength,
			Sleeping: sleeping, WakesOnRequest: sleeping && planning.RequestWakes(dep, rollout.Instances), DeploymentID: dep.ID, TemplateID: dep.TemplateID, TemplateSpecSource: dep.TemplateSpecSource, TemplateSpecName: dep.TemplateSpecName, PublicDataPlane: true,
			RequestPriority: true, PriorityScheduling: dep.PriorityScheduling,
			UnsupportedStreamOptions: unsupportedStreamOptions,
			ExtraParameterPresets:    playgroundPresets(playgroundThinkingSwitchFor(dep.Engine, dep.ServedName, model, hasChat)),
		})
	}

	writeJSON(w, http.StatusOK, catalog)
}

func playgroundOperations(contract inferenceapi.Contract, model string) []dto.PlaygroundOperation {
	result := make([]dto.PlaygroundOperation, 0, len(contract.Operations))
	for _, operation := range contract.Operations {
		definition, ok := inferenceapi.Lookup(operation.Type)
		if !ok {
			continue
		}
		operationView := dto.PlaygroundOperation{
			UserTurnKwargs:  operation.UserTurnKwargs,
			RequestDefaults: operation.RequestDefaults, Inputs: append([]inferenceapi.InputField{}, operation.Inputs...),
			PrimaryInputs: definition.PrimaryInputs, Discovery: definition.Discovery,
			Type: operation.Type, Endpoint: operation.Endpoint, Mode: operation.Mode,
			RequestEncoding:  operation.RequestEncoding,
			RequestEncodings: definition.RequestEncodings, Renderer: definition.Renderer,
			Response: definition.Response, Async: definition.Async,
			ExampleInput:       operation.ExampleInput,
			MaxReferenceImages: operation.ReferenceImageLimit(),
		}
		if example, err := inferenceapi.BuildExample(operation, model); err == nil {
			operationView.Example = &example
		}
		result = append(result, operationView)
	}
	return result
}

// omitUnservedTranscription drops openai.audio.transcribe when a running
// replica has published an OpenAPI document that does not list
// /v1/audio/transcriptions. An unknown observation leaves the declared
// contract unchanged.
func omitUnservedTranscription(operations []inferenceapi.Operation, instances []store.Instance) []inferenceapi.Operation {
	known, present := false, false
	for _, instance := range instances {
		if instance.Headless || instance.State != proto.InstRunning || instance.TranscriptionServed == nil {
			continue
		}
		known = true
		present = present || *instance.TranscriptionServed
	}
	if !known || present {
		return operations
	}
	kept := make([]inferenceapi.Operation, 0, len(operations))
	for _, operation := range operations {
		if operation.Type == inferenceapi.OperationAudioTranscribe {
			continue
		}
		kept = append(kept, operation)
	}
	return kept
}
