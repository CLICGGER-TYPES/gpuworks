//go:build linux && dqlite

package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// When a member forwards a side-effect-free read or stateless inference request
// to the leader it observed and that leader has not started answering (e.g.
// its database helper is paused under E4), observing a new database leader
// must immediately cancel the in-flight forward and answer a coded retryable
// 503 not_the_leader instead of holding the request until the client or
// ingress timeout (GWKS-880). This applies both to a follower that continues
// forwarding to the new leader and to the member that becomes the new leader
// itself.
func TestPendingForwardToFormerLeaderIsCanceledWhenNewLeaderIsObserved(t *testing.T) {
	for _, tc := range []struct {
		name      string
		clientOn  uint64
		newLeader uint64
		method    string
		path      string
		body      string
	}{
		{
			name:      "follower inference request observes another member lead",
			clientOn:  2,
			newLeader: 3,
			method:    http.MethodPost,
			path:      "/v1/chat/completions",
			body:      `{"model":"demo"}`,
		},
		{
			name:      "member forwarding inference request becomes leader itself",
			clientOn:  3,
			newLeader: 3,
			method:    http.MethodPost,
			path:      "/api/v1/playground/v1/chat/completions",
			body:      `{"model":"demo"}`,
		},
		{
			name:      "follower read request observes another member lead",
			clientOn:  2,
			newLeader: 3,
			method:    http.MethodGet,
			path:      "/api/v1/nodes",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newForwardClusterWith(t, func(m *forwardMember) {
				if m.id != 1 {
					return
				}
				orig := m.forward.local
				m.forward.local = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == tc.path {
						select {
						case m.seen <- r:
						default:
						}
						<-r.Context().Done()
						return
					}
					orig.ServeHTTP(w, r)
				})
			}, 1, 2, 3)
			c.lead(1)
			entry, oldLeader := c.members[tc.clientOn], c.members[1]
			waitReadyz(t, entry, http.StatusOK, "", 5*time.Second)

			type answer struct {
				resp *http.Response
				err  error
			}
			answered := make(chan answer, 1)
			go func() {
				client := &http.Client{Timeout: 10 * time.Second}
				req, err := http.NewRequestWithContext(context.Background(), tc.method, entry.public.URL+tc.path, strings.NewReader(tc.body))
				if err != nil {
					answered <- answer{err: err}
					return
				}
				if tc.body != "" {
					req.Header.Set("Content-Type", "application/json")
				}
				resp, err := client.Do(req)
				answered <- answer{resp, err}
			}()
			for held := false; !held; {
				select {
				case r := <-oldLeader.seen:
					held = r.URL.Path == tc.path
				case <-time.After(5 * time.Second):
					t.Fatal("old leader never received the forwarded request")
				}
			}

			before := entry.forward.refusals.snapshot()[refusalNotTheLeader]
			switched := time.Now()
			c.lead(tc.newLeader)

			var a answer
			select {
			case a = <-answered:
			case <-time.After(3 * time.Second):
				t.Fatal("pending forward to former leader was not canceled when the new leader was observed")
			}
			if a.err != nil {
				t.Fatalf("forwarded request failed after %s: %v", time.Since(switched), a.err)
			}
			defer a.resp.Body.Close()
			bodyBytes, _ := io.ReadAll(a.resp.Body)
			if a.resp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("status = %d (%s), want 503", a.resp.StatusCode, string(bodyBytes))
			}
			if got := a.resp.Header.Get(businessRefusalHeader); got != refusalNotTheLeader {
				t.Fatalf("refusal header = %q, want %q", got, refusalNotTheLeader)
			}
			if got := a.resp.Header.Get("Retry-After"); got == "" {
				t.Fatal("missing Retry-After on canceled forward 503")
			}
			var payload struct {
				Code  string `json:"code"`
				Retry *bool  `json:"retry"`
			}
			if err := json.Unmarshal(bodyBytes, &payload); err != nil {
				t.Fatalf("decode refusal body %q: %v", string(bodyBytes), err)
			}
			if payload.Code != messages.ErrorClusterMemberNotReady || payload.Retry == nil || !*payload.Retry {
				t.Fatalf("refusal body = %+v (%s), want code=%s retry=true", payload, string(bodyBytes), messages.ErrorClusterMemberNotReady)
			}
			if got := entry.forward.refusals.snapshot()[refusalNotTheLeader]; got != before+1 {
				t.Fatalf("%s count = %d -> %d, want +1", refusalNotTheLeader, before, got)
			}

			// An immediate retry after the 503 reaches the new leader and succeeds.
			status, body, _ := forwardGet(t, entry.public.URL+"/api/v1/nodes")
			if status != http.StatusOK || !strings.HasPrefix(body, "member=3 ") {
				t.Fatalf("retry after leader change = %d %q, want 200 from member 3", status, body)
			}
		})
	}
}

// Canceling a potentially mutating forwarded request after GotConn (when bytes
// may already have reached the former leader) must answer non-retryable 500
// CLUSTER_WRITE_OUTCOME_UNKNOWN without Retry-After or X-Gpuworks-Refusal
// (ADR 0147 decision 2); if canceled before GotConn (while dialing), nothing
// reached the former leader and it stays retryable 503 not_the_leader.
func TestPendingMutatingForwardCancelHonorsGotConnAndOutcomeUnknown(t *testing.T) {
	t.Run("post-GotConn mutating POST answers 500 outcome unknown", func(t *testing.T) {
		for _, path := range []string{"/api/v1/deployments", "/v1/batches"} {
			t.Run(path, func(t *testing.T) {
				c := newForwardClusterWith(t, func(m *forwardMember) {
					if m.id != 1 {
						return
					}
					orig := m.forward.local
					m.forward.local = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path == path {
							select {
							case m.seen <- r:
							default:
							}
							<-r.Context().Done()
							return
						}
						orig.ServeHTTP(w, r)
					})
				}, 1, 2, 3)
				c.lead(1)
				follower, oldLeader := c.members[2], c.members[1]
				waitReadyz(t, follower, http.StatusOK, "", 5*time.Second)

				type answer struct {
					resp *http.Response
					err  error
				}
				answered := make(chan answer, 1)
				go func() {
					client := &http.Client{Timeout: 10 * time.Second}
					resp, err := client.Post(follower.public.URL+path, "application/json", strings.NewReader(`{"name":"demo"}`))
					answered <- answer{resp, err}
				}()
				for held := false; !held; {
					select {
					case r := <-oldLeader.seen:
						held = r.URL.Path == path
					case <-time.After(5 * time.Second):
						t.Fatal("old leader never received the mutating forward")
					}
				}

				before := follower.forward.refusals.snapshot()[refusalNotTheLeader]
				c.lead(3)

				var a answer
				select {
				case a = <-answered:
				case <-time.After(3 * time.Second):
					t.Fatal("pending mutating forward was not canceled after leader change")
				}
				if a.err != nil {
					t.Fatalf("request failed: %v", a.err)
				}
				defer a.resp.Body.Close()
				bodyBytes, _ := io.ReadAll(a.resp.Body)
				if a.resp.StatusCode != http.StatusInternalServerError {
					t.Fatalf("status = %d (%s), want 500", a.resp.StatusCode, string(bodyBytes))
				}
				if got := a.resp.Header.Get("Retry-After"); got != "" {
					t.Fatalf("Retry-After = %q, want empty on outcome unknown", got)
				}
				if got := a.resp.Header.Get(businessRefusalHeader); got != "" {
					t.Fatalf("refusal header = %q, want empty on outcome unknown", got)
				}
				var payload struct {
					Code   string         `json:"code"`
					Retry  *bool          `json:"retry"`
					Params map[string]any `json:"params"`
				}
				if err := json.Unmarshal(bodyBytes, &payload); err != nil {
					t.Fatalf("decode body %q: %v", string(bodyBytes), err)
				}
				if payload.Code != messages.ErrorClusterWriteOutcomeUnknown || payload.Retry != nil ||
					payload.Params["refused_code"] != messages.ErrorClusterMemberNotReady {
					t.Fatalf("body = %+v (%s), want %s with refused_code=%s and no retry",
						payload, string(bodyBytes), messages.ErrorClusterWriteOutcomeUnknown, messages.ErrorClusterMemberNotReady)
				}
				if got := follower.forward.refusals.snapshot()[refusalNotTheLeader]; got != before {
					t.Fatalf("outcome unknown must not count as %s: %d -> %d", refusalNotTheLeader, before, got)
				}
			})
		}
	})

	t.Run("pre-GotConn mutating POST canceled during dial stays retryable 503", func(t *testing.T) {
		c := newUnprobedForwardCluster(t, 1, 2, 3)
		c.lead(1)
		follower := c.members[2]
		dialing := make(chan struct{})
		proxy := follower.forward.proxyTo(1)
		transport := proxy.Transport.(*http.Transport)
		transport.DialTLSContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			close(dialing)
			<-ctx.Done()
			return nil, ctx.Err()
		}

		type answer struct {
			resp *http.Response
			err  error
		}
		answered := make(chan answer, 1)
		go func() {
			client := &http.Client{Timeout: 10 * time.Second}
			resp, err := client.Post(follower.public.URL+"/api/v1/deployments", "application/json", strings.NewReader(`{"name":"demo"}`))
			answered <- answer{resp, err}
		}()
		select {
		case <-dialing:
		case <-time.After(5 * time.Second):
			t.Fatal("proxy never started dialing old leader")
		}

		c.lead(3)
		var a answer
		select {
		case a = <-answered:
		case <-time.After(3 * time.Second):
			t.Fatal("pre-GotConn mutating forward was not canceled on leader change")
		}
		if a.err != nil {
			t.Fatalf("request failed: %v", a.err)
		}
		defer a.resp.Body.Close()
		bodyBytes, _ := io.ReadAll(a.resp.Body)
		if a.resp.StatusCode != http.StatusServiceUnavailable || a.resp.Header.Get(businessRefusalHeader) != refusalNotTheLeader || a.resp.Header.Get("Retry-After") == "" {
			t.Fatalf("pre-GotConn cancel: status=%d refusal=%q retry-after=%q body=%s, want retryable 503 %s",
				a.resp.StatusCode, a.resp.Header.Get(businessRefusalHeader), a.resp.Header.Get("Retry-After"), string(bodyBytes), refusalNotTheLeader)
		}
	})

	t.Run("ModifyResponse 201 Created race after cancel answers 500 outcome unknown", func(t *testing.T) {
		f := newMemberForward(nil, newBusinessRefusals(), nil, nil, nil)
		f.observed.Store(&memberLeaderObservation{leader: 1, at: time.Now()})
		req := httptest.NewRequest(http.MethodPost, "https://example.invalid/api/v1/deployments", nil)
		req, finish := f.beginForward(req)
		defer finish()
		tracked := f.trackPendingForward(req, 1)
		// Leader changes while the former leader's 201 Created response is arriving.
		if n := f.pending.cancelExcept(3); n != 1 {
			t.Fatalf("cancelExcept canceled %d forwards, want 1", n)
		}
		resp := &http.Response{
			StatusCode: http.StatusCreated,
			Header:     make(http.Header),
			Request:    tracked,
		}
		err := f.modifyForwardResponse(resp)
		if !errors.Is(err, errForwardOutcomeUnknown) {
			t.Fatalf("modifyForwardResponse(201) = %v, want errForwardOutcomeUnknown", err)
		}
		rec := httptest.NewRecorder()
		f.handleForwardError(1, rec, tracked, err)
		if rec.Code != http.StatusInternalServerError || rec.Header().Get("Retry-After") != "" || rec.Header().Get(businessRefusalHeader) != "" {
			t.Fatalf("handleForwardError(201 race): status=%d retry-after=%q refusal=%q body=%s, want 500 without refusal headers",
				rec.Code, rec.Header().Get("Retry-After"), rec.Header().Get(businessRefusalHeader), rec.Body.String())
		}
		var payload struct {
			Code   string         `json:"code"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil || payload.Code != messages.ErrorClusterWriteOutcomeUnknown ||
			payload.Params["refused_code"] != messages.ErrorClusterMemberNotReady {
			t.Fatalf("body = %s, want %s refused_code=%s", rec.Body.String(), messages.ErrorClusterWriteOutcomeUnknown, messages.ErrorClusterMemberNotReady)
		}

		// Contrast: if the former leader answered a 503 refusal, the same race stays retryable 503.
		req2 := httptest.NewRequest(http.MethodPost, "https://example.invalid/api/v1/deployments", nil)
		req2, finish2 := f.beginForward(req2)
		defer finish2()
		tracked2 := f.trackPendingForward(req2, 1)
		f.pending.cancelExcept(3)
		refusalResp := &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     http.Header{businessRefusalHeader: []string{refusalNotTheLeader}},
			Request:    tracked2,
		}
		err2 := f.modifyForwardResponse(refusalResp)
		if !errors.Is(err2, errForwardLeaderChanged) {
			t.Fatalf("modifyForwardResponse(503 refusal) = %v, want errForwardLeaderChanged", err2)
		}
		rec2 := httptest.NewRecorder()
		f.handleForwardError(1, rec2, tracked2, err2)
		if rec2.Code != http.StatusServiceUnavailable || rec2.Header().Get(businessRefusalHeader) != refusalNotTheLeader || rec2.Header().Get("Retry-After") == "" {
			t.Fatalf("handleForwardError(503 refusal race): status=%d refusal=%q retry-after=%q body=%s",
				rec2.Code, rec2.Header().Get(businessRefusalHeader), rec2.Header().Get("Retry-After"), rec2.Body.String())
		}
	})
}

// Once the former leader has already sent response headers (a streaming
// inference reply or upgraded connection), observing a new database leader
// must not cancel the in-flight response (ADR 0096).
func TestLeaderChangeDoesNotCancelForwardedStreamAfterResponseHeaders(t *testing.T) {
	c := newForwardCluster(t, 1, 2, 3)
	c.lead(1)
	follower, oldLeader := c.members[2], c.members[1]
	waitReadyz(t, follower, http.StatusOK, "", 5*time.Second)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, follower.public.URL+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	if line, err := reader.ReadString('\n'); err != nil || line != "first from 1\n" {
		t.Fatalf("stream first line = %q, %v", line, err)
	}
	var streamed *http.Request
	for streamed == nil {
		select {
		case r := <-oldLeader.seen:
			if r.URL.Path == "/stream" {
				streamed = r
			}
		case <-time.After(5 * time.Second):
			t.Fatal("old leader never saw /stream")
		}
	}

	c.lead(3)
	// Confirm follower actually observed leader 3 and serves new requests via 3.
	if status, body, _ := forwardGet(t, follower.public.URL+"/api/v1/nodes"); status != http.StatusOK || !strings.HasPrefix(body, "member=3 ") {
		t.Fatalf("request after leader change = %d %q, want 200 from member 3", status, body)
	}
	// The stream opened on old leader 1 must still be alive.
	select {
	case <-streamed.Context().Done():
		t.Fatalf("leader change canceled an already-streaming response: %v", streamed.Context().Err())
	case <-time.After(200 * time.Millisecond):
	}
}

// A client that cancels a forwarded request on its own before any leader
// change must not be misclassified as a leader-change refusal.
func TestClientCancelDuringPendingForwardIsNotCountedAsLeaderChange(t *testing.T) {
	c := newForwardCluster(t, 1, 2)
	c.lead(1)
	follower, leader := c.members[2], c.members[1]
	waitReadyz(t, follower, http.StatusOK, "", 5*time.Second)

	beforeNotLeader := follower.forward.refusals.snapshot()[refusalNotTheLeader]
	beforeUnreachable := follower.forward.refusals.snapshot()[refusalLeaderUnreachable]

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, follower.public.URL+"/hold", nil)
		if err != nil {
			done <- err
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		done <- err
	}()
	for held := false; !held; {
		select {
		case r := <-leader.seen:
			held = r.URL.Path == "/hold"
		case <-time.After(5 * time.Second):
			t.Fatal("leader never received /hold")
		}
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("expected canceled client request error")
	}
	// Give ErrorHandler a moment to finish logging/returning.
	time.Sleep(50 * time.Millisecond)
	if got := follower.forward.refusals.snapshot()[refusalNotTheLeader]; got != beforeNotLeader {
		t.Fatalf("client cancel incremented %s: %d -> %d", refusalNotTheLeader, beforeNotLeader, got)
	}
	if got := follower.forward.refusals.snapshot()[refusalLeaderUnreachable]; got != beforeUnreachable {
		t.Fatalf("client cancel incremented %s: %d -> %d", refusalLeaderUnreachable, beforeUnreachable, got)
	}
}

func TestForwardCancelRetryable(t *testing.T) {
	for _, tc := range []struct {
		method string
		path   string
		want   bool
	}{
		{http.MethodGet, "/api/v1/nodes", true},
		{http.MethodGet, "/api/v1/x/acme/job", false},
		{http.MethodGet, "/api/v1/auth/complete", false},
		{http.MethodGet, "/api/v1/auth/sign-in/start", false},
		{http.MethodGet, "/api/v1/storages/settings", false},
		{http.MethodGet, "/api/v1/nodes/1/terminal", false},
		{http.MethodPost, "/v1/chat/completions", true},
		{http.MethodPost, "/api/v1/playground/v1/chat/completions", true},
		{http.MethodPost, "/serve/my-chat/v1/chat/completions", true},
		{http.MethodPost, "/v1/files", false},
		{http.MethodPost, "/v1/batches", false},
		{http.MethodPost, "/v1/videos", false},
		{http.MethodPost, "/api/v1/playground/v1/files", false},
		{http.MethodPost, "/api/v1/playground/v1/batches", false},
		{http.MethodPost, "/api/v1/playground/v1/videos", false},
		{http.MethodPost, "/serve/my-video/v1/videos", false},
		{http.MethodPost, "/serve/my-batch/v1/batches", false},
		{http.MethodDelete, "/serve/my-video/v1/videos/job-1", false},
		{http.MethodDelete, "/api/v1/playground/v1/videos/job-1", false},
		{http.MethodDelete, "/v1/files/file-1", false},
		{http.MethodPost, "/api/v1/deployments", false},
	} {
		req := httptest.NewRequest(tc.method, "https://example.invalid"+tc.path, nil)
		if got := forwardCancelRetryable(req); got != tc.want {
			t.Errorf("forwardCancelRetryable(%s %s) = %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}
}
