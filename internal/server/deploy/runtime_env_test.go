package deploy

import (
	"errors"
	"fmt"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The environment keys of ADR 0129 decision 8: a device switch turned on
// and a platform-owned key with a value are host access items, judged by
// meaning (name and value); a switch at its off value and an empty key take
// nothing; card selection keys and runtime options are only warned about;
// keys no vendor's runtime reads are the workload's own.
//
//	go test ./internal/server/deploy/ -run TestRuntimeEnvItemsFollowADR0129Decision8
func TestRuntimeEnvItemsFollowADR0129Decision8(t *testing.T) {
	env := map[string]string{
		"NVIDIA_MOFED":           "enabled",
		"NVIDIA_GDS":             "disabled",
		"NVIDIA_GDRCOPY":         " Disabled ",
		"NVIDIA_IMEX_CHANNELS":   "0",
		"NVIDIA_NVSWITCH":        "",
		"ASCEND_VNPU_SPECS":      "vir02",
		"ASCEND_RUNTIME_OPTIONS": "",
		"NVIDIA_VISIBLE_DEVICES": "all",
		"DOCKER_RESOURCE_GPU":    "all",
		"ASCEND_RUNTIME_MOUNTS":  "extra",
		"CUDA_VISIBLE_DEVICES":   "0",
		"HF_HOME":                "/cache",
	}
	var got []string
	for _, item := range EnvHostAccess(env) {
		refusal := fmt.Sprint(item.Refusal())
		got = append(got, fmt.Sprintf("%s owned=%v %s", item.EnvKey, item.Owned, item.Key()))
		code := messages.ErrorEnvHostAccessRefused
		warning := messages.WarningEnvHostAccess
		if item.Owned {
			code, warning = messages.ErrorEnvPlatformOwnedRefused, messages.WarningEnvPlatformOwned
		}
		if !containsCode(item.Refusal(), code) || item.Warning().Code != warning || item.Warning().Params["key"] != item.EnvKey {
			t.Fatalf("%s: refusal %s, warning %+v", item.EnvKey, refusal, item.Warning())
		}
	}
	want := "[ASCEND_VNPU_SPECS owned=true env:ASCEND_VNPU_SPECS=vir02 NVIDIA_IMEX_CHANNELS owned=false env:NVIDIA_IMEX_CHANNELS=0 NVIDIA_MOFED owned=false env:NVIDIA_MOFED=enabled]"
	if fmt.Sprint(got) != want {
		t.Fatalf("items = %v\nwant    %s", got, want)
	}
	if items := (ContainerOverrides{Env: env, DockerArgs: []string{"--privileged"}}).HostAccess(); len(items) != 4 || items[0].Option != "--privileged" || items[3].EnvKey != "NVIDIA_MOFED" {
		t.Fatalf("overrides items = %+v", items)
	}

	var warned []string
	// An annotation that asks for CDI devices is host access, not one of
	// these warnings.
	for _, w := range LaunchLayerWarnings(env, []string{"--annotation", "cdi.k8s.io/x=nvidia.com/gpu=all", "--annotation=a=b", "--annotation", "io.example/trace=on", "--annotation=NVIDIA.cdi.k8s.io/y=z", "--group-add", "video"}) {
		warned = append(warned, fmt.Sprintf("%s %v%v", w.Code, w.Params["key"], w.Params["arg"]))
	}
	wantWarned := "[ENV_VENDOR_RUNTIME_OPTION ASCEND_RUNTIME_MOUNTS<nil> ENV_IGNORED DOCKER_RESOURCE_GPU<nil> ENV_IGNORED NVIDIA_VISIBLE_DEVICES<nil> DOCKER_ARG_ANNOTATION <nil>--annotation=a=b DOCKER_ARG_ANNOTATION <nil>--annotation io.example/trace=on]"
	if fmt.Sprint(warned) != wantWarned {
		t.Fatalf("warnings = %v\nwant       %s", warned, wantWarned)
	}
	if items, warnings := EnvHostAccess(map[string]string{"HF_HOME": "/x"}), LaunchLayerWarnings(nil, []string{"--ulimit", "memlock=-1"}); items != nil || warnings != nil {
		t.Fatalf("ordinary env and args: %v %v", items, warnings)
	}
}

// An empty value states nothing (ADR 0129 decision 8), so neither a
// template nor a deployment hands a container an empty platform-owned key:
// Ascend's runtime fails to create a task when ASCEND_VNPU_SPECS is set at
// all beside ASCEND_VISIBLE_DEVICES, empty included (GWKS-965). The launch
// is what the agent renders, so the key has to be gone here, not only in
// the template's or the deployment's own environment.
//
//	go test ./internal/server/deploy/ -run TestLaunchDropsEmptyPlatformOwnedEnv
func TestLaunchDropsEmptyPlatformOwnedEnv(t *testing.T) {
	for name, tc := range map[string]struct {
		templateEnv map[string]string
		unset       []string
		overrides   ContainerOverrides
		want        map[string]string
	}{
		"deployment": {
			overrides: ContainerOverrides{Env: map[string]string{
				"ASCEND_VNPU_SPECS": "", "ASCEND_RUNTIME_OPTIONS": " ", "ASCEND_VISIBLE_DEVICES": "0",
			}},
			want: map[string]string{"ASCEND_VISIBLE_DEVICES": "0"},
		},
		"template": {
			templateEnv: map[string]string{"ASCEND_VNPU_SPECS": "  ", "ASCEND_RUNTIME_OPTIONS": ""},
		},
		"template empty and explicitly unset": {
			templateEnv: map[string]string{"ASCEND_VNPU_SPECS": "  ", "ASCEND_RUNTIME_OPTIONS": "NODRV"},
			unset:       []string{"ASCEND_RUNTIME_OPTIONS"},
		},
		"template value unset": {
			templateEnv: map[string]string{"ASCEND_VNPU_SPECS": "vir02", "ASCEND_RUNTIME_OPTIONS": "NODRV"},
			unset:       []string{"ASCEND_VNPU_SPECS"},
			want:        map[string]string{"ASCEND_RUNTIME_OPTIONS": "NODRV"},
		},
		"deployment whitespace overrides template": {
			templateEnv: map[string]string{"ASCEND_VNPU_SPECS": "vir02"},
			overrides:   ContainerOverrides{Env: map[string]string{"ASCEND_VNPU_SPECS": " \t "}},
		},
		"deployment empty removes template value": {
			templateEnv: map[string]string{"ASCEND_VNPU_SPECS": "vir02"},
			overrides:   ContainerOverrides{Env: map[string]string{"ASCEND_VNPU_SPECS": ""}},
		},
		"template value without an override remains": {
			templateEnv: map[string]string{"ASCEND_VNPU_SPECS": "vir02"},
			want:        map[string]string{"ASCEND_VNPU_SPECS": "vir02"},
		},
		"deployment value over empty template remains": {
			templateEnv: map[string]string{"ASCEND_VNPU_SPECS": ""},
			overrides:   ContainerOverrides{Env: map[string]string{"ASCEND_VNPU_SPECS": "vir02"}},
			want:        map[string]string{"ASCEND_VNPU_SPECS": "vir02"},
		},
		"deployment states what the template left empty": {
			templateEnv: map[string]string{"ASCEND_RUNTIME_OPTIONS": ""},
			overrides:   ContainerOverrides{Env: map[string]string{"ASCEND_RUNTIME_OPTIONS": "NODRV"}},
			want:        map[string]string{"ASCEND_RUNTIME_OPTIONS": "NODRV"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			input := ascendCompatLaunchInput(proto.RuntimePreferenceDocker)
			input.Params.TemplateEnv = tc.templateEnv
			input.ContainerOverrides = tc.overrides
			input.ContainerOverrides.EnvUnset = tc.unset
			launch, err := ResolveLaunch(input)
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"ASCEND_VNPU_SPECS", "ASCEND_RUNTIME_OPTIONS"} {
				value, ok := launch.Env[key]
				want, stated := tc.want[key]
				if stated {
					if !ok || value != want {
						t.Fatalf("launch env %s=%q (present %v), want %q", key, value, ok, want)
					}
				} else if ok {
					t.Fatalf("launch env carries %s=%q, want absent", key, value)
				}
			}
		})
	}
}

func containsCode(err error, code string) bool {
	var product *messages.ProductError
	return errors.As(err, &product) && product.Code() == code
}

// On an NVIDIA slice the keys HAMi-core reads for a limit the platform sets
// are named as ignored (GWKS-898), from the list the agent drops them by:
// memory keys always, compute keys only when the compute is limited.
//
//	go test ./internal/server/deploy/ -run TestPartitionLimitEnvWarningsNameWhatTheAgentDrops
func TestPartitionLimitEnvWarningsNameWhatTheAgentDrops(t *testing.T) {
	env := map[string]string{
		"CUDA_DEVICE_MEMORY_LIMIT":        "80g",
		"CUDA_DEVICE_MEMORY_LIMIT_0":      "80g",
		"CUDA_DEVICE_MEMORY_SHARED_CACHE": "/tmp/x",
		"CUDA_REDIRECT":                   "/usr/lib/libcuda.so.1",
		"CUDA_DEVICE_SM_LIMIT":            "100",
		"GPU_CORE_UTILIZATION_POLICY":     "DISABLE",
		"CUDA_VISIBLE_DEVICES":            "0",
		"HF_HOME":                         "/cache",
	}
	keys := func(warnings []messages.Warning) []string {
		var got []string
		for _, w := range warnings {
			if w.Code != messages.WarningEnvPartitionLimitIgnored {
				t.Fatalf("code %s", w.Code)
			}
			got = append(got, fmt.Sprint(w.Params["key"]))
		}
		return got
	}
	if got, want := fmt.Sprint(keys(PartitionLimitEnvWarnings(env, false))), "[CUDA_DEVICE_MEMORY_LIMIT CUDA_DEVICE_MEMORY_LIMIT_0 CUDA_DEVICE_MEMORY_SHARED_CACHE CUDA_REDIRECT]"; got != want {
		t.Fatalf("compute not limited: %s, want %s", got, want)
	}
	if got, want := fmt.Sprint(keys(PartitionLimitEnvWarnings(env, true))), "[CUDA_DEVICE_MEMORY_LIMIT CUDA_DEVICE_MEMORY_LIMIT_0 CUDA_DEVICE_MEMORY_SHARED_CACHE CUDA_DEVICE_SM_LIMIT CUDA_REDIRECT GPU_CORE_UTILIZATION_POLICY]"; got != want {
		t.Fatalf("compute limited: %s, want %s", got, want)
	}
	if got := PartitionLimitEnvWarnings(map[string]string{"HF_HOME": "/x"}, true); got != nil {
		t.Fatalf("ordinary env: %v", got)
	}
}
