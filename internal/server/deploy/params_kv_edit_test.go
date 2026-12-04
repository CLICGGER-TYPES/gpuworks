package deploy

import (
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestValidateEditedLaunchConfigKVDiskDependencies(t *testing.T) {
	for _, tt := range []struct {
		name      string
		stated    LaunchConfig
		before    LaunchConfig
		effective LaunchConfig
		wantKey   string
		wantCode  string
	}{
		{
			name:      "unrelated edit keeps a legacy directory without the disk tier",
			stated:    LaunchConfig{MaxNumSeqs: 8},
			before:    LaunchConfig{SharedKVDir: "/old-kv"},
			effective: LaunchConfig{SharedKVDir: "/old-kv", MaxNumSeqs: 8},
		},
		{
			name:      "unrelated edit keeps an unchanged legacy disk tier without a directory",
			stated:    LaunchConfig{MaxNumSeqs: 8},
			before:    LaunchConfig{KVDiskOffload: true, KVOffloadingSize: 4},
			effective: LaunchConfig{KVDiskOffload: true, KVOffloadingSize: 4, MaxNumSeqs: 8},
		},
		{
			name:      "changing a directory without the disk tier is rejected",
			stated:    LaunchConfig{SharedKVDir: "/new-kv"},
			before:    LaunchConfig{SharedKVDir: "/old-kv"},
			effective: LaunchConfig{SharedKVDir: "/new-kv"},
			wantKey:   "shared_kv_dir",
		},
		{
			name:      "disabling the disk tier while keeping its directory is rejected",
			stated:    LaunchConfig{KVDiskOffload: false},
			before:    LaunchConfig{KVDiskOffload: true, KVOffloadingSize: 4, SharedKVDir: "/old-kv"},
			effective: LaunchConfig{KVOffloadingSize: 4, SharedKVDir: "/old-kv"},
			wantKey:   "shared_kv_dir",
		},
		{
			name:      "changing the CPU tier rechecks the effective disk directory",
			stated:    LaunchConfig{KVOffloadingSize: 8},
			before:    LaunchConfig{KVDiskOffload: true, KVOffloadingSize: 4},
			effective: LaunchConfig{KVDiskOffload: true, KVOffloadingSize: 8},
			wantKey:   "shared_kv_dir",
			wantCode:  ErrorQuickParamPath,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateEditedLaunchConfig(EngineVLLM, tt.stated, tt.before, tt.effective)
			if tt.wantKey == "" {
				if err != nil {
					t.Fatalf("unchanged legacy settings rejected: %v", err)
				}
				return
			}
			if tt.wantCode != "" {
				var product *messages.ProductError
				if !errors.As(err, &product) || product.Code() != tt.wantCode || product.Params()["key"] != tt.wantKey {
					t.Fatalf("validation error = %#v, want code %s on %s", err, tt.wantCode, tt.wantKey)
				}
				return
			}
			var param *ParamError
			if !errors.As(err, &param) || param.Key != tt.wantKey {
				t.Fatalf("validation error = %#v, want parameter %s", err, tt.wantKey)
			}
		})
	}
}
