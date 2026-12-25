package store

import (
	"gpuworks.ai/gpuworks/internal/engines"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// SleepImage is the launch image. Older rows may have it only in the spec.
func (in *Instance) SleepImage() string {
	if in.Image != "" {
		return in.Image
	}
	spec, _ := in.DesiredState()
	return spec.Image
}

// checkSleepImage is used inside the write transaction, including new
// placements which inherit a deployment order from an earlier server.
func checkSleepImage(level int, image, imageID string) error {
	if level == proto.SleepLevelL2 && engines.L2ReloadKnownBroken(image, imageID) {
		code := messages.ErrorSleepL2ImageUnsupported
		return messages.NewProductError(code, messages.SleepRefusalFallback(code), map[string]any{"image": image})
	}
	return nil
}
