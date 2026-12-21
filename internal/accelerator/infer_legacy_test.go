package accelerator

import "testing"

func TestInferLegacyWorkloadVendor(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     map[string]string
		devices []string
		want    string
	}{
		{"empty", nil, nil, ""},
		{"ascend env", map[string]string{AscendEnvVisibleDevices: "0,1"}, nil, VendorAscend},
		{"ppu device wins over cuda env", map[string]string{"CUDA_VISIBLE_DEVICES": "0"}, []string{"/dev/alixpu_ppu0:/dev/alixpu_ppu0:rwm"}, VendorPPU},
		{"hygon env wins over rocr", map[string]string{"HYGON_VISIBLE_DEVICES": "0", "ROCR_VISIBLE_DEVICES": "GPU-abc"}, nil, VendorHygon},
		{"amd rocr gpu id", map[string]string{"ROCR_VISIBLE_DEVICES": "GPU-bbdb6c523df10b7d"}, nil, VendorAMD},
		{"non-gpu rocr value is not amd", map[string]string{"ROCR_VISIBLE_DEVICES": "0"}, nil, ""},
		{"cuda env", map[string]string{"CUDA_VISIBLE_DEVICES": "0"}, nil, VendorNVIDIA},
		{"whitespace-only values ignored", map[string]string{"CUDA_VISIBLE_DEVICES": "   "}, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := InferLegacyWorkloadVendor(tc.env, tc.devices); got != tc.want {
				t.Fatalf("InferLegacyWorkloadVendor = %q, want %q", got, tc.want)
			}
		})
	}
}
