package proxy

import (
	"bufio"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/proxy/storeplane"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestPlaygroundSSEHeartbeatEmitsWhenIdleAndLeavesExternalV1Untouched(t *testing.T) {
	if playgroundSSEKeepalive != 2*time.Second {
		t.Fatalf("playgroundSSEKeepalive = %v, want 2s", playgroundSSEKeepalive)
	}
	old := playgroundSSEKeepalive
	playgroundSSEKeepalive = 25 * time.Millisecond
	defer func() { playgroundSSEKeepalive = old }()

	release := make(chan struct{})
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
	})
	upstreamServer := httptest.NewServer(upstream)
	t.Cleanup(upstreamServer.Close)
	st, err := store.Open(memdb.DSN(t, "proxy_playground_sse"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/omni", Revision: "main", Name: "omni"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetModelInferenceConfig(model.ID, `[{"type":"openai.chat"}]`, `["text"]`); err != nil {
		t.Fatal(err)
	}
	node, err := st.RegisterNode("node-omni", store.HashToken("node"), "node-omni")
	if err != nil {
		t.Fatal(err)
	}
	dep, err := createDeployment(st, &store.Deployment{ModelID: model.ID, NodeID: node.ID, ServedName: "omni", Engine: "vllm", State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	desired, _ := json.Marshal(proto.InstanceDesiredState{ResolvedLaunch: proto.ResolvedLaunch{APIContract: json.RawMessage(`{"operations":[{"type":"openai.chat","endpoint":"/v1/chat/completions","mode":"stream"}]}`)}})
	if _, err := st.CreateInstance(&store.Instance{
		UUID: "omni-instance", DeploymentID: dep.ID, NodeID: node.ID,
		State: proto.InstRunning, APIPort: 30000, Ports: "[30000]", DesiredStateJSON: string(desired),
	}); err != nil {
		t.Fatal(err)
	}
	apiKey, err := st.InTenant(store.DefaultTenantID).CreateAPIKey("proxy-test", 0)
	if err != nil {
		t.Fatal(err)
	}
	p := New(storeplane.New(st), storeNetworks(st), dialTestHub{addr: strings.TrimPrefix(upstreamServer.URL, "http://")}, slog.New(slog.NewTextHandler(io.Discard, nil)), 0)
	t.Cleanup(p.Close)

	t.Run("playground route emits SSE comment heartbeat while idle", func(t *testing.T) {
		srv := httptest.NewServer(p.PlaygroundHandler(nil))
		defer srv.Close()

		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/api/v1/playground/v1/chat/completions", strings.NewReader(`{"model":"omni","stream":true}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, body)
		}
		if got := resp.Header.Get("X-Accel-Buffering"); got != "no" {
			t.Fatalf("X-Accel-Buffering = %q, want no", got)
		}

		reader := bufio.NewReader(resp.Body)
		var sawData, sawPing bool
		deadline := time.Now().Add(2 * time.Second)
		for (!sawData || !sawPing) && time.Now().Before(deadline) {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatalf("read failed before seeing data and ping (data=%t ping=%t): %v", sawData, sawPing, err)
			}
			if strings.HasPrefix(line, "data: ") {
				sawData = true
			}
			if line == ": ping\n" {
				sawPing = true
			}
		}
		if !sawData || !sawPing {
			t.Fatalf("expected both data and : ping frames, got data=%t ping=%t", sawData, sawPing)
		}
		close(release)
		rest, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(rest), "data: [DONE]\n\n") {
			t.Fatalf("missing [DONE] after release: %q", string(rest))
		}
	})

	t.Run("external /v1 route does not inject heartbeats", func(t *testing.T) {
		release = make(chan struct{})
		srv := httptest.NewServer(p.Handler())
		defer srv.Close()

		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"omni","stream":true}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		time.AfterFunc(120*time.Millisecond, func() { close(release) })
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), ": ping") {
			t.Fatalf("external /v1 stream must not contain heartbeat comments, got %q", string(body))
		}
		want := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"
		if string(body) != want {
			t.Fatalf("external /v1 body = %q, want %q", string(body), want)
		}
	})
}

type threadSafeRecorder struct {
	mu      sync.Mutex
	header  http.Header
	code    int
	buf     strings.Builder
	flushes int
	closed  bool
	badPost bool
}

func (r *threadSafeRecorder) Header() http.Header {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.header == nil {
		r.header = make(http.Header)
	}
	return r.header
}

func (r *threadSafeRecorder) WriteHeader(code int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		r.badPost = true
		return
	}
	r.code = code
}

func (r *threadSafeRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		r.badPost = true
		return 0, io.ErrClosedPipe
	}
	return r.buf.Write(p)
}

func (r *threadSafeRecorder) Flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		r.badPost = true
		return
	}
	r.flushes++
}

func (r *threadSafeRecorder) snapshot() (string, int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String(), r.flushes, r.badPost
}

func (r *threadSafeRecorder) markHandlerReturned() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
}

func TestPlaygroundSSEHeartbeatRespectsFrameBoundaryAndStopsOnClose(t *testing.T) {
	rec := &threadSafeRecorder{}
	hbw := newPlaygroundSSEHeartbeatWriter(rec, t.Context(), 20*time.Millisecond)
	hbw.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	hbw.WriteHeader(http.StatusOK)

	// Idle before first byte emits a heartbeat cleanly.
	time.Sleep(55 * time.Millisecond)
	body, flushes, _ := rec.snapshot()
	if !strings.Contains(body, ": ping\n\n") || flushes == 0 {
		t.Fatalf("expected initial idle ping and flush, got body=%q flushes=%d", body, flushes)
	}

	// Mid-event partial write must not be split by a heartbeat comment.
	if _, err := hbw.Write([]byte("data: {\"partial\":")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(55 * time.Millisecond)
	if _, err := hbw.Write([]byte("true}\n\n")); err != nil {
		t.Fatal(err)
	}
	hbw.Flush()
	body, _, _ = rec.snapshot()
	if !strings.Contains(body, "data: {\"partial\":true}\n\n") {
		t.Fatalf("heartbeat split an in-progress SSE frame: %q", body)
	}

	// Idle after a complete SSE frame emits another heartbeat.
	before := len(body)
	time.Sleep(55 * time.Millisecond)
	body, _, _ = rec.snapshot()
	if !strings.Contains(body[before:], ": ping\n\n") {
		t.Fatalf("expected heartbeat after complete frame, got tail %q", body[before:])
	}

	// Close stops the goroutine completely before handler returns.
	hbw.Close()
	rec.markHandlerReturned()
	time.Sleep(55 * time.Millisecond)
	_, _, badPost := rec.snapshot()
	if badPost {
		t.Fatal("heartbeat wrote or flushed after Close()")
	}
}

func TestPlaygroundSSEHeartbeatIgnoresNonSSEResponses(t *testing.T) {
	rec := &threadSafeRecorder{}
	hbw := newPlaygroundSSEHeartbeatWriter(rec, t.Context(), 10*time.Millisecond)
	hbw.Header().Set("Content-Type", "application/json")
	hbw.WriteHeader(http.StatusOK)
	_, _ = hbw.Write([]byte(`{"ok":true}`))
	time.Sleep(40 * time.Millisecond)
	hbw.Close()
	body, _, _ := rec.snapshot()
	if body != `{"ok":true}` {
		t.Fatalf("non-SSE response modified: %q", body)
	}
}
