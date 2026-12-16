package deploy

import (
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
)

// ImageCapabilities carries the system catalog's declarations for the resolved image.
type ImageCapabilities struct {
	EngineVersion     string
	KVOffload         ImageKVOffload
	DGPUSupported     *bool
	MooncakeSupported *bool
	Vendor            string
}

func ValidateImageDGPUMemoryQuota(image string, capabilities ImageCapabilities, limitBytes int64) error {
	if limitBytes <= 0 || capabilities.DGPUSupported == nil || *capabilities.DGPUSupported {
		return nil
	}
	return messages.NewProductError(messages.ErrorDGPUQuotaImageUnsupported,
		"the image does not support dGPU memory quotas; choose another image or disable the quota",
		map[string]any{"image": image, "vendor": capabilities.Vendor})
}

// ValidateImageMooncake leaves unverified and custom images usable.
func ValidateImageMooncake(image string, capabilities ImageCapabilities, pd *PDLaunch) error {
	if pd == nil || capabilities.MooncakeSupported == nil || *capabilities.MooncakeSupported {
		return nil
	}
	mode, ok := pdmode.Lookup(pd.Mode)
	if !ok || !mode.RequiresMooncake {
		return nil
	}
	return messages.NewProductError(messages.ErrorPDMooncakeImageUnsupported,
		"the selected image lacks the Mooncake transfer engine required by this PD mode. Choose a Mooncake image or disable PD disaggregation",
		map[string]any{"image": image, "mode": pd.Mode})
}
