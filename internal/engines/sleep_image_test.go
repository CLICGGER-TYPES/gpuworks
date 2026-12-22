package engines

import "testing"

func TestL2ReloadKnownBroken(t *testing.T) {
	for _, tc := range []struct {
		image string
		want  bool
	}{
		{"gpuworks/gpuworks-runner:cann9.1-910b-vllm0.26.0rc1-r2", true},
		{"swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:cann9.2-910b-vllm0.30.0rc2-r1", true},
		{"mirror.example:5000/project/gpuworks/gpuworks-runner:cann9.2-910b-vllm0.32.0rc1-r1-arm64", true},
		{"docker.io/gpuworks/gpuworks-runner:cann9.1-910b-vllm0.26.0rc1", true},
		{"quay.io/gpuworks/gpuworks-runner@sha256:ea5010ffd7e431d1aaffeb1d708e847be397d21062a97fd4f628e911a8bd18df", true},
		{"quay.io/gpuworks/gpuworks-runner@sha256:955886489dcf9d17b462c9f514feca89b121e74b1bdebe4f88de9360bf775783", true},
		{"gpuworks/gpuworks-runner:cann9.1-910b-vllm0.26.0rc1-r3", false},
		{"gpuworks/gpuworks-runner:cann9.2-910b-vllm0.30.0rc2-r2", false},
		{"gpuworks/gpuworks-runner:cann9.2-910b-vllm0.32.0rc1-r2", false},
		{"gpuworks/gpuworks-runner:cann9.1-a3-vllm0.26.0rc1-r2", false},
		{"gpuworks/gpuworks-runner:hggc13.0-vllm0.23.0-r2", false},
		{"quay.io/local/gpuworks-runner:cann9.1-910b-vllm0.26.0rc1-r2", false},
		{"mirror.example:5000/gpuworks/gpuworks-runner", false},
		{"", false},
	} {
		if got := L2ReloadKnownBroken(tc.image, ""); got != tc.want {
			t.Errorf("L2ReloadKnownBroken(%q) = %t, want %t", tc.image, got, tc.want)
		}
	}
}
