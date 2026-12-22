package planning

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/engines"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func resolveL2Sleep(dep *store.Deployment, named []store.Instance) (int, *SleepRefusal) {
	checked := false
	for i := range named {
		in := &named[i]
		if !store.HoldsSleepIntent(in) {
			continue
		}
		checked = true
		image := in.SleepImage()
		if image == "" {
			image = dep.Image
		}
		if engines.L2ReloadKnownBroken(image, in.ImageDigestID) {
			return 0, unsupportedL2Image(image)
		}
	}
	if !checked && dep != nil && engines.L2ReloadKnownBroken(dep.Image, "") {
		return 0, unsupportedL2Image(dep.Image)
	}
	return proto.SleepLevelL2, nil
}

func sleepImageRefusal(err error) *SleepRefusal {
	var product *messages.ProductError
	if errors.As(err, &product) && product.Code() == messages.ErrorSleepL2ImageUnsupported {
		return &SleepRefusal{Code: product.Code(), Params: product.Params()}
	}
	return nil
}

func unsupportedL2Image(image string) *SleepRefusal {
	return &SleepRefusal{Code: messages.ErrorSleepL2ImageUnsupported, Params: map[string]any{"image": image}}
}

// CheckEditStandingL2Image refuses changing a deployment under a standing L2
// sleep order to an image that cannot reliably reload weights after L2.
func CheckEditStandingL2Image(dep, next *store.Deployment) *SleepRefusal {
	if dep == nil || next == nil || dep.DesiredSleep != proto.SleepLevelL2 || next.Image == dep.Image {
		return nil
	}
	if engines.L2ReloadKnownBroken(next.Image, "") {
		return unsupportedL2Image(next.Image)
	}
	return nil
}
