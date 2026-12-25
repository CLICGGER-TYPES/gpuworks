package deploy

import (
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
)

// ImageCapabilities carries the system catalog's declarations for the resolved image.
type ImageCapabilities struct {
	KVOffload         ImageKVOffload
	DGPUSupported     *bool
	MooncakeSupported *bool
	PDIPC             *bool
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

// ValidateImageMooncake checks Mooncake and PPU IPC support independently.
// Unknown capabilities and custom images remain usable.
func ValidateImageMooncake(image string, capabilities ImageCapabilities, pd *PDLaunch) error {
	if pd == nil {
		return nil
	}
	mode, ok := pdmode.Lookup(pd.Mode)
	if !ok {
		return nil
	}
	if supported := capabilities.MooncakeSupported; mode.RequiresMooncake && supported != nil && !*supported {
		return messages.NewProductError(messages.ErrorPDMooncakeImageUnsupported,
			"the selected image lacks the Mooncake transfer engine required by this PD mode. Choose a Mooncake image or disable PD disaggregation",
			map[string]any{"image": image, "mode": pd.Mode})
	}
	if mode.RequiresPDIPC && capabilities.PDIPC != nil && !*capabilities.PDIPC {
		return messages.NewProductError(messages.ErrorPDImageUnsupported,
			"the selected image lacks the PPU Mooncake IPC patch required by this PD mode",
			map[string]any{"image": image, "mode": pd.Mode})
	}
	return nil
}
