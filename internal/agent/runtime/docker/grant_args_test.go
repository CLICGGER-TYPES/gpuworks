package docker

import (
	"maps"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
)

// The run command carries what the workload was granted after its own
// options: without it a container starts with no accelerator at all.
func TestBuildRunArgsRendersGrantedDevices(t *testing.T) {
	args := buildRunArgs(runtime.WorkloadSpec{
		Name: "gpuworks-test", Image: "fake",
		DockerArgs: []string{"--ipc=host"},
		Grant:      runtime.DeviceGrant{Devices: []runtime.Device{{Path: "/dev/davinci2"}, {Path: "/dev/kfd", Access: "rwm"}}, Groups: []int{39}},
	})
	joined := strings.Join(args, " ")
	want := "--ipc=host --device /dev/davinci2 --device /dev/kfd:/dev/kfd:rwm --group-add 39"
	if !strings.Contains(joined, want) {
		t.Fatalf("docker args = %s, want them to contain %q", joined, want)
	}
}

// The Ascend docker path grants the card selection through the runtime
// class and ASCEND_VISIBLE_DEVICES; the two platform-owned keys have no
// safe off value, so no empty ASCEND_VNPU_SPECS is written beside the
// selection (GWKS-965). An ordinary whole-card launch with neither key is
// passed through unchanged.
func TestBuildRunArgsLeavesUnsafeAscendPlatformOffValuesOut(t *testing.T) {
	granted := buildRunArgs(runtime.WorkloadSpec{
		Name: "gpuworks-ascend", Image: "ascend:v1",
		Env: map[string]string{"ASCEND_VISIBLE_DEVICES": "3,7", "ASCEND_RT_VISIBLE_DEVICES": "0,1"},
		Grant: runtime.DeviceGrant{
			Vendor:       accelerator.VendorAscend,
			RuntimeClass: "ascend",
			OffEnv:       map[string]string{},
		},
	})
	env := envFlagValues(t, granted)
	if got := env["ASCEND_VISIBLE_DEVICES"]; got != "3,7" {
		t.Fatalf("ASCEND_VISIBLE_DEVICES=%q, want 3,7; args %v", got, granted)
	}
	if _, ok := env["ASCEND_VNPU_SPECS"]; ok {
		t.Fatalf("an empty Ascend platform-owned key leaked into docker args: %v", granted)
	}
	if !maps.Equal(env, map[string]string{"ASCEND_RT_VISIBLE_DEVICES": "0,1", "ASCEND_VISIBLE_DEVICES": "3,7"}) {
		t.Fatalf("rendered env = %v", env)
	}

	wholeCard := buildRunArgs(runtime.WorkloadSpec{
		Name:  "gpuworks-ascend-whole",
		Image: "ascend:v1",
		Env: map[string]string{
			"ASCEND_RT_VISIBLE_DEVICES": "0",
			"ASCEND_VNPU_SPECS":         " ",
			"KEEP":                      "value",
			"UNRELATED_EMPTY":           "",
		},
		Grant: runtime.DeviceGrant{Vendor: accelerator.VendorAscend, RuntimeClass: "ascend"},
	})
	wholeEnv := envFlagValues(t, wholeCard)
	if !maps.Equal(wholeEnv, map[string]string{"ASCEND_RT_VISIBLE_DEVICES": "0", "KEEP": "value", "UNRELATED_EMPTY": ""}) {
		t.Fatalf("ordinary whole-card env = %v", wholeEnv)
	}
}
