package deploy

import (
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// validateLaunchNetwork keeps rank and PD traffic on the existing host network.
// A preview with no pinned node can defer the runtime check to allocation.
func validateLaunchNetwork(input ResolveLaunchInput) error {
	if !input.TemplateDockerBridge {
		return nil
	}
	p := input.Params
	if (p.RuntimeDriver == proto.RuntimeDriverDocker || (input.AllowUnresolved && p.RuntimeDriver == "")) &&
		p.NNodes <= 1 && p.PD == nil && !p.Headless {
		return nil
	}
	return messages.NewProductError(messages.ErrorTemplateDockerBridgeUnsupported,
		"this template requires single-node Docker bridge networking", nil)
}
