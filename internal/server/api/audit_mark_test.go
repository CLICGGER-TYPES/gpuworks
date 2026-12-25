package api

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func unreported(st *store.Store) uint64 {
	c, _ := st.AuditCounters()
	return c.Unreported
}

// captureLog takes the process's log for the test.
func captureLog(t *testing.T) *strings.Builder {
	t.Helper()
	var out strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &out
}

// A write request answered with 2xx that reports nothing is logged and
// counted, and leaves no event. Every other request is left alone.
func TestASuccessWithoutAReportIsCounted(t *testing.T) {
	st, memory := auditedStore(t)
	reports := func(value string) http.HandlerFunc {
		return func(_ http.ResponseWriter, r *http.Request) {
			a := (&apiHandlers{}).audit(r)
			a.ActorKind, a.Action = store.AuditActorSession, "tests.write"
			if value == "event" {
				_ = st.CreatePriorityClass(a, &store.PriorityClass{Name: "reported", Value: 3})
				return
			}
			_ = st.SetDefaultPriorityClass(a, value)
		}
	}
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
	}
	gone, leave := context.WithCancel(t.Context())
	leave()
	for name, c := range map[string]struct {
		method  string
		ctx     context.Context
		handler http.HandlerFunc
		counted bool
	}{
		"200":                         {http.MethodPost, t.Context(), status(200), true},
		"204":                         {http.MethodDelete, t.Context(), status(204), true},
		"a body without a status":     {http.MethodPut, t.Context(), func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }, true},
		"no answer at all":            {http.MethodPut, t.Context(), func(http.ResponseWriter, *http.Request) {}, true},
		"200 after an early hint":     {http.MethodPost, t.Context(), func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(103); w.WriteHeader(200) }, true},
		"a client that left":          {http.MethodPost, gone, func(http.ResponseWriter, *http.Request) {}, false},
		"a refusal":                   {http.MethodPost, t.Context(), status(409), false},
		"a failure":                   {http.MethodPost, t.Context(), status(500), false},
		"a read":                      {http.MethodGet, t.Context(), status(200), false},
		"a write with an event":       {http.MethodPost, t.Context(), reports("event"), false},
		"a write that found it there": {http.MethodPost, t.Context(), reports("normal"), false},
	} {
		t.Run(name, func(t *testing.T) {
			log, before, events := captureLog(t), unreported(st), len(memory.Events())
			h := answerScope(auditMark(st, "*", "/tests/{id}", c.handler))
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(c.ctx, c.method, "/tests/1", nil))
			if got := unreported(st) - before; (got == 1) != c.counted || got > 1 {
				t.Errorf("counted %d times, want counted %v", got, c.counted)
			}
			if logged := strings.Contains(log.String(), `route="`+c.method+` /tests/{id}"`); logged != c.counted {
				t.Errorf("logged %v, want %v: %s", logged, c.counted, log)
			}
			if added := len(memory.Events()) - events; c.counted && added != 0 {
				t.Errorf("%d events were made up", added)
			}
		})
	}
}

// Every core route has a mark when the store keeps audit events: a route that
// records its writes is not counted, one that does not yet is. Without audit
// the handler is served as it is.
func TestCoreRoutesCarryAMark(t *testing.T) {
	st, _ := auditedStore(t)
	rig := newTokenRigOn(t, st)
	_ = captureLog(t)
	if rec := rig.do(rig.session, http.MethodPost, "/api/v1/priority-classes", `{"name":"gold","value":30}`); rec.Code != http.StatusCreated || unreported(st) != 0 {
		t.Fatalf("a recorded write = %d, %d unreported", rec.Code, unreported(st))
	}
	// Signing out records no event yet.
	if rec := rig.do(rig.session, http.MethodPost, "/api/v1/auth/logout", ""); rec.Code/100 != 2 || unreported(st) != 1 {
		t.Fatalf("a write that records nothing = %d, %d unreported, want 1", rec.Code, unreported(st))
	}

	plain, err := store.Open(memdb.DSN(t, "plain"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plain.Close() })
	var seen http.ResponseWriter
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { seen = w })
	for _, s := range []*store.Store{nil, plain} {
		rec := httptest.NewRecorder()
		auditMark(s, http.MethodPost, "/tests", h).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/tests", nil))
		if seen != http.ResponseWriter(rec) {
			t.Errorf("a store without audit events wraps the writer in %T", seen)
		}
	}
}

// Events reach the client while the handler runs, and a websocket is accepted,
// through the writer that notes the status. Neither a taken-over connection nor
// a protocol upgrade is a success without a report.
func TestStreamsAndWebSocketsWorkThroughTheMark(t *testing.T) {
	st, _ := auditedStore(t)
	_ = captureLog(t)
	release := make(chan struct{})
	served := make(chan struct{}, 2)
	mux := http.NewServeMux()
	mux.HandleFunc("/stream", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		<-release
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		kind, msg, err := conn.Read(r.Context())
		if err == nil {
			err = conn.Write(r.Context(), kind, msg)
		}
		if err != nil {
			t.Errorf("echo: %v", err)
		}
		_ = conn.Close(websocket.StatusNormalClosure, "")
	})
	mux.HandleFunc("/raw", func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		_ = conn.Close()
	})
	// The websocket handshake is a GET, so the writer is put around it here.
	h := answerScope(auditMark(st, http.MethodPost, "/tests", mux))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { served <- struct{}{} }()
		if r.URL.Path == "/ws" {
			answer := &statusWriter{ResponseWriter: w}
			mux.ServeHTTP(answer, r)
			if answer.succeeded() {
				t.Error("an upgrade counts as a 2xx answer")
			}
			return
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	post := func(path string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	line, err := bufio.NewReader(post("/stream").Body).ReadString('\n')
	if err != nil || line != "data: first\n" {
		t.Fatalf("the first event = %q, %v", line, err)
	}
	if unreported(st) != 0 {
		t.Error("counted before the handler ended")
	}
	close(release)
	<-served
	if unreported(st) != 1 {
		t.Errorf("a stream without a report was counted %d times", unreported(st))
	}

	conn, _, err := websocket.Dial(ctx, srv.URL+"/ws", &websocket.DialOptions{HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if _, msg, err := conn.Read(ctx); err != nil || string(msg) != "hello" {
		t.Fatalf("echo = %q, %v", msg, err)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")
	<-served

	_ = post("/raw")
	<-served
	if unreported(st) != 1 {
		t.Errorf("a connection the handler took over was counted: %d", unreported(st))
	}
}
