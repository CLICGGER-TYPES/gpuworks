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
		"number that switches something on": {`return {"N": "" if gpu.count < 2 else gpu.count}`, nil, `{"NVIDIA_IMEX_CHANNELS":"${N}"}`, "",
			[]string{"host_access_env NVIDIA_IMEX_CHANNELS=1"}},
		"number that is a risk already": {`return {"N": gpu.count + 1, "M": 0}`, nil, `{"LD_A1":"${N}","LD_A2":"${M}"}`, "",
			[]string{"code_loading_env LD_A1=2", "code_loading_env LD_A2=0", "code_loading_env LD_A2=1"}},
		"number beside a variable of the shell": {`return {"N": "" if gpu.count < 2 else gpu.count}`, nil, `{"NVIDIA_IMEX_CHANNELS":"${N}"}`,
			"export LD_LIBRARY_PATH=/opt/lib:${LD_LIBRARY_PATH} N=1",
			[]string{"host_access_env NVIDIA_IMEX_CHANNELS=1", "pre_start_script export LD_LIBRARY_PATH=/opt/lib:${LD_LIBRARY_PATH} N=1"}},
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
