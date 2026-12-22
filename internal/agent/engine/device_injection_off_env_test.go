package engine

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
)

// The off values of the vendor's device switches and platform-owned keys
// travel in the grant, which the driver renders, and never in the
// workload's environment: the workload's env stays what the server
// planned, so a launch does not drift from its desired state (ADR 0129
// decision 8). A key the workload states keeps its value.
func TestAGrantedLaunchCarriesTheOffValuesInTheGrant(t *testing.T) {
	nvidiaOff := map[string]string{"NVIDIA_GDS": "disabled", "NVIDIA_MOFED": "disabled", "NVIDIA_NVSWITCH": "disabled", "NVIDIA_GDRCOPY": "disabled", "NVIDIA_IMEX_CHANNELS": "void"}
	// Ascend's runtime rejects an empty ASCEND_VNPU_SPECS beside
	// ASCEND_VISIBLE_DEVICES, so a granted Ascend launch carries no off
	// value for its platform-owned keys (GWKS-965): ASCEND_VNPU_SPECS is
	// absent from the rendered environment, and a value the workload states
	// itself stands.
	var ascendOff map[string]string
	for _, tc := range []struct {
		name           string
		prober         func() gpu.Prober
		driver         string
		dockerRuntimes string
		off            map[string]string
		absent         []string
		stated         map[string]string
	}{
		{"nvidia-docker", func() gpu.Prober { return &gpu.SMIProber{} }, "docker", "", nvidiaOff, nil, nil},
		{"nvidia-nerdctl", func() gpu.Prober { return &gpu.SMIProber{} }, "nerdctl", "", nvidiaOff, nil, nil},
		{"ascend-docker", func() gpu.Prober { return &gpu.AscendProber{} }, "docker", `{"runc":{},"ascend":{}}`, ascendOff, []string{"ASCEND_VNPU_SPECS"}, map[string]string{"ASCEND_RUNTIME_OPTIONS": "NODRV"}},
		{"ascend-docker-runc", func() gpu.Prober { return &gpu.AscendProber{} }, "docker", `{"runc":{}}`, ascendOff, []string{"ASCEND_VNPU_SPECS"}, map[string]string{"ASCEND_RUNTIME_OPTIONS": "NODRV"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.dockerRuntimes != "" {
				withFakeDockerRuntimes(t, tc.dockerRuntimes)
			}
			e := NewWithProber(&headlessTestDriver{name: tc.driver}, nil, slog.Default(), t.TempDir(), tc.prober())
			own := map[string]string{"USER_SETTING": "kept", "NVIDIA_MOFED": "enabled", "ASCEND_RUNTIME_OPTIONS": "NODRV"}
			ws := runtime.WorkloadSpec{Env: maps.Clone(own)}
			if err := e.applyDeviceInjectionForLaunch(t.Context(), &ws, []int{3, 7}, runtime.TargetNamed(tc.driver), 1); err != nil {
				t.Fatal(err)
			}
			for key := range tc.off {
				if value, ok := ws.Env[key]; ok && value != own[key] {
					t.Fatalf("workload env %s=%q: the off value was written into the workload", key, value)
				}
			}
			if !maps.Equal(ws.Grant.OffEnv, tc.off) {
				t.Fatalf("grant off values %v, want %v", ws.Grant.OffEnv, tc.off)
			}
			rendered := ws.DockerRunEnv()
			// A platform-owned key with no safe off value is not written,
			// not even empty: Ascend's runtime fails on a set
			// ASCEND_VNPU_SPECS (GWKS-965).
			for _, key := range tc.absent {
				if value, ok := rendered[key]; ok {
					t.Fatalf("rendered carries %s=%q, want absent", key, value)
				}
				if value, ok := ws.Env[key]; ok {
					t.Fatalf("workload env carries %s=%q, want absent", key, value)
				}
			}
			for key, want := range tc.stated {
				if rendered[key] != want {
					t.Fatalf("rendered %s=%q, want the stated %q", key, rendered[key], want)
				}
			}
			for key, value := range tc.off {
				want := value
				if stated, ok := own[key]; ok {
					want = stated
				}
				if rendered[key] != want {
					t.Fatalf("rendered %s=%q, want %q", key, rendered[key], want)
				}
			}
		})
	}
}

// ascendFailDriver records the workload the engine actually submits and
// models an ascend-docker-runtime failure before a container is created. It
// keeps the image present so the launch reaches Run, not the image pull path.
type ascendFailDriver struct {
	imageToleranceDriver
	stopCalls   int
	removeCalls int
	removeErr   error
}

func (d *ascendFailDriver) Run(_ context.Context, ws runtime.WorkloadSpec) (string, error) {
	d.runCalls++
	d.runSpecs = append(d.runSpecs, ws)
	d.status = runtime.Status{Exists: true}
	return "", errors.New("Error response from daemon: OCI runtime create failed: unable to start container process")
}

func (d *ascendFailDriver) Stop(context.Context, string) error {
	d.stopCalls++
	return nil
}

func (d *ascendFailDriver) Remove(context.Context, string) error {
	d.removeCalls++
	if d.removeErr != nil {
		return d.removeErr
	}
	d.status = runtime.Status{}
	return nil
}

// The engine's real launch path submits ASCEND_VISIBLE_DEVICES without an
// empty ASCEND_VNPU_SPECS or ASCEND_RUNTIME_OPTIONS. When the OCI runtime
// rejects the launch, the engine propagates that failure and leaves no
// container behind (GWKS-965). The whole-card launch keeps only its own env.
func TestAscendLaunchEnvReachesTheRuntimeWithoutEmptyPlatformKeys(t *testing.T) {
	for name, tc := range map[string]struct {
		ownEnv     map[string]string
		absent     []string
		keep       map[string]string
		gpuIndexes []int
	}{
		"ascend docker": {
			ownEnv: map[string]string{
				"KEEP": "value",
			},
			absent:     []string{"ASCEND_VNPU_SPECS", "ASCEND_RUNTIME_OPTIONS"},
			keep:       map[string]string{"KEEP": "value", "ASCEND_VISIBLE_DEVICES": "3,7", "ASCEND_RT_VISIBLE_DEVICES": "0,1", "NPU_VISIBLE_DEVICES": "0,1"},
			gpuIndexes: []int{3, 7},
		},
		"ordinary whole-card launch": {
			ownEnv:     map[string]string{"ASCEND_RT_VISIBLE_DEVICES": "0", "KEEP": "value"},
			absent:     []string{"ASCEND_VNPU_SPECS", "ASCEND_RUNTIME_OPTIONS"},
			keep:       map[string]string{"ASCEND_RT_VISIBLE_DEVICES": "0", "KEEP": "value", "ASCEND_VISIBLE_DEVICES": "3", "NPU_VISIBLE_DEVICES": "0"},
			gpuIndexes: []int{3},
		},
		"ascend with workload-stated runtime env": {
			ownEnv: map[string]string{
				"ASCEND_VNPU_SPECS":      "vir02",
				"ASCEND_RUNTIME_OPTIONS": "NODRV",
			},
			absent: []string{},
			keep: map[string]string{
				"ASCEND_VNPU_SPECS":         "vir02",
				"ASCEND_RUNTIME_OPTIONS":    "NODRV",
				"ASCEND_VISIBLE_DEVICES":    "3,7",
				"ASCEND_RT_VISIBLE_DEVICES": "0,1",
				"NPU_VISIBLE_DEVICES":       "0,1",
			},
			gpuIndexes: []int{3, 7},
		},
	} {
		t.Run(name, func(t *testing.T) {
			withFakeDockerRuntimes(t, `{"runc":{},"ascend":{}}`)
			driver := &ascendFailDriver{imageToleranceDriver: imageToleranceDriver{headlessTestDriver: headlessTestDriver{name: "docker"}, exists: []bool{true}}}
			var statuses []proto.InstanceStatus
			e := NewWithProber(driver, func(st proto.InstanceStatus) { statuses = append(statuses, st) }, slog.Default(), t.TempDir(), &gpu.AscendProber{})
			e.startOrAdopt(t.Context(), proto.InstanceDesiredState{
				UUID: "ascend-" + strings.ReplaceAll(name, " ", "-"), Image: "repo:v1",
				ResolvedLaunch: proto.ResolvedLaunch{Env: tc.ownEnv}, GPUIndexes: tc.gpuIndexes, StartTimeout: 1,
			})
			if driver.runCalls != 1 || len(driver.runSpecs) != 1 {
				t.Fatalf("runtime Run calls = %d, specs = %d; want one submitted launch", driver.runCalls, len(driver.runSpecs))
			}
			submitted := driver.runSpecs[0]
			env := submitted.GrantedEnv()
			for _, key := range tc.absent {
				if value, ok := env[key]; ok {
					t.Fatalf("runtime received %s=%q, want absent", key, value)
				}
			}
			for key, want := range tc.keep {
				if got := env[key]; got != want {
					t.Fatalf("runtime env %s=%q, want %q", key, got, want)
				}
			}
			status := failedReport(t, statuses)
			if f := status.RuntimeFailure; f == nil || f.Code != proto.ErrorContainerRunFailed || f.Phase != proto.PhaseContainerLaunch || !strings.Contains(f.Detail, "OCI runtime create failed") {
				t.Fatalf("failure reason = %+v", f)
			}
			if driver.stopCalls != 1 || driver.removeCalls != 1 || driver.status.Exists || driver.status.Running {
				t.Fatalf("cleanup after failed OCI create: stop=%d remove=%d status=%+v", driver.stopCalls, driver.removeCalls, driver.status)
			}
		})
	}

	t.Run("cleanup failure retains the OCI reason", func(t *testing.T) {
		driver := &ascendFailDriver{
			imageToleranceDriver: imageToleranceDriver{headlessTestDriver: headlessTestDriver{name: "docker"}, exists: []bool{true}},
			removeErr:            errors.New("daemon busy"),
		}
		var statuses []proto.InstanceStatus
		e := NewWithProber(driver, func(st proto.InstanceStatus) { statuses = append(statuses, st) }, slog.Default(), t.TempDir(), &gpu.AscendProber{})
		e.startOrAdopt(t.Context(), proto.InstanceDesiredState{
			UUID: "ascend-cleanup-failure", Image: "repo:v1",
			GPUIndexes: []int{3}, StartTimeout: 1,
		})
		var removing []proto.InstanceStatus
		for _, status := range statuses {
			if status.State == proto.InstRemoving {
				removing = append(removing, status)
			}
		}
		if len(removing) != 1 {
			t.Fatalf("removing reports = %+v, want one", statuses)
		}
		status := removing[0]
		if f := status.RuntimeFailure; f == nil || f.Code != proto.ErrorContainerRunFailed || f.Phase != proto.PhaseContainerLaunch || !strings.Contains(f.Detail, "OCI runtime create failed") {
			t.Fatalf("cleanup failure lost the OCI reason: %+v", f)
		}
		if !strings.Contains(status.Message, "cleanup pending") || !strings.Contains(status.Message, "daemon busy") {
			t.Fatalf("cleanup pending message = %q", status.Message)
		}
		if driver.stopCalls != 1 || driver.removeCalls != 1 || !driver.status.Exists {
			t.Fatalf("cleanup failure state: stop=%d remove=%d status=%+v", driver.stopCalls, driver.removeCalls, driver.status)
		}
	})
}

// A saved launch replayed after a reconnect may still carry empty or
// whitespace-only Ascend platform-owned keys from before fresh assembly
// stripped them. The agent drops those keys from the copied effective
// environment and from the runtime's argv while preserving the selected
// ordinals, unrelated empty values, explicit non-empty platform values, and
// the stored source map and layers (GWKS-965). The launch here reaches its
// container-absent path, so it also guards the argv the driver sees.
func TestReplayedLaunchDropsBlankAscendPlatformKeysBeforeDockerArgv(t *testing.T) {
	own := map[string]string{
		"ASCEND_VNPU_SPECS":      "",
		"ASCEND_RUNTIME_OPTIONS": " \t ",
		"ASCEND_VISIBLE_DEVICES": "3,7",
		"USER_SETTING":           "kept",
		"UNRELATED_EMPTY":        "",
	}
	ownBefore := maps.Clone(own)
	layers := proto.LaunchEnvLayers{
		System:   map[string]string{"ASCEND_VNPU_SPECS": ""},
		Template: map[string]string{"ASCEND_RUNTIME_OPTIONS": "  "},
		User:     map[string]string{"USER_SETTING": "kept"},
	}
	layersJSON, err := json.Marshal(layers)
	if err != nil {
		t.Fatal(err)
	}
	layersBefore := proto.LaunchEnvLayers{}
	if err := json.Unmarshal(layersJSON, &layersBefore); err != nil {
		t.Fatal(err)
	}

	withFakeDockerRuntimes(t, `{"runc":{},"ascend":{}}`)
	driver := &ascendFailDriver{imageToleranceDriver: imageToleranceDriver{headlessTestDriver: headlessTestDriver{name: "docker"}, exists: []bool{true}}}
	spec := proto.InstanceDesiredState{
		UUID: "replayed-empty-platform", Image: "repo:v1", GPUIndexes: []int{3, 7}, StartTimeout: 1,
		ResolvedLaunch: proto.ResolvedLaunch{Env: own, EnvLayers: layers},
	}
	e := NewWithProber(driver, func(proto.InstanceStatus) {}, slog.Default(), t.TempDir(), &gpu.AscendProber{})
	e.startOrAdopt(t.Context(), spec)
	if driver.runCalls != 1 || len(driver.runSpecs) != 1 {
		t.Fatalf("runtime Run calls = %d, specs = %d; want one", driver.runCalls, len(driver.runSpecs))
	}
	rendered := driver.runSpecs[0].DockerRunEnv()
	want := map[string]string{
		"ASCEND_VISIBLE_DEVICES":    "3,7",
		"ASCEND_RT_VISIBLE_DEVICES": "0,1",
		"NPU_VISIBLE_DEVICES":       "0,1",
		"USER_SETTING":              "kept",
		"UNRELATED_EMPTY":           "",
	}
	if !maps.Equal(rendered, want) {
		t.Fatalf("effective env for docker argv = %v, want %v", rendered, want)
	}
	for _, key := range []string{"ASCEND_VNPU_SPECS", "ASCEND_RUNTIME_OPTIONS"} {
		if _, ok := rendered[key]; ok {
			t.Fatalf("docker argv env carries %s: %v", key, rendered)
		}
	}
	if !maps.Equal(spec.Env, ownBefore) || !maps.Equal(own, ownBefore) {
		t.Fatalf("saved env or source map changed: spec=%v source=%v", spec.Env, own)
	}
	if !maps.Equal(spec.EnvLayers.System, layersBefore.System) ||
		!maps.Equal(spec.EnvLayers.Template, layersBefore.Template) ||
		!maps.Equal(spec.EnvLayers.User, layersBefore.User) {
		t.Fatalf("saved layers changed: %+v", spec.EnvLayers)
	}

	directOwn := maps.Clone(own)
	directBefore := maps.Clone(directOwn)
	ws := runtime.WorkloadSpec{Env: directOwn}
	if err := NewWithProber(&headlessTestDriver{name: "docker"}, nil, slog.Default(), t.TempDir(), &gpu.AscendProber{}).applyDeviceInjectionForLaunch(t.Context(), &ws, spec.GPUIndexes, runtime.TargetNamed("docker"), 1); err != nil {
		t.Fatal(err)
	}
	if got := ws.DockerRunEnv(); !maps.Equal(got, want) {
		t.Fatalf("granted env = %v, want %v", got, want)
	}
	if !maps.Equal(directOwn, directBefore) {
		t.Fatalf("workload source env changed: %v, want %v", directOwn, directBefore)
	}
	if got := ws.Env; maps.Equal(got, directBefore) {
		t.Fatalf("effective workload env did not get the selected ordinals: %v", got)
	}
}

// Explicit non-empty Ascend platform-owned values remain untouched in a
// replayed container-absent launch (GWKS-965).
func TestReplayedLaunchKeepsExplicitAscendPlatformValues(t *testing.T) {
	own := map[string]string{
		"ASCEND_VNPU_SPECS":         "vir02",
		"ASCEND_RUNTIME_OPTIONS":    "NODRV",
		"ASCEND_VISIBLE_DEVICES":    "3,7",
		"ASCEND_RT_VISIBLE_DEVICES": "0,1",
		"NPU_VISIBLE_DEVICES":       "0,1",
		"UNRELATED_EMPTY":           "",
	}
	ownBefore := maps.Clone(own)
	spec := proto.InstanceDesiredState{
		UUID: "replayed-explicit-platform", Image: "repo:v1", GPUIndexes: []int{3, 7}, StartTimeout: 1,
		ResolvedLaunch: proto.ResolvedLaunch{Env: own},
	}
	withFakeDockerRuntimes(t, `{"runc":{},"ascend":{}}`)
	driver := &ascendFailDriver{imageToleranceDriver: imageToleranceDriver{headlessTestDriver: headlessTestDriver{name: "docker"}, exists: []bool{true}}}
	e := NewWithProber(driver, func(proto.InstanceStatus) {}, slog.Default(), t.TempDir(), &gpu.AscendProber{})
	e.startOrAdopt(t.Context(), spec)
	if driver.runCalls != 1 || len(driver.runSpecs) != 1 {
		t.Fatalf("runtime Run calls = %d, specs = %d; want one", driver.runCalls, len(driver.runSpecs))
	}
	got := driver.runSpecs[0].DockerRunEnv()
	for key, want := range map[string]string{
		"ASCEND_VNPU_SPECS":         "vir02",
		"ASCEND_RUNTIME_OPTIONS":    "NODRV",
		"ASCEND_VISIBLE_DEVICES":    "3,7",
		"ASCEND_RT_VISIBLE_DEVICES": "0,1",
		"NPU_VISIBLE_DEVICES":       "0,1",
	} {
		if got[key] != want {
			t.Fatalf("%s=%q, want %q", key, got[key], want)
		}
	}
	if value, ok := got["UNRELATED_EMPTY"]; !ok || value != "" {
		t.Fatalf("unrelated empty variable = %q (present %v), want empty", value, ok)
	}
	if !maps.Equal(spec.Env, ownBefore) || !maps.Equal(own, ownBefore) {
		t.Fatalf("saved env or source map changed: spec=%v source=%v", spec.Env, own)
	}
}

func TestDropEmptyPlatformOwnedEnvUsesVendorDeclarations(t *testing.T) {
	env := map[string]string{
		"ASCEND_VNPU_SPECS":      " ",
		"ASCEND_RUNTIME_OPTIONS": "",
		"ASCEND_RUNTIME_MOUNTS":  "",
		"ASCEND_ALLOW_LINK":      " ",
		"ASCEND_VISIBLE_DEVICES": "",
		"UNRELATED_EMPTY":        "",
	}
	accelerator.DropEmptyPlatformOwnedEnv(env)
	want := map[string]string{
		"ASCEND_RUNTIME_MOUNTS":  "",
		"ASCEND_ALLOW_LINK":      " ",
		"ASCEND_VISIBLE_DEVICES": "",
		"UNRELATED_EMPTY":        "",
	}
	if !maps.Equal(env, want) {
		t.Fatalf("env after drop = %v, want %v", env, want)
	}
}

type ascendFallbackDriver struct {
	imageToleranceDriver
	stopCalls   int
	removeCalls int
	failFirst   error
}

func (d *ascendFallbackDriver) Run(_ context.Context, ws runtime.WorkloadSpec) (string, error) {
	d.runCalls++
	d.runSpecs = append(d.runSpecs, ws)
	if d.runCalls == 1 && d.failFirst != nil {
		d.status = runtime.Status{Exists: true}
		return "", d.failFirst
	}
	d.status = runtime.Status{Exists: true, Running: true}
	return "cid-runc", nil
}

func (d *ascendFallbackDriver) Stop(context.Context, string) error {
	d.stopCalls++
	return nil
}

func (d *ascendFallbackDriver) Remove(context.Context, string) error {
	d.removeCalls++
	d.status = runtime.Status{}
	return nil
}

// When Layer 1 (--runtime ascend) fails container creation due to an
// ascend-docker-runtime or prestart hook error, the engine cleans up the
// failed container and retries once with Layer 2 (--runtime runc direct device
// passthrough). Subsequent launches on the same prober then go straight to
// Layer 2 while the cooldown is active.
func TestAscendDockerLaunchFallsBackToPlainRuncWhenAscendRuntimeFails(t *testing.T) {
	withFakeDockerRuntimes(t, `{"runc":{},"ascend":{}}`)
	driver := &ascendFallbackDriver{
		imageToleranceDriver: imageToleranceDriver{headlessTestDriver: headlessTestDriver{name: "docker"}, exists: []bool{true, true}},
		failFirst:            errors.Join(runtime.ErrRuntimeClassLaunchFailed, errors.New("Error response from daemon: OCI runtime create failed: error running hook: ascend-docker-hook exited with status 1")),
	}
	prober := &gpu.AscendProber{}
	e := NewWithProber(driver, func(proto.InstanceStatus) {}, slog.Default(), t.TempDir(), prober)

	ws := runtime.WorkloadSpec{Name: "gpuworks-ascend-fb", Image: "repo:v1", Env: map[string]string{"USER_SETTING": "kept"}}
	if err := e.applyDeviceInjectionForLaunch(t.Context(), &ws, []int{3, 7}, runtime.TargetNamed("docker"), 1); err != nil {
		t.Fatal(err)
	}
	spec := proto.InstanceDesiredState{UUID: "ascend-fb", Image: "repo:v1", GPUIndexes: []int{3, 7}, NNodes: 1}
	id, err := e.runContainerWithFallback(t.Context(), driver, spec, ws.Name, &ws)
	if err != nil || id != "cid-runc" {
		t.Fatalf("runContainerWithFallback = (%q, %v), want (cid-runc, nil)", id, err)
	}
	if driver.runCalls != 2 || driver.stopCalls != 1 || driver.removeCalls != 1 {
		t.Fatalf("calls: run=%d stop=%d remove=%d, want 2/1/1", driver.runCalls, driver.stopCalls, driver.removeCalls)
	}
	if got := driver.runSpecs[0].Grant.RuntimeClass; got != "ascend" {
		t.Fatalf("attempt 1 runtime class = %q, want ascend", got)
	}
	second := driver.runSpecs[1]
	if got := second.Grant.RuntimeClass; got != runtime.PlainRuntimeClass {
		t.Fatalf("attempt 2 runtime class = %q, want %q", got, runtime.PlainRuntimeClass)
	}
	if _, ok := second.Env["ASCEND_VISIBLE_DEVICES"]; ok {
		t.Fatalf("attempt 2 env retained ASCEND_VISIBLE_DEVICES: %v", second.Env)
	}
	if second.Env["ASCEND_RT_VISIBLE_DEVICES"] != "0,1" || second.Env["NPU_VISIBLE_DEVICES"] != "0,1" || second.Env["USER_SETTING"] != "kept" {
		t.Fatalf("attempt 2 env = %v", second.Env)
	}
	if len(second.Mounts) < 5 {
		t.Fatalf("attempt 2 mounts = %+v, want host driver mounts", second.Mounts)
	}

	// Next launch on the same prober goes straight to plain runc during cooldown.
	wsNext := runtime.WorkloadSpec{Name: "gpuworks-ascend-fb-2", Image: "repo:v1"}
	if err := e.applyDeviceInjectionForLaunch(t.Context(), &wsNext, []int{3}, runtime.TargetNamed("docker"), 1); err != nil {
		t.Fatal(err)
	}
	if wsNext.Grant.RuntimeClass != runtime.PlainRuntimeClass {
		t.Fatalf("next launch runtime class = %q, want %q during cooldown", wsNext.Grant.RuntimeClass, runtime.PlainRuntimeClass)
	}
}
