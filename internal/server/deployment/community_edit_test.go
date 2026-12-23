package deployment

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Turning remote code on is a new risk when any weights it is loaded from are
// untrusted, the components' of the template included.
func TestEditedLaunchRisksCoverComponentWeights(t *testing.T) {
	for repo, want := range map[string][]string{"someone/encoder": {"spec.components"}, "qwen/encoder": nil} {
		snapshot := deploy.CatalogSelection{
			Engine: "vllm", WeightProvider: "huggingface", WeightRepoID: "qwen/main",
			Components: []deploy.ComponentBinding{{Name: "encoder", Role: "text_encoder", Provider: "huggingface", RepoID: repo}},
		}
		launch := editedLaunch{Image: "gpuworks/gpuworks-runner:test"}
		before, err := launch.highRisks(snapshot, nil)
		if err != nil {
			t.Fatal(err)
		}
		launch.Quick.TrustRemote = true
		after, err := launch.highRisks(snapshot, nil)
		if err != nil {
			t.Fatal(err)
		}
		var added []string
		for id, field := range after {
			if _, ok := before[id]; !ok {
				added = append(added, field)
			}
		}
		if len(before) != 0 || !slices.Equal(added, want) {
			t.Errorf("%s: before %v, added %v, want %v", repo, before, added, want)
		}
	}
}

func refusedFields(err error) string {
	var refusal *messages.ProductError
	if !errors.As(err, &refusal) {
		return ""
	}
	fields, _ := refusal.Params()["fields"].(string)
	return fields
}

// An edit is refused for a risky option it adds, not for other text beside
// one that was accepted.
func TestEditComparesTheRiskyOptions(t *testing.T) {
	type launch struct {
		extra, docker []string
		trust         bool
		overrides     deploy.ContainerOverrides
	}
	npu := []string{"--device", "npu"}
	hostIPC := []string{"--ipc=host"}
	mounts := func(rows ...deploy.ContainerMount) deploy.ContainerOverrides {
		return deploy.ContainerOverrides{ExtraMounts: rows}
	}
	for name, tc := range map[string]struct {
		engine        string
		template      []string
		before, after launch
		want          string // the fields refused
	}{
		"argument beside the template's option": {"sglang", npu, launch{}, launch{extra: []string{"--max-running-requests", "8"}}, ""},
		"argument removed":                      {"sglang", npu, launch{extra: []string{"--max-running-requests", "8"}}, launch{}, ""},
		"remote code turned off":                {"sglang", npu, launch{trust: true}, launch{}, ""},
		"another value of the option":           {"sglang", npu, launch{}, launch{extra: []string{"--device", "cpu"}}, "spec.args"},
		"the same option, joined":               {"sglang", npu, launch{}, launch{extra: []string{"--device=npu"}}, ""},
		"container argument beside one":         {"vllm", nil, launch{docker: hostIPC}, launch{docker: []string{"--ipc=host", "--label", "team=a"}}, ""},
		"container argument after a switch":     {"vllm", nil, launch{docker: []string{"--privileged"}}, launch{docker: []string{"--privileged", "--label", "team=a"}}, ""},
		"container argument in one row":         {"vllm", nil, launch{docker: []string{"--device /dev/a"}}, launch{docker: []string{"--device /dev/a", "--device /dev/b"}}, "spec.docker_args"},
		"privileged container":                  {"vllm", nil, launch{docker: hostIPC}, launch{docker: []string{"--ipc=host", "--privileged"}}, "spec.docker_args"},
		"container socket beside one":           {"vllm", nil, launch{docker: hostIPC}, launch{docker: []string{"--ipc=host", "--use-api-socket"}}, "spec.docker_args"},
		"limit beside a new one":                {"vllm", nil, launch{docker: []string{"--ulimit", "nofile=1"}}, launch{docker: []string{"--ulimit", "nofile=1", "--privileged"}}, "spec.docker_args"},
		"limit kept without the other":          {"vllm", nil, launch{docker: []string{"--user=1000", "--ulimit", "nofile=1"}}, launch{docker: []string{"--ulimit", "nofile=1"}}, ""},
		"limit changed":                         {"vllm", nil, launch{docker: []string{"--ulimit", "nofile=1"}}, launch{docker: []string{"--ulimit", "nofile=2"}}, "spec.docker_args"},
		"value with a space":                    {"vllm", nil, launch{docker: []string{"--device", "/dev/a b"}}, launch{docker: []string{"--device", "/dev/a c"}}, "spec.docker_args"},
		"attached short option":                 {"vllm", nil, launch{docker: []string{"-u0"}}, launch{docker: []string{"-u0", "--label", "team=a"}}, ""},
		"callable size":                         {"callable", []string{"serve.py", "--mode", "a"}, launch{}, launch{extra: []string{"--batch", "8"}}, ""},
		"callable option removed":               {"callable", []string{"serve.py"}, launch{extra: []string{"--mode", "a"}}, launch{}, ""},
		"callable module":                       {"callable", []string{"serve.py"}, launch{}, launch{extra: []string{"--module", "x"}}, "spec.args"},
		"callable program":                      {"callable", []string{"serve.py"}, launch{}, launch{extra: []string{"other.py"}}, "spec.args"},
		"complete command of the image": {"vllm", nil, launch{},
			launch{overrides: deploy.ContainerOverrides{CommandMode: "image-entry", CmdDisplay: `["python3","-c","pass"]`}}, "spec.manual_command"},
		"positional model": {"vllm", nil, launch{},
			launch{overrides: deploy.ContainerOverrides{CmdDisplay: "someone/x --trust-remote-code"}}, "spec.args"},
		"host directory": {"vllm", nil, launch{}, launch{overrides: mounts(deploy.ContainerMount{HostPath: "/srv/a", ContainerPath: "/x"})}, "container_overrides.extra_mounts"},
		"volume":         {"vllm", nil, launch{}, launch{overrides: mounts(deploy.ContainerMount{Volume: "patches", ContainerPath: "/x"})}, "container_overrides.extra_mounts"},
		"second mount": {"vllm", nil, launch{overrides: mounts(deploy.ContainerMount{HostPath: "/srv/a", ContainerPath: "/x"})},
			launch{overrides: mounts(deploy.ContainerMount{HostPath: "/srv/a", ContainerPath: "/x"}, deploy.ContainerMount{HostPath: "/srv/b", ContainerPath: "/y"})}, "container_overrides.extra_mounts"},
		"mount made writable": {"vllm", nil, launch{overrides: mounts(deploy.ContainerMount{HostPath: "/srv/a", ContainerPath: "/x", ReadOnly: true})},
			launch{overrides: mounts(deploy.ContainerMount{HostPath: "/srv/a", ContainerPath: "/x"})}, "container_overrides.extra_mounts"},
		"mount made read-only": {"vllm", nil, launch{overrides: mounts(deploy.ContainerMount{HostPath: "/srv/a", ContainerPath: "/x"})},
			launch{overrides: mounts(deploy.ContainerMount{HostPath: "/srv/a", ContainerPath: "/x", ReadOnly: true})}, ""},
		"environment set again": {"vllm", nil, launch{overrides: deploy.ContainerOverrides{EnvUnset: []string{"HF_ENDPOINT"}}}, launch{}, "spec.env"},
	} {
		snapshot := deploy.CatalogSelection{Engine: tc.engine, ExtraArgs: tc.template, WeightProvider: "huggingface", WeightRepoID: "qwen/main",
			Env: map[string]string{"HF_ENDPOINT": "https://mirror.example"}}
		risks := func(l launch) map[string]string {
			t.Helper()
			l.overrides.DockerArgs = l.docker
			out, err := editedLaunch{Image: "gpuworks/gpuworks-runner:test", ExtraArgs: l.extra, Quick: deploy.LaunchConfig{TrustRemote: l.trust}, Overrides: l.overrides}.highRisks(snapshot, nil)
			if err != nil {
				t.Fatal(name, err)
			}
			return out
		}
		err := refuseAddedRisks(risks(tc.before), risks(tc.after))
		if (err != nil) != (tc.want != "") || err != nil && !strings.Contains(refusedFields(err), tc.want) {
			t.Errorf("%s: %v, want fields %q", name, err, tc.want)
		}
	}
}

// SGLang's whole command is its entrypoint. The arguments in it are judged
// like any other engine's.
func TestCreateJudgesArgumentsInTheEngineCommand(t *testing.T) {
	model := store.InferenceModel{ModelID: "qwen/x", Specs: []store.InferenceSpecRow{{
		Name: "npu", Engine: "sglang", Quantization: "bf16", Image: "gpuworks/gpuworks-runner:test", GPUs: `{"vendor":"ascend"}`,
		WeightSources: `[{"provider":"huggingface","repo_id":"qwen/x"}]`, Args: `["--device","npu"]`, Env: `{}`, PreStartArgv: `[]`,
	}}}
	r := &evaluateState{s: &Service{target: &store.DeploymentTemplate{Model: model}}}
	r.selection.Weight = ic.WeightSource{Provider: "huggingface", RepoID: "qwen/x"}
	r.resp.RankCommands = []dto.EvaluateRankCommand{{Image: "gpuworks/gpuworks-runner:test",
		Entrypoint: []string{"python", "-m", "sglang.launch_server", "--model-path", "/model", "--device", "npu"}}}
	risks, err := r.deploymentRisks()
	if err != nil {
		t.Fatal(err)
	}
	var high []string
	for _, risk := range risks {
		if risk.Level == "high" {
			high = append(high, risk.Code+" "+risk.Value)
		}
	}
	if !slices.Equal(high, []string{"privileged_args --model-path /model --device npu"}) {
		t.Fatalf("risks %q", high)
	}
}

// A parameter that puts a risk on the engine's command line is the same risk
// to an edit as to a create, whichever parameter it is.
func TestEditAndCreateJudgeTheSameParameters(t *testing.T) {
	const value = `{"trust_remote_code":true,"model":"someone/x"}`
	config := reflect.TypeFor[deploy.LaunchConfig]()
	for _, name := range []string{"vllm", "sglang"} {
		engine, err := deploy.SelectEngine(name)
		if err != nil {
			t.Fatal(err)
		}
		model := store.InferenceModel{ModelID: "someone/x", Specs: []store.InferenceSpecRow{{
			Name: "a", Engine: name, Quantization: "bf16", Image: "gpuworks/gpuworks-runner:test", GPUs: `{"vendor":"nvidia"}`,
			WeightSources: `[{"provider":"huggingface","repo_id":"someone/x"}]`, Args: `[]`, Env: `{}`, PreStartArgv: `[]`,
		}}}
		snapshot := deploy.CatalogSelection{Engine: name, WeightProvider: "huggingface", WeightRepoID: "someone/x"}
		var risky []string
		for i := range config.NumField() {
			field := config.Field(i)
			var quick deploy.LaunchConfig
			switch target := reflect.ValueOf(&quick).Elem().Field(i); field.Type.Kind() {
			case reflect.String:
				target.SetString(value)
			case reflect.Bool:
				target.SetBool(true)
			default:
				continue
			}
			launch := engine.Build(deploy.Params{ModelPath: "/model", ServedName: "m", APIPort: 8000, AssignedGPUs: 1, TensorParallel: 1, Quick: quick})
			r := &evaluateState{s: &Service{target: &store.DeploymentTemplate{Model: model}}}
			r.selection.Weight = ic.WeightSource{Provider: "huggingface", RepoID: "someone/x"}
			r.resp.RankCommands = []dto.EvaluateRankCommand{{Image: "gpuworks/gpuworks-runner:test", Entrypoint: launch.Entrypoint, Argv: launch.Argv}}
			risks, err := r.deploymentRisks()
			if err != nil {
				t.Fatal(field.Name, err)
			}
			created := map[string]bool{}
			for _, risk := range risks {
				if risk.Level == "high" {
					created[risk.Code+"|"+risk.Field] = true
				}
			}
			parts, err := editedLaunch{Image: "gpuworks/gpuworks-runner:test", Quick: quick}.highRisks(snapshot, nil)
			if err != nil {
				t.Fatal(field.Name, err)
			}
			edited := map[string]bool{}
			for part, path := range parts {
				code, _, _ := strings.Cut(part, "|")
				edited[code+"|"+path] = true
			}
			if !reflect.DeepEqual(created, edited) {
				t.Errorf("%s %s: create asks for %v, edit for %v", name, field.Name, created, edited)
			}
			if len(created) > 0 {
				risky = append(risky, field.Name)
			}
		}
		want := []string{"TrustRemote"}
		if name == "vllm" {
			want = append(want, "MMProcessorKwargs", "RopeScaling", "MediaIOKwargs", "LimitMMPerPrompt")
		}
		for _, field := range want {
			if !slices.Contains(risky, field) {
				t.Errorf("%s %s is no risk to a create: %v", name, field, risky)
			}
		}
	}
}
