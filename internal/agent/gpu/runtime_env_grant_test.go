package gpu

import (
	"context"
	"maps"
	"testing"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
)

// A backend that hands device nodes over pins the plain runtime wherever the
// container sees only what it was granted, so that a node whose default
// runtime injects devices (another vendor's, or every card a selection
// variable of the workload names) cannot add them (ADR 0129 decision 8).
// A runtime that sees the host's devices runs no OCI runtime of the node.
// Ascend under docker keeps the vendor's runtime, which does the granting;
// under nerdctl it already runs runc.
func TestDeviceNodeGrantsPinThePlainRuntime(t *testing.T) {
	hygon := func(t *testing.T) *HygonProber {
		p := testHygonProber(t, readHygonFixture(t))
		p.seen.cards = map[int]proto.GPUInfo{0: {UUID: "GPU-a", PCIeBDF: "0000:19:00.0"}, 1: {UUID: "GPU-b", PCIeBDF: "0000:67:00.0"}}
		return p
	}
	for _, driver := range []string{"docker", "nerdctl", "kube"} {
		if got := ResolveInjection(t.Context(), hygon(t), InjectionRequest{Indexes: []int{1}, Runtime: runtime.TargetNamed(driver)}); got.UnsupportedReason != "" || got.Grant.RuntimeClass != runtime.PlainRuntimeClass {
			t.Fatalf("Hygon on %s: runtime class %q (%s)", driver, got.Grant.RuntimeClass, got.UnsupportedReason)
		}
	}
	if got := ResolveInjection(t.Context(), hygon(t), InjectionRequest{Indexes: []int{1}, Runtime: runtime.TargetNamed("udocker")}); got.Grant.RuntimeClass != "" {
		t.Fatalf("Hygon on udocker: runtime class %q", got.Grant.RuntimeClass)
	}

	amd := runtimeAMDFixture()
	if _, err := amd.Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := amd.RuntimeInjectionForDriver([]int{7}, runtime.TargetNamed("docker")); got.UnsupportedReason != "" || got.Grant.RuntimeClass != runtime.PlainRuntimeClass {
		t.Fatalf("AMD on docker: runtime class %q (%s)", got.Grant.RuntimeClass, got.UnsupportedReason)
	}

	// nerdctl does not read containerd's CRI default runtime: without
	// --runtime it runs runc, so an Ascend grant there names none.
	if got := (&AscendProber{}).RuntimeInjectionForDriver([]int{3}, runtime.TargetNamed("nerdctl")); got.Grant.RuntimeClass != "" {
		t.Fatalf("Ascend on nerdctl: runtime class %q", got.Grant.RuntimeClass)
	}
	// Ascend on Docker keeps the vendor runtime when Docker registers it, and
	// pins the plain runtime when falling back to direct device passthrough.
	withAscend := &AscendProber{dockerRuntimeFn: func(context.Context) (bool, error) { return true, nil }}
	if got := withAscend.RuntimeInjectionForDriver([]int{3}, runtime.TargetNamed("docker")); got.Grant.RuntimeClass != "ascend" {
		t.Fatalf("Ascend on docker with ascend runtime: runtime class %q", got.Grant.RuntimeClass)
	}
	withoutAscend := &AscendProber{dockerRuntimeFn: func(context.Context) (bool, error) { return false, nil }}
	if got := withoutAscend.RuntimeInjectionForDriver([]int{3}, runtime.TargetNamed("docker")); got.Grant.RuntimeClass != runtime.PlainRuntimeClass {
		t.Fatalf("Ascend on docker without ascend runtime: runtime class %q, want %q", got.Grant.RuntimeClass, runtime.PlainRuntimeClass)
	}
}

// A granted launch's grant carries the off value of every device switch and
// platform-owned key the vendor's runtime reads and that has one, for the
// driver to write where the workload does not state its own (ADR 0129
// decision 8). Card selection keys and runtime options are not among them,
// nor another vendor's keys.
func TestResolveInjectionCarriesTheVendorsOffValues(t *testing.T) {
	for _, tc := range []struct {
		vendor string
		want   map[string]string
	}{
		{"nvidia", map[string]string{"NVIDIA_GDS": "disabled", "NVIDIA_MOFED": "disabled", "NVIDIA_NVSWITCH": "disabled", "NVIDIA_GDRCOPY": "disabled", "NVIDIA_IMEX_CHANNELS": "void"}},
		// Ascend has no safe off value: its runtime fails the task when
		// ASCEND_VNPU_SPECS is set beside ASCEND_VISIBLE_DEVICES, an empty
		// value included (GWKS-965).
		{"ascend", nil},
		{"ppu", nil},
	} {
		p := &FixedProber{VendorName: tc.vendor}
		got := ResolveInjection(t.Context(), p, InjectionRequest{Indexes: []int{0}, Runtime: runtime.TargetNamed("docker")})
		if !maps.Equal(got.Grant.OffEnv, tc.want) {
			t.Fatalf("%s: off values %v, want %v", tc.vendor, got.Grant.OffEnv, tc.want)
		}
		if _, written := got.Env["NVIDIA_MOFED"]; written {
			t.Fatalf("%s: an off value is in the injection's env %v", tc.vendor, got.Env)
		}
		if none := ResolveInjection(t.Context(), p, InjectionRequest{Runtime: runtime.TargetNamed("docker")}); none.Grant.OffEnv != nil {
			t.Fatalf("%s without cards: off values %v", tc.vendor, none.Grant.OffEnv)
		}
	}
}

// A granted Ascend launch writes neither platform-owned key over the
// image's own: ascend-docker-runtime fails the task when ASCEND_VNPU_SPECS
// is present beside ASCEND_VISIBLE_DEVICES, an empty value included, and
// only that runtime reads either key (GWKS-965).
func TestAscendGrantWritesNoPlatformOwnedOffValues(t *testing.T) {
	got := ResolveInjection(context.Background(), &FixedProber{VendorName: "ascend"}, InjectionRequest{Indexes: []int{0}, Runtime: runtime.TargetNamed("docker")})
	if got.UnsupportedReason != "" || got.Failure != nil {
		t.Fatalf("ascend injection: %s %v", got.UnsupportedReason, got.Failure)
	}
	ws := runtime.WorkloadSpec{
		Env:   map[string]string{"ASCEND_VISIBLE_DEVICES": "0", "ASCEND_RT_VISIBLE_DEVICES": "0"},
		Grant: got.Grant,
	}
	rendered := ws.DockerRunEnv()
	for _, key := range []string{"ASCEND_VNPU_SPECS", "ASCEND_RUNTIME_OPTIONS"} {
		if value, ok := rendered[key]; ok {
			t.Fatalf("rendered %s=%q, want the key absent", key, value)
		}
	}
}
