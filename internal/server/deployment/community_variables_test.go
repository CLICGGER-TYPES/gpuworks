package deployment

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func resolverRow(t *testing.T, resolver string) string {
	t.Helper()
	raw, err := json.Marshal(placement.Contract{Language: "starlark", Resolver: resolver})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// assignments is a chain that hands a text from one variable to the next.
func assignments() string {
	out := "\n    a0 = gpu.names[0]"
	for i := range 300 {
		out += fmt.Sprintf("\n    a%d = a%d", i+1, i)
	}
	return out + "\n    return {\"EXTRA\": a300}"
}

// A create does not depend on the cards the preview chose. Where the resolver
// can answer with a text, every setting that refers to one of its variables is
// shown as written, with the planned value; where it answers with numbers
// only, what a number switches on is shown.
func TestCreateShowsTheRisksOfOtherPlacements(t *testing.T) {
	small := placement.GPU{Count: 1, MinMemoryGiB: 24, Names: []string{"--seed=2"}, Indexes: []int{0}, MemoriesGiB: []float64{24}}
	const open = "unresolved_variable ${EXTRA} -> --seed=1"
	extra := []string{"${EXTRA}"}
	for name, tc := range map[string]struct {
		body   string // of the resolver
		args   []string
		env    string
		script string
		want   []string
	}{
		"numbers": {`return accept(1024, {"SEED": gpu.count})`, []string{"--seed", "${SEED}"}, `{"THREADS":"${GPUWORKS_SEED}"}`, "", nil},
		"number that switches something on": {`return {"N": 0 if gpu.count < 2 else gpu.count}`, nil, `{"NVIDIA_IMEX_CHANNELS":"${N}"}`, "",
			[]string{"host_access_env NVIDIA_IMEX_CHANNELS=0", "host_access_env NVIDIA_IMEX_CHANNELS=1"}},
		"number that is a risk already": {`return {"N": gpu.count + 1, "M": 0}`, nil, `{"LD_A1":"${N}","LD_A2":"${M}"}`, "",
			[]string{"code_loading_env LD_A1=2", "code_loading_env LD_A2=0", "code_loading_env LD_A2=1"}},
		"number beside a variable of the shell": {`return {"N": 0 if gpu.count < 2 else gpu.count}`, nil, `{"NVIDIA_IMEX_CHANNELS":"${N}"}`,
			"export LD_LIBRARY_PATH=/opt/lib:${LD_LIBRARY_PATH} N=1",
			[]string{"host_access_env NVIDIA_IMEX_CHANNELS=0", "host_access_env NVIDIA_IMEX_CHANNELS=1", "pre_start_script export LD_LIBRARY_PATH=/opt/lib:${LD_LIBRARY_PATH} N=1"}},
		"text on every card": {`return accept(1024, {"EXTRA": "--seed=1" if gpu.count < 2 else "--disable-log-stats"})`, extra, "", "", []string{open}},
		"option and variable": {`return {"EXTRA": "7", "TOK": "x"}`, []string{"--seed", "${EXTRA}"}, `{"THREADS":"${GPUWORKS_EXTRA}","CARDS":"${GPU_COUNT}${TP_SIZE}"}`, "",
			[]string{"unresolved_variable --seed ${EXTRA} -> 7", "unresolved_variable THREADS=${GPUWORKS_EXTRA} -> 7"}},
		"count in place of the platform's": {`return {"TP_SIZE": 1 if gpu.count < 2 else "http://elsewhere.example"}`, nil, `{"THREADS":"${TP_SIZE}"}`, "",
			[]string{"unresolved_variable THREADS=${TP_SIZE} -> 1"}},
		"script": {`return {"EXTRA": "--seed=1"}`, nil, "", "run ${EXTRA} ${LD_LIBRARY_PATH}",
			[]string{"pre_start_script run --seed=1 ${LD_LIBRARY_PATH}", open}},

		"behind an index of a mixed value": {"\n    x = \"ab\"\n    if gpu.count > 1:\n        x = [{\"EXTRA\": \"--trust-remote-code\"}]\n    else:\n        return {\"EXTRA\": \"--seed=1\"}\n    return x[0]",
			extra, "", "", []string{open}},
		"reassigned False": {"\n    False = \"--seed=1\" if gpu.count < 2 else \"--trust-remote-code\"\n    return {\"EXTRA\": False}", extra, "", "", []string{open}},
		"prefixed name": {`return {"GPUWORKS_EXTRA": "--seed=1" if gpu.count < 2 else "--trust-remote-code"}`, []string{"${GPUWORKS_EXTRA}"}, "", "",
			[]string{"unresolved_variable ${GPUWORKS_EXTRA} -> --seed=1"}},
		"text beside a variable of the shell": {`return {"EXTRA": "--seed=1" if gpu.count < 2 else "--trust-remote-code"}`, extra, "", "run ${LD_LIBRARY_PATH}",
			[]string{"pre_start_script run ${LD_LIBRARY_PATH}", open}},
		"answer that leaves out a variable": {`return {"EXTRA": "--seed=1", "N": 1} if gpu.count < 2 else {"EXTRA": "--trust-remote-code"}`, extra, "", "run ${N}",
			[]string{"pre_start_script run 1", open, "unresolved_variable ${N} -> 1"}},
		"text that is empty on other cards": {`return {"N": 1 if gpu.count < 2 else ""}`, []string{"--trust${N}-remote-code"}, "", "",
			[]string{"unresolved_variable --trust${N}-remote-code -> --trust1-remote-code"}},
		"long chain of assignments": {assignments(), extra, "", "", []string{"unresolved_variable ${EXTRA} -> --seed=2"}},
		"text only from the names":  {`return {"EXTRA": gpu.names[0]}`, extra, "", "", []string{"unresolved_variable ${EXTRA} -> --seed=2"}},
	} {
		t.Run(name, func(t *testing.T) {
			resolver := "def resolve(gpu):\n    " + strings.TrimPrefix(tc.body, "\n    ") + "\n"
			planned, err := placement.Resolve(t.Context(), resolver, small)
			if err != nil {
				t.Fatal(err)
			}
			r := createOf(t, store.InferenceSpecRow{
				WeightSources: `[{"provider":"huggingface","repo_id":"someone/x"}]`,
				Args:          jsonList(tc.args), Env: tc.env, PreStartScript: tc.script, Placement: resolverRow(t, resolver),
			}, "someone/x", deploy.ContainerOverrides{}, placement.RuntimeVariables(planned, 1, 1, "/model"))
			risks, err := r.deploymentRisks()
			if err != nil {
				t.Fatal(err)
			}
			shown := highExposures(risks)
			slices.Sort(shown)
			if want := slices.Sorted(slices.Values(tc.want)); !slices.Equal(shown, want) {
				t.Errorf("shown %q, want %q", shown, want)
			}
		})
	}
}

// evaluated is the evaluation of a create of a template with this resolver,
// planned on one card and then changed by plan. The launch itself is valid.
func evaluated(t *testing.T, body string, spec store.InferenceSpecRow, overrides deploy.ContainerOverrides, plan func(*deploy.Params)) []string {
	t.Helper()
	resolver := "def resolve(gpu):\n    " + body + "\n"
	planned, err := placement.Resolve(t.Context(), resolver, placement.GPU{Count: 1, MinMemoryGiB: 24, Names: []string{"card"}, Indexes: []int{0}, MemoriesGiB: []float64{24}})
	if err != nil {
		t.Fatal(err)
	}
	spec.WeightSources, spec.Placement = `[{"provider":"huggingface","repo_id":"someone/x"}]`, resolverRow(t, resolver)
	r := createOf(t, spec, "someone/x", overrides, placement.RuntimeVariables(planned, 1, 1, "/model"))
	plan(&r.out.launches[0].Params)
	if _, err := deploy.ResolveLaunch(r.out.launches[0]); err != nil {
		t.Fatal("the planned launch is not valid: ", err)
	}
	risks, err := r.deploymentRisks()
	if err != nil {
		t.Fatal(err)
	}
	shown := highExposures(risks)
	slices.Sort(shown)
	return shown
}

// Some settings are only valid with a number the platform can read. A launch
// that starts is judged although its references, 1 or true would not start in
// their place, and such a setting is no risk with a resolver that answers with
// numbers only.
func TestSettingsThatNeedANumberAreJudged(t *testing.T) {
	const timeout = `{"VLLM_ENGINE_READY_TIMEOUT_S":"${LIMIT}"}`
	alone := func(*deploy.Params) {}
	nodes := func(p *deploy.Params) {
		p.NNodes, p.AssignedGPUs, p.TensorParallel, p.MasterAddr, p.MasterPort = 2, 4, 8, "10.0.0.1", 29500
	}
	asleep := func(p *deploy.Params) { p.Sleepable, p.Vendor = true, "ascend" }
	for name, tc := range map[string]struct {
		body string
		spec store.InferenceSpecRow
		plan func(*deploy.Params)
		want []string
	}{
		"start limit": {`return {"LIMIT": 7200 if gpu.count > 4 else 3600}`, store.InferenceSpecRow{Env: timeout}, alone, nil},
		"start limit beside a text": {`return {"LIMIT": 3600, "TOK": "x"}`, store.InferenceSpecRow{Env: timeout}, alone,
			[]string{"unresolved_variable VLLM_ENGINE_READY_TIMEOUT_S=${LIMIT} -> 3600"}},
		"degree over all nodes": {`return {"DISTRIBUTED_TP_SIZE": 8, "SEED": 1}`, store.InferenceSpecRow{Args: `["--seed","${SEED}"]`}, nodes, nil},
		"degree the template writes too": {`return {"DISTRIBUTED_TP_SIZE": 8, "SEED": 1}`, store.InferenceSpecRow{}, func(p *deploy.Params) {
			nodes(p)
			p.TemplateArgs = []string{"--tensor-parallel-size", "8", "--seed", "${SEED}"}
		}, nil},
		"part of a JSON option": {`return {"N": 2}`, store.InferenceSpecRow{Args: `["--additional-config","{\"a\":${N}}"]`}, asleep, nil},
	} {
		t.Run(name, func(t *testing.T) {
			if shown := evaluated(t, tc.body, tc.spec, deploy.ContainerOverrides{}, tc.plan); !slices.Equal(shown, tc.want) {
				t.Errorf("shown %q, want %q", shown, tc.want)
			}
		})
	}
}

// A command the deployment states is given the prefixed names only. It is
// listed once whatever numbers stand in it, and a bare name is not shown with
// a value it does not get.
func TestAStatedCommandIsShownAsItRuns(t *testing.T) {
	const script = "N=${GPUWORKS_N}; exec vllm serve /model --seed ${N}"
	for name, tc := range map[string]struct {
		body, entrypoint, command string
		want                      []string
	}{
		"script":                           {`return {"N": 2}`, "", script, []string{"manual_command N=2; exec vllm serve /model --seed ${N}"}},
		"script in place of an entrypoint": {`return {"N": 2}`, `["run","${N}"]`, script, []string{"manual_command N=2; exec vllm serve /model --seed ${N}"}},
		"arguments behind an entrypoint": {`return {"N": 2}`, `["run","${N}"]`, `["--seed","${GPUWORKS_N}"]`,
			[]string{"custom_entrypoint run 2", "manual_command run 2 --seed 2"}},
		"bare name of a text": {`return {"TOK": "qwen/tok"}`, "", "exec vllm serve /model --seed ${TOK} ${GPUWORKS_TOK}",
			[]string{"manual_command exec vllm serve /model --seed ${TOK} qwen/tok", "unresolved_variable ${GPUWORKS_TOK} -> qwen/tok", "unresolved_variable ${TOK}"}},
	} {
		t.Run(name, func(t *testing.T) {
			shown := evaluated(t, tc.body, store.InferenceSpecRow{Entrypoint: tc.entrypoint}, deploy.ContainerOverrides{CommandMode: "manual", CmdDisplay: tc.command}, func(*deploy.Params) {})
			if !slices.Equal(shown, tc.want) {
				t.Errorf("shown %q, want %q", shown, tc.want)
			}
		})
	}
}
