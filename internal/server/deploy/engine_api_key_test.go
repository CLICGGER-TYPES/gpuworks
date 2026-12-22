package deploy

import (
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The key a launch tells its engine to demand is read from the command the
// engine runs - the user's --api-key in any mode, a manual script's own
// words, vLLM's environment - and resolved into the launch for the agent. A
// key the shell would expand is unknown and warned about; an engine the
// platform does not speak for demands nothing it knows of.
func TestResolveLaunchCarriesTheEngineAPIKey(t *testing.T) {
	for _, tc := range []struct {
		name      string
		engine    string
		extraArgs []string
		env       map[string]string
		overrides ContainerOverrides
		want      string
		warn      bool
	}{
		{name: "vllm extra arguments", engine: EngineVLLM, extraArgs: []string{"--api-key", "sk-a"}, want: "sk-a"},
		{name: "vllm several keys take the first", engine: EngineVLLM, extraArgs: []string{"--api-key", "sk-a", "sk-b"}, want: "sk-a"},
		{name: "sglang equals form", engine: EngineSGLang, extraArgs: []string{"--api-key=sk-s"}, want: "sk-s"},
		{name: "vllm environment", engine: EngineVLLM, env: map[string]string{"VLLM_API_KEY": "sk-env"}, want: "sk-env"},
		{name: "sglang has no environment key", engine: EngineSGLang, env: map[string]string{"VLLM_API_KEY": "sk-env"}},
		{name: "manual script", engine: EngineSGLang, overrides: ContainerOverrides{CommandMode: string(CommandManual),
			CmdDisplay: "exec python -m sglang.launch_server --model-path /model --port ${GPUWORKS_API_PORT} --api-key 'sk-m'"}, want: "sk-m"},
		{name: "shell variable", engine: EngineVLLM, overrides: ContainerOverrides{CommandMode: string(CommandManual),
			CmdDisplay: "exec vllm serve /model --port ${GPUWORKS_API_PORT} --api-key $KEY"}, warn: true},
		{name: "no key", engine: EngineVLLM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, err := SelectEngine(tc.engine)
			if err != nil {
				t.Fatal(err)
			}
			p := Params{ModelPath: "/model", APIPort: 30000, TensorParallel: 1, AssignedGPUs: 1, ExtraArgs: tc.extraArgs, TemplateEnv: tc.env}
			launch, warnings, err := ResolveLaunchWithWarnings(ResolveLaunchInput{Engine: engine, Params: p, ContainerOverrides: tc.overrides})
			if err != nil {
				t.Fatal(err)
			}
			if launch.EngineAPIKey != tc.want || EngineAPIKey(tc.engine, launch) != tc.want {
				t.Fatalf("engine key = %q (read again %q), want %q", launch.EngineAPIKey, EngineAPIKey(tc.engine, launch), tc.want)
			}
			warned := slices.ContainsFunc(warnings, func(w messages.Warning) bool { return w.Code == messages.WarningEngineAPIKeyUnresolved })
			if warned != tc.warn {
				t.Fatalf("unresolved warning = %t, want %t (%+v)", warned, tc.warn, warnings)
			}
		})
	}
}

// The single-node manual draft is the previewed launch with the platform's
// placeholder port written as the API port variable; a port the request
// states itself, and every other word, stays as written, quoted as the shell
// reads it back.
func TestSingleLaunchScript(t *testing.T) {
	got := SingleLaunchScript(map[string]string{"B": "two words", "A": "1"}, "", []string{"echo", "prepare it"},
		[]string{"vllm", "serve", "/model", "--port", "30000", "--served-model-name", "q", "--x=30000"}, 30000)
	want := "set -eu\nexport A=1\nexport B='two words'\necho 'prepare it'\nexec vllm serve /model --port ${GPUWORKS_API_PORT} --served-model-name q --x=30000"
	if got != want {
		t.Fatalf("script =\n%s\nwant\n%s", got, want)
	}
	if got := SingleLaunchScript(nil, "prepare.sh", nil, []string{"vllm", "serve", "--port=8000"}, 30000); got != "set -eu\nprepare.sh\nexec vllm serve --port=8000" {
		t.Fatalf("requested port script = %q", got)
	}
	if got := SingleLaunchScript(nil, "", nil, []string{"sglang", "--port=30000", "--name", "it's"}, 30000); got != `set -eu`+"\n"+`exec sglang --port=${GPUWORKS_API_PORT} --name 'it'"'"'s'` {
		t.Fatalf("equals form script = %q", got)
	}
	// A request stating the placeholder's own number keeps it.
	if got := SingleLaunchScript(nil, "", nil, []string{"vllm", "serve", "--port", "30000"}, 0); got != "set -eu\nexec vllm serve --port 30000" {
		t.Fatalf("stated placeholder port script = %q", got)
	}
}
