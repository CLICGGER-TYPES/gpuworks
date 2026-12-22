package gpu

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
)

func writeFakeDockerRuntimesCLI(t *testing.T, dir, runtimesJSON string) {
	t.Helper()
	script := "#!/bin/sh\nif [ \"$1\" = info ]; then\n  printf '%s\\n' '" + runtimesJSON + "'\n  exit 0\nfi\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestDetectDockerAscendRuntimeChecksRegistrationAndPath(t *testing.T) {
	t.Run("runc only returns false", func(t *testing.T) {
		dir := t.TempDir()
		writeFakeDockerRuntimesCLI(t, dir, `{"runc":{"path":"runc"}}`)
		t.Setenv("PATH", dir)
		ok, err := detectDockerAscendRuntime(context.Background())
		if err != nil || ok {
			t.Fatalf("detectDockerAscendRuntime = (%v, %v), want (false, nil)", ok, err)
		}
	})

	t.Run("registered ascend without explicit path returns true", func(t *testing.T) {
		dir := t.TempDir()
		writeFakeDockerRuntimesCLI(t, dir, `{"runc":{"path":"runc"},"ascend":{}}`)
		t.Setenv("PATH", dir)
		ok, err := detectDockerAscendRuntime(context.Background())
		if err != nil || !ok {
			t.Fatalf("detectDockerAscendRuntime = (%v, %v), want (true, nil)", ok, err)
		}
	})

	t.Run("registered ascend with missing binary path returns false", func(t *testing.T) {
		dir := t.TempDir()
		missing := filepath.Join(dir, "ascend-docker-runtime-missing")
		writeFakeDockerRuntimesCLI(t, dir, `{"runc":{"path":"runc"},"ascend":{"path":"`+missing+`"}}`)
		t.Setenv("PATH", dir)
		ok, err := detectDockerAscendRuntime(context.Background())
		if err != nil || ok {
			t.Fatalf("detectDockerAscendRuntime with missing path = (%v, %v), want (false, nil)", ok, err)
		}
	})

	t.Run("registered ascend with present binary path returns true", func(t *testing.T) {
		dir := t.TempDir()
		bin := filepath.Join(dir, "ascend-docker-runtime")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFakeDockerRuntimesCLI(t, dir, `{"runc":{"path":"runc"},"ascend":{"path":"`+bin+`"}}`)
		t.Setenv("PATH", dir)
		ok, err := detectDockerAscendRuntime(context.Background())
		if err != nil || !ok {
			t.Fatalf("detectDockerAscendRuntime with present path = (%v, %v), want (true, nil)", ok, err)
		}
	})

	t.Run("non-root permission error on runtime path trusts dockerd", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory permission checks")
		}
		dir := t.TempDir()
		locked := filepath.Join(dir, "root-only")
		if err := os.Mkdir(locked, 0o700); err != nil {
			t.Fatal(err)
		}
		bin := filepath.Join(locked, "ascend-docker-runtime")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
		writeFakeDockerRuntimesCLI(t, dir, `{"runc":{"path":"runc"},"ascend":{"path":"`+bin+`"}}`)
		t.Setenv("PATH", dir)
		ok, err := detectDockerAscendRuntime(context.Background())
		if err != nil || !ok {
			t.Fatalf("detectDockerAscendRuntime with EACCES path = (%v, %v), want (true, nil)", ok, err)
		}
	})

	t.Run("stderr warnings do not corrupt json parsing", func(t *testing.T) {
		dir := t.TempDir()
		script := "#!/bin/sh\necho 'WARNING: some daemon warning' >&2\nprintf '%s\\n' '{\"runc\":{},\"ascend\":{}}'\n"
		if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir)
		ok, err := detectDockerAscendRuntime(context.Background())
		if err != nil || !ok {
			t.Fatalf("detectDockerAscendRuntime with stderr = (%v, %v), want (true, nil)", ok, err)
		}
	})
}

func TestAscendDockerRuntimeCheckCachesAndRetainsLastAnswerOnTransientError(t *testing.T) {
	calls := 0
	var retOK bool
	var retErr error
	p := &AscendProber{
		dockerRuntimeTTL: 20 * time.Millisecond,
		dockerFailureTTL: 40 * time.Millisecond,
		dockerRuntimeFn: func(context.Context) (bool, error) {
			calls++
			return retOK, retErr
		},
	}

	retOK, retErr = true, nil
	if !p.dockerHasAscendRuntime(context.Background()) {
		t.Fatal("first check = false, want true")
	}
	if !p.dockerHasAscendRuntime(context.Background()) || calls != 1 {
		t.Fatalf("cached check made %d calls, want 1", calls)
	}

	time.Sleep(25 * time.Millisecond)
	retOK, retErr = false, errors.New("daemon busy")
	if !p.dockerHasAscendRuntime(context.Background()) {
		t.Fatal("transient error dropped last known ascend runtime answer")
	}
	// Failure backoff suppresses repeated probes until dockerFailureTTL expires.
	if !p.dockerHasAscendRuntime(context.Background()) || calls != 2 {
		t.Fatalf("calls during failure backoff = %d, want 2", calls)
	}

	time.Sleep(45 * time.Millisecond)
	retOK, retErr = false, nil
	if p.dockerHasAscendRuntime(context.Background()) {
		t.Fatal("explicit runc-only answer did not switch to runc fallback")
	}
	if calls != 3 {
		t.Fatalf("calls after failure backoff = %d, want 3", calls)
	}
}

func TestAscendFallbackInjectionOnRunErrorAndCooldown(t *testing.T) {
	withDeviceNodes(t, "/dev/davinci_manager", "/dev/devmm_svm", "/dev/hisi_hdc")
	withHostPaths(t)

	calls := 0
	p := &AscendProber{
		dockerRuntimeTTL:  time.Millisecond,
		dockerFallbackTTL: time.Hour,
		dockerRuntimeFn: func(context.Context) (bool, error) {
			calls++
			return true, nil
		},
	}
	target := runtime.TargetNamed("docker")
	layer1 := p.RuntimeInjectionForDriver([]int{2}, target)
	if layer1.Grant.RuntimeClass != "ascend" {
		t.Fatalf("initial layer1 runtime class = %q, want ascend", layer1.Grant.RuntimeClass)
	}

	req := InjectionRequest{Indexes: []int{2}, Runtime: target, Env: map[string]string{"KEEP": "1"}}

	runtimeErr := errors.Join(runtime.ErrRuntimeClassLaunchFailed, errors.New("ascend-docker-hook failed"))

	// Generic container start error (e.g. bad entrypoint) must not trigger fallback.
	if _, ok := ResolveLaunchFallback(p, req, layer1.Grant, errors.New("OCI runtime create failed: unable to start container process")); ok {
		t.Fatal("generic container start error unexpectedly triggered fallback")
	}

	// Workload explicitly requesting vNPU carving must not silently drop it via runc.
	vnpuReq := InjectionRequest{Indexes: []int{2}, Runtime: target, Env: map[string]string{"ASCEND_VNPU_SPECS": "vir02"}}
	if _, ok := ResolveLaunchFallback(p, vnpuReq, layer1.Grant, runtimeErr); ok {
		t.Fatal("explicit ASCEND_VNPU_SPECS unexpectedly fell back to runc")
	}

	// Already-runc grant never falls back again.
	if _, ok := ResolveLaunchFallback(p, req, runtime.DeviceGrant{RuntimeClass: runtime.PlainRuntimeClass}, runtimeErr); ok {
		t.Fatal("runc grant unexpectedly triggered fallback")
	}

	// Real ascend-docker-runtime / hook failure falls back cleanly to plain runc
	// and puts Layer 1 on cooldown so subsequent launches go straight to Layer 2.
	layer2, ok := ResolveLaunchFallback(p, req, layer1.Grant, runtimeErr)
	if !ok {
		t.Fatal("ascend-docker-hook failure did not trigger runc fallback")
	}
	if layer2.Grant.RuntimeClass != runtime.PlainRuntimeClass {
		t.Fatalf("fallback runtime class = %q, want %q", layer2.Grant.RuntimeClass, runtime.PlainRuntimeClass)
	}
	if len(layer2.ClearEnv) != 1 || layer2.ClearEnv[0] != "ASCEND_VISIBLE_DEVICES" {
		t.Fatalf("fallback ClearEnv = %+v, want [ASCEND_VISIBLE_DEVICES]", layer2.ClearEnv)
	}
	if len(layer2.Mounts) < 5 {
		t.Fatalf("fallback mounts = %+v, want host driver mounts", layer2.Mounts)
	}

	prevCalls := calls
	next := p.RuntimeInjectionForDriver([]int{2}, target)
	if next.Grant.RuntimeClass != runtime.PlainRuntimeClass {
		t.Fatalf("post-fallback injection runtime class = %q, want %q during cooldown", next.Grant.RuntimeClass, runtime.PlainRuntimeClass)
	}
	if calls != prevCalls {
		t.Fatalf("cooldown still queried docker info (%d -> %d)", prevCalls, calls)
	}
}

func TestAscendDockerRuncDirectMountsUseCanonicalNPUSMITarget(t *testing.T) {
	dir := t.TempDir()
	smi := filepath.Join(dir, "npu-smi")
	if err := os.WriteFile(smi, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	withDeviceNodes(t, "/dev/davinci_manager", "/dev/devmm_svm", "/dev/hisi_hdc")
	withHostPaths(t)

	p := &AscendProber{dockerRuntimeFn: func(context.Context) (bool, error) { return false, nil }}
	inj := p.RuntimeInjectionForDriver([]int{0}, runtime.TargetNamed("docker"))
	wantArgs := []string{
		"--runtime", runtime.PlainRuntimeClass,
		"--device", "/dev/davinci0",
		"--device", "/dev/davinci_manager",
		"--device", "/dev/devmm_svm",
		"--device", "/dev/hisi_hdc",
	}
	if strings.Join(inj.Grant.DockerDeviceArgs(), ",") != strings.Join(wantArgs, ",") {
		t.Fatalf("device args = %+v, want %+v", inj.Grant.DockerDeviceArgs(), wantArgs)
	}
	wantMounts := []RuntimeMount{
		{Source: smi, Target: "/usr/local/bin/npu-smi", ReadOnly: true},
		{Source: "/usr/local/dcmi", Target: "/usr/local/dcmi", ReadOnly: true},
		{Source: "/usr/local/Ascend/driver/lib64", Target: "/usr/local/Ascend/driver/lib64", ReadOnly: true},
		{Source: "/usr/local/Ascend/driver/version.info", Target: "/usr/local/Ascend/driver/version.info", ReadOnly: true},
		{Source: "/etc/ascend_install.info", Target: "/etc/ascend_install.info", ReadOnly: true},
	}
	if len(inj.Mounts) != len(wantMounts) {
		t.Fatalf("mounts = %+v, want %+v", inj.Mounts, wantMounts)
	}
	for i := range wantMounts {
		if inj.Mounts[i] != wantMounts[i] {
			t.Fatalf("mount[%d] = %+v, want %+v", i, inj.Mounts[i], wantMounts[i])
		}
	}
}
