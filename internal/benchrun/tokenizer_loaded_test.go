package benchrun

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/pkg/bench/loadgen"
	"gpuworks.ai/gpuworks/pkg/bench/metrics"
	"gpuworks.ai/gpuworks/pkg/bench/tokenizer"
	fakehandler "gpuworks.ai/gpuworks/test/fake-engine/handler"
)

// A point's evidence keeps the tokenizer the run was configured with apart
// from the one that was loaded (docs/dev/benchmark-reporting-standard.md:
// planned and observed are not mixed). An engine reference with a fallback
// reads the same in the plan whether the target's tokenizer or the fallback
// counted the tokens, so the evidence says which one did, and a run that
// fell back carries a warning. The target is the fake engine as vLLM serves
// it directly: tokenize and detokenize at the root only.
func TestPointEvidenceSaysWhichTokenizerWasLoaded(t *testing.T) {
	fallback := testTokenizerRef(t)
	for _, tc := range []struct {
		name       string
		ref        string
		tokenize   bool // the target serves tokenize and detokenize
		dataset    string
		wantLoaded string
		wantWarn   bool
	}{
		{"the target's tokenizer", tokenizer.EngineRef + fallback, true, `{"kind":"random","seed":42}`, metrics.TokenizerLoadedEngine, false},
		{"the fallback, the target serving no tokenize", tokenizer.EngineRef + fallback, false, `{"kind":"random","seed":42}`, fallback, true},
		{"the target's tokenizer, no fallback named", tokenizer.EngineRef, true, `{"kind":"random","seed":42}`, metrics.TokenizerLoadedEngine, false},
		{"a plain reference", fallback, true, `{"kind":"random","seed":42}`, fallback, false},
		{"no tokenizer, character estimates", "", true, `{"kind":"imported","samples":[{"messages":[{"role":"user","content":"hello"}]}]}`, metrics.TokenizerLoadedNone, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := fakehandler.New(fakehandler.Options{Model: "m", Vocabulary: 4000, PromptTokens: 4, CompletionTokens: 2})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/tokenize", "/detokenize":
					if !tc.tokenize {
						http.Error(w, `{"detail":"Not Found"}`, http.StatusNotFound)
						return
					}
				case "/v1/tokenize", "/v1/detokenize":
					// vLLM reached directly has neither under /v1.
					http.Error(w, `{"detail":"Not Found"}`, http.StatusNotFound)
					return
				}
				engine.ServeHTTP(w, r)
			}))
			defer server.Close()
			var warnings []string
			var statuses []proto.BenchmarkStatus
			Execute(context.Background(), Run{
				ID: 7, Model: "m", TokenizerRef: tc.ref, Client: loadgen.Client{BaseURL: server.URL},
				Dataset: json.RawMessage(tc.dataset),
				Search:  json.RawMessage(`{"concurrency":[1],"isl":[8],"osl":[2],"requests_per_point_multiplier":2}`),
			}, Hooks{
				Warn:   func(code string) { warnings = append(warnings, code) },
				Report: func(st proto.BenchmarkStatus) { statuses = append(statuses, st) },
			})
			if last := statuses[len(statuses)-1]; last.State != "done" {
				t.Fatalf("the run ended %s: %s", last.State, last.Message)
			}
			var evidence *metrics.PointEvidence
			for _, status := range statuses {
				if len(status.Point) == 0 {
					continue
				}
				var point proto.BenchmarkPointResult
				if err := json.Unmarshal(status.Point, &point); err != nil {
					t.Fatal(err)
				}
				var tail LongTailDoc
				if err := json.Unmarshal(point.LongTail, &tail); err != nil {
					t.Fatal(err)
				}
				evidence = tail.Evidence
			}
			if evidence == nil {
				t.Fatal("the point has no evidence")
			}
			if got := evidence.Execution.TokenizerSource; got != tc.ref {
				t.Errorf("configured tokenizer = %q, want the run's reference %q", got, tc.ref)
			}
			if got := evidence.Execution.TokenizerLoaded; got != tc.wantLoaded {
				t.Errorf("loaded tokenizer = %q, want %q", got, tc.wantLoaded)
			}
			if got := slices.Contains(warnings, proto.BenchmarkWarningTokenizerEngineFallback); got != tc.wantWarn {
				t.Errorf("fallback warning = %v (warnings %v), want %v", got, warnings, tc.wantWarn)
			}
			if n := len(warnings) - len(slices.Compact(slices.Sorted(slices.Values(warnings)))); n != 0 {
				t.Errorf("a warning was raised more than once: %v", warnings)
			}
		})
	}
}

// An engine reference whose target cannot be asked and that names no
// fallback stops the run before any inference, as before: nothing is loaded,
// so no fallback is claimed.
func TestEngineTokenizerWithoutFallbackClaimsNoFallback(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	var warnings []string
	e := &execution{run: Run{ID: 5, Model: "m", TokenizerRef: tokenizer.EngineRef, Client: loadgen.Client{BaseURL: server.URL}}, hooks: Hooks{Warn: func(code string) { warnings = append(warnings, code) }}}
	e.dc.Kind = "random"
	if err := e.loadTokenizer(context.Background()); err == nil {
		t.Fatal("the run loaded a tokenizer from a target that serves none")
	}
	if !slices.Equal(warnings, []string{proto.BenchmarkWarningTokenizerLoad}) || e.tokLoaded != "" {
		t.Fatalf("warnings %v, loaded %q; want only the load failure and nothing loaded", warnings, e.tokLoaded)
	}
}
