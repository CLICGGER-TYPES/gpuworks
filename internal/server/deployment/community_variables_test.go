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

// A create shows the high risks of every answer of the resolver, not only of
// the one for the cards the preview chose, and nothing twice.
func TestCreateShowsTheRisksOfOtherPlacements(t *testing.T) {
	const remote = "trust_remote_code huggingface:someone/x · --trust-remote-code"
	small := placement.GPU{Count: 1, MinMemoryGiB: 24, Names: []string{"NVIDIA A"}, Indexes: []int{0}, MemoriesGiB: []float64{24}}
	for name, tc := range map[string]struct {
		body string // of the resolver
		args []string
		env  string
		want []string
	}{
		"harmless on every card": {`return accept(1024, {"EXTRA": "--enable-prefix-caching" if gpu.count < 2 else "--disable-log-stats"})`,
			[]string{"${EXTRA}"}, "", nil},
		"remote code on larger cards": {`
    extra = "--enable-prefix-caching"
    if gpu.min_memory_gib > 40:
        extra = "--trust-remote-code"
    return accept(1024, {"EXTRA": extra})`, []string{"${EXTRA}"}, "", []string{remote}},
		"remote code by card index": {`return {"EXTRA": ["--enable-prefix-caching", "--trust-remote-code"][gpu.indexes[0] % 2]}`,
			[]string{"${EXTRA}"}, "", []string{remote}},
		"another repository": {`return {"TOK": "qwen/tok" if gpu.count < 2 else "someone/tok"}`,
			[]string{"--trust-remote-code", "--tokenizer", "${TOK}"}, "", []string{remote, "trust_remote_code --tokenizer someone/tok · --trust-remote-code"}},
		"two variables together": {`return {"A": "--trust" if gpu.count > 1 else "--seed", "B": "-remote-code" if gpu.count > 1 else "=1"}`,
			[]string{"${A}${B}"}, "", []string{remote}},
		"a count in place of the platform's": {`return {"TP_SIZE": 1 if gpu.count < 2 else "http://elsewhere.example"}`,
			nil, `{"THREADS":"${TP_SIZE}"}`, []string{"download_source_env THREADS=http://elsewhere.example"}},
		"the size of a number": {`return {"DEV": gpu.count}`, []string{"--device", "${DEV}"}, "", []string{"privileged_args"}},
		"a name of the cards":  {`return {"EXTRA": gpu.names[0]}`, []string{"--seed", "${EXTRA}"}, "", []string{"unresolved_variable ${EXTRA}"}},
		"a part of a text": {`return {"EXTRA": "--trust-remote-code"[0:gpu.count + 1]}`,
			[]string{"--seed", "${EXTRA}"}, "", []string{"unresolved_variable ${EXTRA}"}},
		"other answer does not start": {`return {"EXTRA": "--seed=1"} if gpu.count < 2 else {"OTHER": 1}`, []string{"${EXTRA}"}, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			resolver := "def resolve(gpu):\n    " + strings.TrimPrefix(tc.body, "\n    ") + "\n"
			planned, err := placement.Resolve(t.Context(), resolver, small)
			if err != nil {
				t.Fatal(err)
			}
			r := createOf(t, store.InferenceSpecRow{
				WeightSources: `[{"provider":"huggingface","repo_id":"someone/x"}]`,
				Args:          jsonList(tc.args), Env: tc.env, Placement: resolverRow(t, resolver),
			}, "someone/x", deploy.ContainerOverrides{}, placement.RuntimeVariables(planned, 1, 1, "/model"))
			risks, err := r.deploymentRisks()
			if err != nil {
				t.Fatal(err)
			}
			shown := highExposures(risks)
			for i, risk := range shown {
				if strings.HasPrefix(risk, "privileged_args ") {
					shown[i] = "privileged_args"
				}
			}
			slices.Sort(shown)
			if want := slices.Sorted(slices.Values(tc.want)); !slices.Equal(shown, want) {
				t.Errorf("shown %q, want %q", shown, want)
			}
		})
	}
}

// More combinations than are judged one by one count as not known; they are
// not left out.
func TestManyCombinationsAreNotKnown(t *testing.T) {
	var entries, template []string
	for i := range 8 {
		entries = append(entries, fmt.Sprintf(`"V%d": "a" if gpu.count < %d else "b"`, i, i+2))
		template = append(template, fmt.Sprintf("${V%d}", i))
	}
	resolver := "def resolve(gpu):\n    return {" + strings.Join(entries, ", ") + ", \"N\": gpu.count}\n"
	sets := resolverVariables(resolver, nil, append(template, "${N}"), nil)
	if len(sets) != 1 || len(sets[0]) != 1 || sets[0]["N"] != int64(1) {
		t.Fatalf("sets %v", sets)
	}

	source := "def resolve(gpu):\n"
	for i := range maxVariableSets + 1 {
		source += fmt.Sprintf("    if gpu.count == %d:\n        return {\"V\": \"v%d\"}\n", i, i)
	}
	for _, planned := range []map[string]any{nil, {"V": "v1"}} {
		if sets := resolverVariables(source, planned, []string{"${V}"}, nil); len(sets) != 1 || len(sets[0]) != 0 {
			t.Errorf("%d answers leave the sets %v", maxVariableSets+1, sets)
		}
	}
}
