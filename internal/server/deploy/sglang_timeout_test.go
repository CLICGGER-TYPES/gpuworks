package deploy

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
)

// A managed eight-way launch timed out in TCPStore.get("0") at 600000 ms
// while rank zero was still compiling DeepGEMM. Exercise the command through
// materialization, including what a subsequent scheduler pass reads.
func sglangTimeoutInput(t *testing.T, base *LaunchConfig) ResolveLaunchInput {
	t.Helper()
	return sglangTimeoutImage(t, base, "gpuworks/gpuworks-runner:hggc13.0-sglang0.5.23-r5", "")
}

func sglangTimeoutImage(t *testing.T, base *LaunchConfig, image, version string) ResolveLaunchInput {
	t.Helper()
	in := sglangSeverityInput(t)
	in.Image = image
	in.DefaultStartTimeoutSec = 1800
	in.Params.Vendor = "ppu"
	in.Params.AssignedGPUs, in.Params.TensorParallel = 8, 8
	command, err := ResolveEffectiveCommand(in.ContainerOverrides, nil)
	if err != nil {
		t.Fatal(err)
	}
	m, err := Materialize(MaterializeInput{
		Engine: EngineSGLang, EngineVersion: ImageEngineVersion(EngineSGLang, in.Image, version),
		Command: &command, Base: base,
	})
	if err != nil {
		t.Fatal(err)
	}
	in.Params.Quick = m.Quick
	return in
}

func TestSGLangDistributedTimeout(t *testing.T) {
	// SGLang v0.5.23 srt/arg_groups/fields/device.py sets the hard watchdog
	// to 300 s. The two timeouts have independent lower bounds.
	for _, tc := range []struct {
		name                 string
		template, deployment int
		want                 int
		source               string
		flag                 []string
	}{
		{"cluster", 0, 0, 1800, "cluster", []string{"--dist-timeout", "1800", "--watchdog-timeout", "1800"}},
		{"template", 3600, 0, 3600, "template", []string{"--dist-timeout", "3600", "--watchdog-timeout", "3600"}},
		{"deployment", 3600, 7200, 7200, "deployment", []string{"--dist-timeout", "7200", "--watchdog-timeout", "7200"}},
		{"shorter than both", 3600, 120, 120, "deployment", nil},
		{"at watchdog default", 3600, 300, 300, "deployment", nil},
		{"just over watchdog", 0, 301, 301, "deployment", []string{"--watchdog-timeout", "301"}},
		{"at distributed default", 0, 600, 600, "deployment", []string{"--watchdog-timeout", "600"}},
		{"just over native", 0, 601, 601, "deployment", []string{"--dist-timeout", "601", "--watchdog-timeout", "601"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := sglangTimeoutInput(t, nil)
			in.TemplateStartTimeoutSec, in.StartTimeoutSec = tc.template, tc.deployment
			launch, err := ResolveLaunch(in)
			if err != nil {
				t.Fatal(err)
			}
			if launch.StartTimeoutSeconds != tc.want || launch.StartTimeoutSource != tc.source || launch.EngineStartTimeoutSeconds != 0 || launch.StartTimeoutConflict {
				t.Fatalf("startup budget = %d/%s, engine %d, conflict %v", launch.StartTimeoutSeconds, launch.StartTimeoutSource, launch.EngineStartTimeoutSeconds, launch.StartTimeoutConflict)
			}
			want := append(launchArguments(in.Engine.Build(in.Params)), tc.flag...)
			if got := launchArguments(launch); !slices.Equal(got, want) {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}

func TestSGLangTimeoutStoredLaunchAndEdit(t *testing.T) {
	current := sglangTimeoutInput(t, nil)
	encoded, err := json.Marshal(current.Params.Quick)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, quick string
		want        bool
	}{
		{"pre-upgrade", `{"log_level":"info"}`, false},
		{"new", string(encoded), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := StoredLaunchConfig{Engine: EngineSGLang, QuickParamsJSON: tc.quick}
			normalized, changed, err := NormalizeStoredLaunchConfig(row)
			if err != nil || changed {
				t.Fatalf("normalization changed %q to %q, err=%v", tc.quick, normalized.QuickParamsJSON, err)
			}
			var saved LaunchConfig
			if err := json.Unmarshal([]byte(normalized.QuickParamsJSON), &saved); err != nil {
				t.Fatal(err)
			}
			restart := current
			restart.StoredLaunch, restart.Params.Quick = true, saved
			edit := sglangTimeoutInput(t, &saved)
			edit.StartTimeoutSec = 3600
			for _, in := range []ResolveLaunchInput{restart, edit} {
				launch, err := ResolveLaunch(in)
				if err != nil {
					t.Fatal(err)
				}
				want := launchArguments(in.Engine.Build(in.Params))
				if tc.want {
					value := "1800"
					if !in.StoredLaunch {
						value = "3600"
					}
					want = append(want, "--dist-timeout", value, "--watchdog-timeout", value)
				}
				if got := launchArguments(launch); !slices.Equal(got, want) {
					t.Fatalf("stored=%v got %q, want %q", in.StoredLaunch, got, want)
				}
			}
		})
	}
}

func TestSGLangTimeoutLeavesOtherCommandsIntact(t *testing.T) {
	newInput := sglangTimeoutInput(t, nil)
	// These launches must match the same commands built from a pre-upgrade row.
	for name, change := range map[string]func(*ResolveLaunchInput){
		"catalog overrides tag": func(in *ResolveLaunchInput) { *in = sglangTimeoutImage(t, nil, in.Image, "0.5.2") },
		"unsupported device":    func(in *ResolveLaunchInput) { in.Params.ExtraArgs = []string{"--device=cpu"} },
		"elastic backend":       func(in *ResolveLaunchInput) { in.Params.ExtraArgs = []string{"--elastic-ep-backend", "mooncake"} },
		"other vendor":          func(in *ResolveLaunchInput) { in.Params.Vendor = "ascend" },
		"image entry":           func(in *ResolveLaunchInput) { in.ContainerOverrides.CommandMode = "image-entry" },
		"independent replicas": func(in *ResolveLaunchInput) {
			in.Params.TensorParallel = 1
			in.Params.Quick.DP = 8
		},
		"explicit flags": func(in *ResolveLaunchInput) {
			in.Entrypoint = []string{"python", "-m", "sglang.launch_server", "--dist-timeout=1234"}
			in.Params.ExtraArgs = []string{"--watchdog-timeout", "250.5"}
		},
		"config file":     func(in *ResolveLaunchInput) { in.Params.ExtraArgs = []string{"--config=/etc/serve.yaml"} },
		"single card":     func(in *ResolveLaunchInput) { in.Params.AssignedGPUs, in.Params.TensorParallel = 1, 1 },
		"unknown release": func(in *ResolveLaunchInput) { *in = sglangTimeoutImage(t, nil, "lmsysorg/sglang:latest", "") },
		"unknown backend": func(in *ResolveLaunchInput) { in.Params.Vendor = "" },
		"wrapper":         func(in *ResolveLaunchInput) { in.Entrypoint = []string{"custom-wrapper"} },
		"detected":        func(in *ResolveLaunchInput) { in.Entrypoint = []string{"sglang", "serve"} },
		"diffusion":       func(in *ResolveLaunchInput) { in.Entrypoint = []string{"sglang", "serve", "--model-type=diffusion"} },
		"manual": func(in *ResolveLaunchInput) {
			in.ContainerOverrides = ContainerOverrides{CommandMode: "manual", CmdDisplay: "python -m sglang.launch_server --tp-size 8 --port 30000"}
		},
		"complete argv": func(in *ResolveLaunchInput) {
			in.Entrypoint = []string{"python", "-m", "sglang.launch_server"}
			in.ContainerOverrides.CmdDisplay = "--tp-size 8 --port 30000"
		},
	} {
		t.Run(name, func(t *testing.T) {
			in := newInput
			change(&in)
			got, err := ResolveLaunch(in)
			if err != nil {
				t.Fatal(err)
			}
			in.Params.Quick.AutoTimeoutFlags = nil
			want, err := ResolveLaunch(in)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("got %q, want %q, err=%v", launchArguments(got), launchArguments(want), err)
			}
		})
	}
}

func TestSGLangTimeoutPipelineAndTemplateEntrypoint(t *testing.T) {
	in := sglangTimeoutInput(t, nil)
	in.Params.TensorParallel, in.Params.PipelineParallel = 1, 8
	in.Entrypoint = []string{"sglang", "serve", "--model-type=llm"}
	got, err := ResolveLaunch(in)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Entrypoint, in.Entrypoint) || len(got.Argv) < 4 || !slices.Equal(got.Argv[len(got.Argv)-4:], []string{"--dist-timeout", "1800", "--watchdog-timeout", "1800"}) {
		t.Fatalf("split command = %q %q", got.Entrypoint, got.Argv)
	}
}

func TestSGLangTimeoutPolicyStaysInternal(t *testing.T) {
	quick := sglangTimeoutInput(t, nil).Params.Quick
	raw := map[string]any{AutoTimeoutFlagsKey: quick.AutoTimeoutFlags}
	if _, err := Materialize(MaterializeInput{Engine: EngineSGLang, Raw: raw}); err == nil {
		t.Fatal("request could select automatic flags")
	}
	if len(RequestQuickParams(raw)) != 0 {
		t.Fatal("internal policy leaked into an editable draft")
	}
	for _, extra := range [][]string{nil, {"--dist-timeout=800", "--watchdog-timeout", "1200"}} {
		exported, err := ExportLaunchArgs(EngineSGLang, quick, nil, extra)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(exported.Dropped, AutoTimeoutFlagsKey) || flagSet(exported.Args)["--dist-timeout"] != (extra != nil) || flagSet(exported.Args)["--watchdog-timeout"] != (extra != nil) {
			t.Fatalf("export for %q = %+v", extra, exported)
		}
	}
}

// The Qwen3.8 Flash Next recipe sets --watchdog-timeout 1200. A template
// or user setting for one wait must not disable defaults for another.
func TestSGLangTimeoutIndependentOverrides(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		template, user, added []string
	}{
		{"template dist", []string{"--dist-timeout", "900"}, nil, []string{"--watchdog-timeout", "1800"}},
		{"template watchdog", []string{"--watchdog-timeout", "1200"}, nil, []string{"--dist-timeout", "1800"}},
		{"user dist overrides template", []string{"--dist-timeout", "900"}, []string{"--dist-timeout=420"}, []string{"--watchdog-timeout", "1800"}},
		{"user watchdog overrides template", []string{"--watchdog-timeout", "1200"}, []string{"--watchdog-timeout=90.5"}, []string{"--dist-timeout", "1800"}},
		{"underscores", []string{"--dist_timeout=600"}, []string{"--watchdog_timeout=1200"}, nil},
		{"both stated", []string{"--watchdog-timeout=1200"}, []string{"--dist-timeout", "7200"}, nil},
		{"only soft watchdog", nil, []string{"--soft-watchdog-timeout", "10"}, []string{"--dist-timeout", "1800", "--watchdog-timeout", "1800"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := sglangTimeoutInput(t, nil)
			in.Params.TemplateArgs, in.Params.ExtraArgs = tc.template, tc.user
			got, err := ResolveLaunch(in)
			if err != nil {
				t.Fatal(err)
			}
			want := append(launchArguments(in.Engine.Build(in.Params)), tc.added...)
			if args := launchArguments(got); !slices.Equal(args, want) {
				t.Fatalf("got %q, want %q", args, want)
			}
		})
	}
}

func TestSGLangTimeoutImageEditKeepsOnlySupportedDefaults(t *testing.T) {
	current := sglangTimeoutInput(t, nil).Params.Quick
	both := []string{"--dist-timeout", "--watchdog-timeout"}
	cmd, err := ResolveEffectiveCommand(ContainerOverrides{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		base    LaunchConfig
		changed bool
		version string
		want    []string
	}{
		{"same reference lost metadata", current, false, "", both},
		{"another supported release", current, true, "0.5.12", both},
		{"unknown replacement", current, true, "", nil},
		{"older replacement", current, true, "0.5.9", nil},
		{"pre-upgrade stays unchanged", LaunchConfig{}, true, "0.5.23", nil},
		{"no new defaults on edit", LaunchConfig{AutoTimeoutFlags: []string{"--dist-timeout"}}, true, "0.5.23", []string{"--dist-timeout"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := Materialize(MaterializeInput{Engine: EngineSGLang, Command: &cmd, Base: &tc.base, ImageChanged: tc.changed, EngineVersion: tc.version})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(m.Quick.AutoTimeoutFlags, tc.want) {
				t.Errorf("saved flags = %q, want %q", m.Quick.AutoTimeoutFlags, tc.want)
			}
		})
	}
	if !slices.Equal(current.AutoTimeoutFlags, both) {
		t.Fatal("editing rewrote the original snapshot")
	}
}
