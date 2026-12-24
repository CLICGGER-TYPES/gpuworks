package deployment

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// jsonList is a JSON array of strings without characters to escape.
func jsonList(values []string) string {
	if len(values) == 0 {
		return "[]"
	}
	return `["` + strings.Join(values, `","`) + `"]`
}

// A create and an edit judge the launch that runs, with the variables of the
// template's placement resolver filled in, whatever shape its command has. For
// each shape both find the same risky parts, the create shows the values that
// run, and taking back a harmless override is no new risk.
func TestCreateAndEditJudgeTheSameLaunch(t *testing.T) {
	const remote = "trust_remote_code huggingface:someone/x · --trust-remote-code"
	variables := map[string]any{"TOK": "someone/tok", "EXTRA": "--trust-remote-code", "SITE": "https://mirror.example", "PROGRAM": "exec serve", "COUNT": int64(4), "CARDS": "0"}
	manual := func(command string) deploy.ContainerOverrides {
		return deploy.ContainerOverrides{CommandMode: "manual", CmdDisplay: command}
	}
	for name, tc := range map[string]struct {
		args, entrypoint, prepare []string
		script                    string // the template's preparation script
		manual                    string // the template's own script, as its row has it
		env                       map[string]string
		overrides                 deploy.ContainerOverrides
		want                      []string // the high risks a create shows
	}{
		"engine command":             {args: []string{"--tokenizer", "${TOK}"}, overrides: deploy.ContainerOverrides{}, want: nil},
		"engine command, any option": {args: []string{"${EXTRA}", "--tokenizer", "${TOK}"}, want: []string{remote, "trust_remote_code --tokenizer someone/tok · --trust-remote-code"}},
		"engine mode, unused script": {args: []string{"--seed", "${COUNT}"}, manual: "exec ${GPUWORKS_PROGRAM}", overrides: deploy.ContainerOverrides{CommandMode: "engine"}},
		"own entrypoint": {entrypoint: []string{"python3", "-c", "${PROGRAM}"}, args: []string{"${EXTRA}"},
			want: []string{"custom_entrypoint python3 -c exec serve", remote}},
		"deployment's entrypoint": {args: []string{"${EXTRA}"}, overrides: deploy.ContainerOverrides{EntrypointDisplay: `["python3"]`},
			want: []string{"custom_entrypoint python3", remote}},
		"image entry": {args: []string{"${EXTRA}"}, overrides: deploy.ContainerOverrides{CommandMode: "image-entry"},
			want: []string{"manual_command <image entrypoint>", remote}},
		"manual script": {entrypoint: []string{"wrapper"}, overrides: manual("exec vllm serve /model --port ${GPUWORKS_API_PORT} ${GPUWORKS_EXTRA} ${HOME}"),
			want: []string{"manual_command exec vllm serve /model --port ${GPUWORKS_API_PORT} --trust-remote-code ${HOME}", remote}},
		"manual arguments": {overrides: manual(`["vllm","serve","/model","${GPUWORKS_EXTRA}"]`),
			want: []string{"manual_command vllm serve /model --trust-remote-code", remote}},
		"manual arguments on an entrypoint": {entrypoint: []string{"/bin/sh", "-c", "${PROGRAM}"}, overrides: manual(`["${GPUWORKS_EXTRA}"]`),
			want: []string{"custom_entrypoint /bin/sh -c exec serve", "manual_command /bin/sh -c 'exec serve' --trust-remote-code", remote}},
		"preparation": {prepare: []string{"fetch", "${SITE}"}, want: []string{"pre_start_argv fetch https://mirror.example"}},
		"preparation script": {script: "fetch ${SITE} ${HOME}",
			want: []string{"pre_start_script fetch https://mirror.example ${HOME}"}},
		"environment": {env: map[string]string{"PACKAGE_INDEX": "${SITE}", "CUDA_VISIBLE_DEVICES": "${CARDS}"},
			want: []string{"download_source_env PACKAGE_INDEX=https://mirror.example"}},
		"environment, replaced and removed": {env: map[string]string{"PACKAGE_INDEX": "${SITE}", "HF_ENDPOINT": "${SITE}"},
			overrides: deploy.ContainerOverrides{Env: map[string]string{"PACKAGE_INDEX": "off"}, EnvUnset: []string{"HF_ENDPOINT"}}},
	} {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{"THREADS": "${COUNT}"}
			maps.Copy(env, tc.env)
			var pairs []string
			for key, value := range env {
				pairs = append(pairs, `"`+key+`":"`+value+`"`)
			}
			r := createOf(t, store.InferenceSpecRow{
				WeightSources: `[{"provider":"huggingface","repo_id":"someone/x"}]`, Args: jsonList(tc.args), Entrypoint: jsonList(tc.entrypoint),
				PreStartArgv: jsonList(tc.prepare), PreStartScript: tc.script, ManualCommand: tc.manual, Env: "{" + strings.Join(pairs, ",") + "}",
			}, "someone/x", tc.overrides, variables)
			risks, err := r.deploymentRisks()
			if err != nil {
				t.Fatal(err)
			}
			shown := highExposures(risks)
			slices.Sort(shown)
			if want := slices.Sorted(slices.Values(tc.want)); !slices.Equal(shown, want) {
				t.Errorf("a create shows %q, want %q", shown, want)
			}
			launches, err := r.judgedLaunches()
			if err != nil {
				t.Fatal(err)
			}
			created, err := launches[0].highRiskParts()
			if err != nil {
				t.Fatal(err)
			}
			snapshot := deploy.CatalogSelection{Engine: "vllm", WeightProvider: "huggingface", WeightRepoID: "someone/x",
				ExtraArgs: tc.args, Entrypoint: tc.entrypoint, PreStartArgv: tc.prepare, PreStartScript: tc.script, Env: env}
			edited := func(overrides deploy.ContainerOverrides) map[string]string {
				t.Helper()
				launch, err := judged(t, editedLaunch{Overrides: overrides}, snapshot).with(variables)
				if err != nil {
					t.Fatal(err)
				}
				parts, err := launch.highRiskParts()
				if err != nil {
					t.Fatal(err)
				}
				return parts
			}
			plain := edited(tc.overrides)
			if !maps.Equal(created, plain) {
				t.Errorf("a create judges %v, an edit %v", created, plain)
			}
			for key, value := range map[string]string{"THREADS": "2", "CUDA_VISIBLE_DEVICES": "1"} {
				replaced := tc.overrides
				replaced.Env = map[string]string{key: value}
				maps.Copy(replaced.Env, tc.overrides.Env)
				if err := refuseAddedRisks(edited(replaced), plain); err != nil {
					t.Errorf("taking back %s is refused: %v %v", key, err, refusedFields(err))
				}
			}
		})
	}
}

// What an override kept out of the launch is judged by what the resolver can
// answer: a number is harmless where no number is a risk, a text never is.
func TestEditJudgesTheVariablesOfTheResolver(t *testing.T) {
	const numbers = `return {"COUNT": gpu.count, "GPUWORKS_LIMIT": 0}`
	const texts = `return {"COUNT": gpu.count, "GPUWORKS_LIMIT": 0, "TOK": "qwen/tok"}`
	plain := deploy.CatalogSelection{Engine: "vllm", WeightProvider: "huggingface", WeightRepoID: "someone/x",
		ExtraArgs: []string{"--seed", "${COUNT}"},
		Env:       map[string]string{"THREADS": "${GPUWORKS_COUNT}", "LIMIT": "${GPUWORKS_LIMIT}", "CARDS": "${GPU_COUNT}"}}
	tokenizer := plain
	tokenizer.ExtraArgs, tokenizer.WeightRepoID = []string{"--tokenizer", "${TOK}"}, "qwen/x"
	switched := plain
	switched.Env = map[string]string{"VLLM_USE_MODELSCOPE": "${COUNT}"}
	scripted := plain
	scripted.PreStartScript = "export LD_LIBRARY_PATH=/opt/lib:${LD_LIBRARY_PATH} N=${COUNT}"
	limited := plain
	limited.Env = map[string]string{"VLLM_ENGINE_READY_TIMEOUT_S": "${COUNT}"}
	positional := plain
	positional.ExtraArgs = []string{"${TOK}"}
	eager := true
	switchedOn := editedLaunch{Quick: deploy.LaunchConfig{EnforceEager: &eager}}
	env := func(name, value string) editedLaunch {
		return editedLaunch{Overrides: deploy.ContainerOverrides{Env: map[string]string{name: value}}}
	}
	command := editedLaunch{Overrides: deploy.ContainerOverrides{CmdDisplay: "--seed 1"}}
	script := func(text string) editedLaunch {
		return editedLaunch{Overrides: deploy.ContainerOverrides{CommandMode: "manual", CmdDisplay: text}}
	}
	for name, tc := range map[string]struct {
		template      deploy.CatalogSelection
		body          string
		before, after editedLaunch
		want          string
	}{
		"number again":                      {plain, numbers, env("THREADS", "2"), editedLaunch{}, ""},
		"number again, prefixed name":       {plain, numbers, env("LIMIT", "2"), editedLaunch{}, ""},
		"command with a number again":       {plain, numbers, command, editedLaunch{}, "spec.manual_command"},
		"number that switches something on": {switched, numbers, editedLaunch{Overrides: deploy.ContainerOverrides{EnvUnset: []string{"VLLM_USE_MODELSCOPE"}}}, editedLaunch{}, "spec.env"},
		"text again":                        {plain, texts, env("THREADS", "2"), editedLaunch{}, "spec.env"},
		"text again, prefixed name":         {plain, texts, env("LIMIT", "2"), editedLaunch{}, "spec.env"},
		"count of the platform again":       {plain, texts, env("CARDS", "2"), editedLaunch{}, ""},
		"repository beside remote code":     {tokenizer, texts, editedLaunch{}, editedLaunch{Quick: deploy.LaunchConfig{TrustRemote: true}}, "spec.args"},
		"another edit beside a text":        {tokenizer, texts, editedLaunch{}, editedLaunch{Quick: deploy.LaunchConfig{MaxModelLen: 1024}}, ""},
		"another edit beside a script":      {scripted, texts, editedLaunch{}, env("OTHER", "1"), ""},
		"another edit beside a start limit": {limited, numbers, editedLaunch{}, env("OTHER", "1"), ""},
		"start limit beside a text":         {limited, texts, editedLaunch{}, env("OTHER", "1"), ""},
		"switch in front of a reference":    {positional, texts, editedLaunch{}, switchedOn, ""},
		"switch taken back":                 {positional, texts, switchedOn, editedLaunch{}, ""},
		"another option for a text":         {plain, texts, script(`["serve","--seed","${GPUWORKS_TOK}"]`), script(`["serve","--max-num-seqs","${GPUWORKS_TOK}"]`), "spec.args"},
		"script with a text":                {plain, texts, script("exec serve"), script("exec serve ${GPUWORKS_TOK}"), "spec.args"},
	} {
		t.Run(name, func(t *testing.T) {
			reading := readResolver("def resolve(gpu):\n    " + tc.body + "\n")
			parts := func(launch editedLaunch) map[string]string {
				t.Helper()
				launch.Image = testImage
				out, err := launch.highRisks(tc.template, nil, reading)
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			got := refusedFields(refuseAddedRisks(parts(tc.before), parts(tc.after)))
			if tc.want == "spec.manual_command" {
				// Taking back a command is no risk; stating it is.
				if got != "" {
					t.Errorf("taking it back is refused for %q", got)
				}
				got = refusedFields(refuseAddedRisks(parts(tc.after), parts(tc.before)))
			}
			if !strings.Contains(got, tc.want) || (got == "") != (tc.want == "") {
				t.Errorf("refused for %q, want %q", got, tc.want)
			}
		})
	}
}

// The scripts the platform puts in front of a template's preparation are not
// the template's.
func TestThePlatformsOwnPreparationIsNoRisk(t *testing.T) {
	const own = "echo own"
	for script, want := range map[string][]string{"": nil, own: {"pre_start_script " + own}} {
		row := store.InferenceSpecRow{Engine: "sglang", Args: `["--log-level","info"]`, PreStartScript: script, WeightSources: `[{"provider":"huggingface","repo_id":"qwen/x"}]`}
		r := createOf(t, row, "qwen/x", deploy.ContainerOverrides{}, nil)
		launch, err := deploy.ResolveLaunch(r.out.launches[0])
		if err != nil || launch.PreStartScript == script {
			t.Fatalf("the platform adds no preparation to this launch: %q %v", launch.PreStartScript, err)
		}
		risks, err := r.deploymentRisks()
		if err != nil {
			t.Fatal(err)
		}
		if got := highExposures(risks); !slices.Equal(got, want) {
			t.Errorf("%q: risks %q, want %q", script, got, want)
		}
	}
}
