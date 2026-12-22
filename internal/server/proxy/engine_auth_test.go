package proxy

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/proxy/storeplane"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// keyedEngine answers like vLLM or SGLang started with --api-key: the OpenAI
// API only with "Authorization: Bearer <key>", 401 {"error":"Unauthorized"}
// otherwise. It records what each request carried.
type keyedEngine struct {
	key  string
	mu   sync.Mutex
	seen []string
}

func (e *keyedEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	e.seen = append(e.seen, r.Header.Get("Authorization"))
	e.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Authorization") != "Bearer "+e.key {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"Unauthorized"}`)
		return
	}
	_, _ = io.WriteString(w, `{"id":"chatcmpl-k","object":"chat.completion","model":"qwen","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)
}

// A replica whose engine demands its own key gets it on every way the gateway
// reaches it, and never the caller's platform key: the user typed --api-key
// in the deployment's extra arguments (the resolved launch names it), or in a
// manual command written before the server resolved the key (read from the
// command), or gave vLLM its VLLM_API_KEY.
func TestGatewaySendsTheEngineItsOwnAPIKey(t *testing.T) {
	cases := []struct {
		name, engine, desired string
	}{
		{"resolved launch", "vllm", `{"launch":{"entrypoint":["vllm","serve","/model"],"argv":["--served-model-name","qwen","--port","30000","--api-key","sk-engine"],"engine_api_key":"sk-engine","model_mount":"/model"}}`},
		{"manual script from before the field", "sglang", `{"launch":{"command_mode":"manual","entrypoint":["/bin/sh"],"argv":["-c","exec python -m sglang.launch_server --model-path /model --served-model-name qwen --port 30000 --api-key 'sk-engine'"],"model_mount":"/model"}}`},
		{"vllm environment", "vllm", `{"launch":{"entrypoint":["vllm","serve","/model"],"argv":["--served-model-name","qwen","--port","30000"],"env":{"VLLM_API_KEY":"sk-engine"},"model_mount":"/model"}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			engine := &keyedEngine{key: "sk-engine"}
			upstream := httptest.NewServer(engine)
			t.Cleanup(upstream.Close)
			st, err := store.Open(memdb.DSN(t, "proxy_engine_key_"+strings.ReplaceAll(t.Name(), "/", "_")), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/q", Revision: "main", Name: "q", Operations: `[{"type":"openai.chat","endpoint":"/v1/chat/completions"}]`})
			if err != nil {
				t.Fatal(err)
			}
			node, err := st.RegisterNode("node-k", store.HashToken("node"), "node-k")
			if err != nil {
				t.Fatal(err)
			}
			dep, err := createDeployment(st, &store.Deployment{ModelID: model.ID, NodeID: node.ID, ServedName: "qwen", Engine: c.engine, State: "active"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.CreateInstance(&store.Instance{UUID: "keyed-0", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning, APIPort: 30000, Ports: "[30000]", DesiredStateJSON: c.desired}); err != nil {
				t.Fatal(err)
			}
			platformKey, err := st.InTenant(store.DefaultTenantID).CreateAPIKey("engine-key", 0)
			if err != nil {
				t.Fatal(err)
			}
			p := New(storeplane.New(st), storeNetworks(st), dialTestHub{addr: strings.TrimPrefix(upstream.URL, "http://")}, slog.New(slog.NewTextHandler(io.Discard, nil)), 0)
			t.Cleanup(p.Close)
			if tgt, rejection, _ := p.selectDeploymentInstances(testPlaneDeployment(dep), "qwen", "", admission{}); rejection != nil || tgt.engineKey != "sk-engine" {
				t.Fatalf("uncached route = %+v %v, want the engine key", tgt, rejection)
			}
			for _, entry := range []struct {
				handler http.HandlerFunc
				path    string
				pin     string
			}{
				{p.Handler(), "/v1/chat/completions", ""},
				{p.PlaygroundHandler(nil), "/api/v1/playground/v1/chat/completions", "keyed-0"},
			} {
				req := httptest.NewRequest(http.MethodPost, entry.path, strings.NewReader(`{"model":"qwen","messages":[{"role":"user","content":"hello"}]}`))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+platformKey)
				if entry.pin != "" {
					req.Header.Set(instanceHeader, entry.pin)
				}
				rec := httptest.NewRecorder()
				entry.handler(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s: status %d: %s", entry.path, rec.Code, rec.Body.String())
				}
			}
			for _, seen := range engine.seen {
				if seen != "Bearer sk-engine" {
					t.Fatalf("engine saw Authorization %q, want its own key (all: %q)", seen, engine.seen)
				}
			}
		})
	}
}

// An engine started without a key is sent no Authorization at all: the
// caller's platform key never reaches it.
func TestEngineAuthTransportSendsNoKeyToAnEngineWithout(t *testing.T) {
	var seen []string
	base := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.Header.Get("Authorization"))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})
	transport := &engineAuthTransport{base: base}
	for _, tgt := range []target{{}, {engineKey: "sk-a"}} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:30000/v1/models", nil)
		req.Header.Set("Authorization", "Bearer platform")
		req = req.WithContext(context.WithValue(req.Context(), targetKey, tgt))
		resp, err := transport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if req.Header.Get("Authorization") != "Bearer platform" {
			t.Fatalf("the caller's request was modified: %q", req.Header.Get("Authorization"))
		}
	}
	if fmt.Sprint(seen) != fmt.Sprint([]string{"", "Bearer sk-a"}) {
		t.Fatalf("engine saw %q", seen)
	}
}
