//go:build linux && dqlite

package app

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A business generation's request set answers as a closed member: a
// request after the drain gets 503 with generation_changed, Retry-After and
// the refusal counted in the member's record. The agent's session and an
// upgraded connection are sessions: they do not hold the drain open.
func TestAGenerationsRequestSetAnswersAsAClosedMember(t *testing.T) {
	refusals := newBusinessRefusals()
	q := newGenerationRequests(refusals)
	q.Drain(time.Hour)
	reached := false
	rec := httptest.NewRecorder()
	q.Serve(rec, httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil),
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	if reached {
		t.Fatal("a request after the drain reached the generation")
	}
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(businessRefusalHeader) != refusalGenerationChanged || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("status %d code %q Retry-After %q, want the coded 503", rec.Code, rec.Header().Get(businessRefusalHeader), rec.Header().Get("Retry-After"))
	}
	if got := refusals.snapshot()[refusalGenerationChanged]; got != 1 {
		t.Fatalf("%s counted %d times, want once", refusalGenerationChanged, got)
	}

	// Through the set: a session the generation admitted does not hold
	// its drain open.
	sessions := newGenerationRequests(refusals)
	entered := make(chan struct{})
	go sessions.Serve(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, agentConnectPath, nil),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			<-r.Context().Done()
		}))
	<-entered
	sessions.Drain(time.Hour)
	select {
	case <-sessions.Idle():
	case <-time.After(5 * time.Second):
		t.Fatal("an agent session held the generation's drain open")
	}

	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodGet, agentConnectPath, nil),
		func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/api/v1/terminal", nil)
			r.Header.Set("Upgrade", "websocket")
			return r
		}(),
	} {
		if !sessionRequest(r) {
			t.Fatalf("%s (Upgrade %q) is not a session", r.URL.Path, r.Header.Get("Upgrade"))
		}
	}
	if sessionRequest(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)) {
		t.Fatal("an inference request is a session, so it would not hold the drain open")
	}
}

// withinGeneration ends a request admitted by one business generation as
// soon as that generation's context ends, with no drain. A cut request that
// wrote nothing gets the closed member's answer.
func withinGeneration(generation context.Context, next http.Handler) http.Handler {
	q := newGenerationRequests(nil)
	context.AfterFunc(generation, func() { q.Drain(0) })
	return q.Handler(next)
}

func assertDrainOutcomeUnknown(t *testing.T, name string, rec *httptest.ResponseRecorder, refusals *businessRefusals) {
	t.Helper()
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("%s: status %d (%s), want 500", name, rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Retry-After"); got != "" {
		t.Fatalf("%s: Retry-After = %q, want absent", name, got)
	}
	if got := rec.Header().Get(businessRefusalHeader); got != "" {
		t.Fatalf("%s: %s = %q, want absent", name, businessRefusalHeader, got)
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("%s: decode body %q: %v", name, rec.Body.String(), err)
	}
	if payload["code"] != messages.ErrorClusterWriteOutcomeUnknown {
		t.Fatalf("%s: code = %v, want %s", name, payload["code"], messages.ErrorClusterWriteOutcomeUnknown)
	}
	if _, hasRetry := payload["retry"]; hasRetry {
		t.Fatalf("%s: unexpected retry field in %s", name, rec.Body.String())
	}
	params, _ := payload["params"].(map[string]any)
	if params["refused_code"] != messages.ErrorClusterMemberNotReady {
		t.Fatalf("%s: params.refused_code = %v, want %s", name, params["refused_code"], messages.ErrorClusterMemberNotReady)
	}
	if refusals != nil && refusals.snapshot()[refusalGenerationChanged] != 0 {
		t.Fatalf("%s: outcome unknown was counted as a refusal: %v", name, refusals.snapshot())
	}
}

// GWKS-1153: cutting an admitted request at the drain bound answers a
// retryable 503 CLUSTER_MEMBER_NOT_READY only when nothing may have mutated;
// once a DB write, mutating node RPC, mutating outbound call or unledgered
// write handler has started, cutting it answers non-retryable 500
// CLUSTER_WRITE_OUTCOME_UNKNOWN with no Retry-After and no refusal header.
func TestGenerationDrainCutDistinguishesPreWriteAndPostWrite(t *testing.T) {
	t.Run("pre-write cut answers retryable 503 generation_changed", func(t *testing.T) {
		refusals := newBusinessRefusals()
		q := newGenerationRequests(refusals)
		rec := httptest.NewRecorder()
		q.Serve(rec, httptest.NewRequest(http.MethodPost, "/api/v1/benchmarks", nil), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q.Cut()
			<-r.Context().Done()
		}))
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(businessRefusalHeader) != refusalGenerationChanged || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("pre-write cut: status=%d refusal=%q retry-after=%q body=%s",
				rec.Code, rec.Header().Get(businessRefusalHeader), rec.Header().Get("Retry-After"), rec.Body.String())
		}
		if got := refusals.snapshot()[refusalGenerationChanged]; got != 1 {
			t.Fatalf("refusal count = %d, want 1", got)
		}
	})

	for _, tc := range []struct {
		name string
		work func(ctx context.Context)
	}{
		{"CommitSend", func(ctx context.Context) { rpccontext.Mark(ctx, rpccontext.CommitSend) }},
		{"RPCSend", func(ctx context.Context) { rpccontext.Mark(ctx, rpccontext.RPCSend) }},
		{"CallSend", func(ctx context.Context) { rpccontext.Mark(ctx, rpccontext.CallSend) }},
		{"MarkOutcomeUnknown", func(ctx context.Context) { rpccontext.MarkOutcomeUnknown(ctx) }},
	} {
		t.Run("post-write cut after "+tc.name+" answers 500 outcome unknown", func(t *testing.T) {
			refusals := newBusinessRefusals()
			q := newGenerationRequests(refusals)
			rec := httptest.NewRecorder()
			q.Serve(rec, httptest.NewRequest(http.MethodPost, "/api/v1/benchmarks", nil), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tc.work(r.Context())
				// Even if the handler sets refusal headers before the cut, they must not leak.
				w.Header().Set("Retry-After", "2")
				w.Header().Set(businessRefusalHeader, refusalGenerationChanged)
				q.Cut()
				<-r.Context().Done()
			}))
			assertDrainOutcomeUnknown(t, tc.name, rec, refusals)
		})
	}

	t.Run("real store commit on request context cut by drain answers 500 outcome unknown", func(t *testing.T) {
		st, err := store.Open(filepath.Join(t.TempDir(), "drain-write.db"), bus.New())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		refusals := newBusinessRefusals()
		q := newGenerationRequests(refusals)
		rec := httptest.NewRecorder()
		q.Serve(rec, httptest.NewRequest(http.MethodPut, "/api/v1/settings", nil), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := st.DB().WithContext(r.Context()).Exec(`INSERT INTO settings (key, value) VALUES ('drain_test_key', 'v1')`).Error; err != nil {
				t.Errorf("store write failed: %v", err)
				return
			}
			q.Cut()
			<-r.Context().Done()
		}))
		assertDrainOutcomeUnknown(t, "real store write", rec, refusals)
	})

	t.Run("real store read on request context cut by drain stays retryable 503", func(t *testing.T) {
		st, err := store.Open(filepath.Join(t.TempDir(), "drain-read.db"), bus.New())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		refusals := newBusinessRefusals()
		q := newGenerationRequests(refusals)
		rec := httptest.NewRecorder()
		q.Serve(rec, httptest.NewRequest(http.MethodGet, "/api/v1/settings", nil), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var count int64
			if err := st.DB().WithContext(r.Context()).Raw(`SELECT COUNT(*) FROM settings`).Scan(&count).Error; err != nil {
				t.Errorf("store read failed: %v", err)
				return
			}
			q.Cut()
			<-r.Context().Done()
		}))
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(businessRefusalHeader) != refusalGenerationChanged || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("read cut: status=%d refusal=%q retry-after=%q body=%s",
				rec.Code, rec.Header().Get(businessRefusalHeader), rec.Header().Get("Retry-After"), rec.Body.String())
		}
	})
}

// A follower that already sent a forwarded request onto its connection to the
// leader answers 500 CLUSTER_WRITE_OUTCOME_UNKNOWN if its own drain cuts the
// request before the leader answers; if the drain cuts before a connection is
// established, the request never reached the leader and stays retryable 503.
func TestTraceForwardedOutcomeOnFollowerDrainCut(t *testing.T) {
	t.Run("cut after connection reached leader answers 500 outcome unknown", func(t *testing.T) {
		reached := make(chan struct{})
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		leader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(reached)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(leader.Close)
		target, _ := url.Parse(leader.URL)
		proxy := &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(target)
				pr.Out = traceForwardedOutcome(pr.Out)
			},
		}
		refusals := newBusinessRefusals()
		q := newGenerationRequests(refusals)
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			q.Serve(rec, httptest.NewRequest(http.MethodPost, "/api/v1/deployments", nil), proxy)
		}()
		<-reached
		q.Cut()
		<-done
		assertDrainOutcomeUnknown(t, "forwarded post-connect cut", rec, refusals)
	})

	t.Run("cut while dialing before GotConn stays retryable 503", func(t *testing.T) {
		dialing := make(chan struct{})
		target, _ := url.Parse("http://127.0.0.1:1")
		proxy := &httputil.ReverseProxy{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					close(dialing)
					<-ctx.Done()
					return nil, ctx.Err()
				},
			},
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(target)
				pr.Out = traceForwardedOutcome(pr.Out)
			},
		}
		refusals := newBusinessRefusals()
		q := newGenerationRequests(refusals)
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			q.Serve(rec, httptest.NewRequest(http.MethodPost, "/api/v1/deployments", nil), proxy)
		}()
		<-dialing
		q.Cut()
		<-done
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(businessRefusalHeader) != refusalGenerationChanged || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("pre-connect cut: status=%d refusal=%q retry-after=%q body=%s",
				rec.Code, rec.Header().Get(businessRefusalHeader), rec.Header().Get("Retry-After"), rec.Body.String())
		}
	})
}
