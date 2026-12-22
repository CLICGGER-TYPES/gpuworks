package engine

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
)

func withFakeDockerRuntimes(t *testing.T, runtimesJSON string) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = info ]; then\n  printf '%s\\n' '" + runtimesJSON + "'\n  exit 0\nfi\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

// Exercise the real existing backends through the shared extension seam.
// Neither prober needs host I/O for Docker injection, so this also runs on Mac.
func TestExistingBackendInjectionPreservedWithTopology(t *testing.T) {
	for _, tc := range []struct {
		name           string
		prober         func() gpu.Prober
		driver         string
		dockerRuntimes string
		args           []string
		env            map[string]string
	}{
		{"nvidia-docker", func() gpu.Prober { return &gpu.SMIProber{} }, "docker", "", []string{"--gpus", `"device=3,7"`}, map[string]string{"CUDA_VISIBLE_DEVICES": "0,1"}},
		{"nvidia-nerdctl", func() gpu.Prober { return &gpu.SMIProber{} }, "nerdctl", "", []string{"--gpus", `"device=3,7"`}, map[string]string{"CUDA_VISIBLE_DEVICES": "0,1"}},
		{"nvidia-udocker", func() gpu.Prober { return &gpu.SMIProber{} }, "udocker", "", []string{"--gpus", `"device=3,7"`}, map[string]string{"CUDA_VISIBLE_DEVICES": "3,7"}},
		{"ascend-docker", func() gpu.Prober { return &gpu.AscendProber{} }, "docker", `{"runc":{},"ascend":{}}`, []string{"--runtime", "ascend"}, map[string]string{"ASCEND_VISIBLE_DEVICES": "3,7", "ASCEND_RT_VISIBLE_DEVICES": "0,1", "NPU_VISIBLE_DEVICES": "0,1"}},
	} {
		for _, nodes := range []int{1, 2} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.dockerRuntimes != "" {
					withFakeDockerRuntimes(t, tc.dockerRuntimes)
				}
				e := NewWithProber(&headlessTestDriver{name: tc.driver}, nil, slog.Default(), t.TempDir(), tc.prober())
				user := []string{"--ulimit=memlock=65536:65536", "--ipc=host"}
				mount := runtime.Mount{Source: "/weights", Target: "/model", ReadOnly: true}
				ws := runtime.WorkloadSpec{Env: map[string]string{"USER_SETTING": "kept"}, DockerArgs: append([]string(nil), user...), Mounts: []runtime.Mount{mount}}
				if err := e.applyDeviceInjectionForLaunch(context.Background(), &ws, []int{3, 7}, runtime.TargetNamed(tc.driver), nodes); err != nil {
					t.Fatal(err)
				}
				wantEnv := map[string]string{"USER_SETTING": "kept"}
				for k, v := range tc.env {
					wantEnv[k] = v
				}
				if !reflect.DeepEqual(ws.DockerRunArgs(), append(user, tc.args...)) || !reflect.DeepEqual(ws.Env, wantEnv) || !reflect.DeepEqual(ws.Mounts, []runtime.Mount{mount}) {
					t.Fatalf("existing backend contract changed: %+v", ws)
				}
				if err := e.applyDeviceInjectionForLaunch(context.Background(), &runtime.WorkloadSpec{}, nil, runtime.TargetNamed(tc.driver), nodes); err != nil {
					t.Fatal(err)
				}
			})
		}
	}

	t.Run("ascend-docker-runc-fallback", func(t *testing.T) {
		withFakeDockerRuntimes(t, `{"runc":{}}`)
		e := NewWithProber(&headlessTestDriver{name: "docker"}, nil, slog.Default(), t.TempDir(), &gpu.AscendProber{})
		user := []string{"--ipc=host"}
		mount := runtime.Mount{Source: "/weights", Target: "/model", ReadOnly: true}
		ws := runtime.WorkloadSpec{Env: map[string]string{"USER_SETTING": "kept"}, DockerArgs: append([]string(nil), user...), Mounts: []runtime.Mount{mount}}
		if err := e.applyDeviceInjectionForLaunch(context.Background(), &ws, []int{3, 7}, runtime.TargetNamed("docker"), 1); err != nil {
			t.Fatal(err)
		}
		wantPrefix := []string{"--ipc=host", "--runtime", runtime.PlainRuntimeClass, "--device", "/dev/davinci3", "--device", "/dev/davinci7"}
		gotArgs := ws.DockerRunArgs()
		if len(gotArgs) < len(wantPrefix) || !reflect.DeepEqual(gotArgs[:len(wantPrefix)], wantPrefix) {
			t.Fatalf("docker runc fallback args = %+v, want prefix %+v", gotArgs, wantPrefix)
		}
		wantEnv := map[string]string{"USER_SETTING": "kept", "ASCEND_RT_VISIBLE_DEVICES": "0,1", "NPU_VISIBLE_DEVICES": "0,1"}
		if !reflect.DeepEqual(ws.Env, wantEnv) {
			t.Fatalf("docker runc fallback env = %+v, want %+v", ws.Env, wantEnv)
		}
		if len(ws.Mounts) < 6 {
			t.Fatalf("docker runc fallback mounts = %+v, want user mount plus host driver mounts", ws.Mounts)
		}
	})
}

// These backend validators still fail before workload mutation when their CLI
// is absent. The new topology extension must not override their diagnostics.
func TestExistingNativeBackendsKeepTheirValidation(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, tc := range []struct {
		prober gpu.Prober
		cli    string
	}{
		{&gpu.PPUProber{}, "ppu-smi"}, {&gpu.HygonProber{}, "hy-smi"},
	} {
		e := NewWithProber(&headlessTestDriver{name: "docker"}, nil, slog.Default(), t.TempDir(), tc.prober)
		for _, nodes := range []int{1, 2} {
			ws := runtime.WorkloadSpec{DockerArgs: []string{"--ipc=host"}, Env: map[string]string{"kept": "yes"}}
			err := e.applyDeviceInjectionForLaunch(t.Context(), &ws, []int{0}, runtime.TargetNamed("docker"), nodes)
			if err == nil || !strings.Contains(err.Error(), tc.cli) || !reflect.DeepEqual(ws.DockerRunArgs(), []string{"--ipc=host"}) || !reflect.DeepEqual(ws.Env, map[string]string{"kept": "yes"}) {
				t.Fatalf("%s: %+v %v", tc.cli, ws, err)
			}
			if err := e.applyDeviceInjectionForLaunch(t.Context(), &ws, nil, runtime.TargetNamed("docker"), nodes); err != nil {
				t.Fatal(err)
			}
		}
	}
}
