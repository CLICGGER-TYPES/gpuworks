package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"gpuworks.ai/gpuworks/internal/benchrun"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/pkg/bench/loadgen"
	fakehandler "gpuworks.ai/gpuworks/test/fake-engine/handler"
)

// engineRequest is a request the engine saw: its path and the model it named.
type engineRequest struct{ path, model string }

// vocabularyEngine is the fake engine as a vLLM instance answers, with a
// vocabulary of 4000 ids and serving under the engine's own model name:
// tokenize and detokenize at the root only, an id past the vocabulary
// decoding to nothing with 200 (vLLM refuses none, GWKS-1007), a model name
// that is not the engine's refused, and streamed chat completions under /v1.
// It keeps the path and model of each request.
func vocabularyEngine(mu *sync.Mutex, seen *[]engineRequest) http.Handler {
	engine := fakehandler.New(fakehandler.Options{Model: "/runtime/model", Vocabulary: 4000, ResponseText: "a b c", PromptTokens: 8, CompletionTokens: 3})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		*seen = append(*seen, engineRequest{r.URL.Path, body.Model})
		mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(raw))
		engine.ServeHTTP(w, r)
	})
}

// GWKS-866: a server-origin evaluation of a managed deployment's instance
// reaches it through the playground (base URL <loopback>/api/v1/playground)
// and, with the engine's tokenizer named, first asks the target for it. The
// evaluation here is the real one (benchrun.Execute) against the real
// playground handler, mounted where the management API mounts it, behind a
// signed-in caller; the sign-in itself is the management API's and is tested
// there. The tokenizer loads through the playground's tokenize routes and
// the measured requests run.
//
// go test ./internal/server/proxy -run '^TestServerOriginEvaluationLoadsTheEngineTokenizerThroughThePlayground$'
func TestServerOriginEvaluationLoadsTheEngineTokenizerThroughThePlayground(t *testing.T) {
	var mu sync.Mutex
	var seen []engineRequest
	p, _, _, depID, closeUpstream := newAccountingProxy(t, vocabularyEngine(&mu, &seen))
	defer closeUpstream()
	dep, err := storeOf(p.store).GetDeployment(depID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storeOf(p.store).SetModelInferenceConfig(dep.ModelID, `[{"type":"openai.chat"}]`, `["text"]`); err != nil {
		t.Fatal(err)
	}
	servedUnder(t, p, "/runtime/model")
	playground := p.PlaygroundHandler(nil)
	mux := http.NewServeMux()
	mux.Handle("/api/v1/playground/v1/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(auth.WithClaims(r.Context(), auth.Claims{UserID: 1, Username: "admin", Role: "admin"}))
		playground(w, r)
	}))
	server := httptest.NewServer(mux)
	defer server.Close()

	var reported sync.Mutex
	var statuses []proto.BenchmarkStatus
	benchrun.Execute(context.Background(), benchrun.Run{
		ID: 12, Model: "omni", TokenizerRef: benchrun.EngineTokenizerRef,
		Client: loadgen.Client{
			BaseURL: server.URL + "/api/v1/playground",
			Header:  http.Header{loadgen.BenchmarkRunHeader: []string{"12"}},
		},
		Dataset: json.RawMessage(`{"kind":"random"}`),
		Search:  json.RawMessage(`{"concurrency":1,"isl":[8],"osl":[3],"requests_per_point_multiplier":1}`),
	}, benchrun.Hooks{
		Report: func(st proto.BenchmarkStatus) { reported.Lock(); statuses = append(statuses, st); reported.Unlock() },
		Warn:   func(code string) { t.Errorf("warning %s", code) },
	})
	reported.Lock()
	defer reported.Unlock()
	if len(statuses) == 0 {
		t.Fatal("the evaluation reported nothing")
	}
	if last := statuses[len(statuses)-1]; last.State != "done" {
		t.Fatalf("the evaluation ended %s: %s", last.State, last.Message)
	}

	mu.Lock()
	defer mu.Unlock()
	counts := map[string]int{}
	for _, s := range seen {
		if s.model != "/runtime/model" {
			t.Errorf("%s reached the engine for model %q, want the engine's name", s.path, s.model)
		}
		counts[s.path]++
	}
	if counts["/tokenize"] != 1 || counts["/detokenize"] == 0 || counts["/v1/chat/completions"] == 0 || len(counts) != 3 {
		t.Fatalf("the engine saw %v", counts)
	}
}
