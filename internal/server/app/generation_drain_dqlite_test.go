//go:build linux && dqlite

package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/requestdrain"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// drainMember is a closed member whose business generation is installed as
// activateClosedBusiness installs it: its requests are bound to the
// generation through the member's gate, and a close withdraws it.
type drainMember struct {
	closed     *App
	generation *closedBusinessGeneration
	public     *httptest.Server
}

func newDrainMember(t *testing.T, business http.Handler) *drainMember {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "drain.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	gate := newBusinessHandlerGate()
	gate.refusals = newBusinessRefusals()
	closed := &App{store: st, ha: &memberRuntime{}, memberState: memberState{businessHTTP: gate,
		enrollment: &enrollmentServer{handler: &enrollmentHandlerGate{}}}}
	setup := make(chan struct{})
	close(setup)
	g := &closedBusinessGeneration{owner: closed, business: &App{}, setupDone: setup, done: make(chan struct{})}
	if err := closed.retainClosedBusiness(g); err != nil {
		t.Fatal(err)
	}
	g.requests = newGenerationRequests(gate.refusals)
	gate.setBusinessHandler(g.requests.Handler(business))
	public := httptest.NewServer(gate)
	t.Cleanup(public.Close)
	return &drainMember{closed: closed, generation: g, public: public}
}

// GWKS-801: ADR 0109 decision 9 says requests admitted before a close run to
// completion, as the withdraw drains them. A verdict close withdrew the
// business generation and cancelled every request it had admitted in the
// same instant: on a three-member test cluster an admitted chat got a bare
// 502 with no bytes. Now the withdraw stops admitting, lets admitted
// requests run for at most generationRequestDrain, and answers one it then
// cuts, before its response began, with the closed member's coded 503.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags dqlite,nosqlite3 -count=1 \
//	  -run TestAVerdictCloseDrainsAdmittedRequests ./internal/server/app
func TestAVerdictCloseDrainsAdmittedRequests(t *testing.T) {
	t.Run("a streaming request finishes inside the drain", func(t *testing.T) {
		begun := make(chan struct{})
		m := newDrainMember(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			close(begun)
			for i := range 10 {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(100 * time.Millisecond):
				}
				_, _ = io.WriteString(w, "data: "+string(rune('0'+i))+"\n\n")
				w.(http.Flusher).Flush()
			}
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		body := make(chan string, 1)
		go func() {
			resp, err := http.Get(m.public.URL + "/v1/chat/completions")
			if err != nil {
				body <- "error: " + err.Error()
				return
			}
			defer resp.Body.Close()
			got, _ := io.ReadAll(resp.Body)
			body <- string(got)
		}()
		<-begun
		closedAt := time.Now()
		m.closed.closeBusinessAdmission(closeMaterialPass)
		got := <-body
		if !strings.HasSuffix(got, "data: [DONE]\n\n") || strings.Count(got, "data: ") != 11 {
			t.Fatalf("the admitted stream was cut by the close after %v: %q", time.Since(closedAt), got)
		}
		if err := m.generation.Wait(t.Context()); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(closedAt); elapsed > generationRequestDrain {
			t.Fatalf("the withdraw waited %v for a stream that ended in about 1 s", elapsed)
		}
	})

	t.Run("a request past the drain gets the coded refusal", func(t *testing.T) {
		admitted := make(chan struct{})
		m := newDrainMember(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(admitted)
			<-r.Context().Done()
			// What the gateway's proxy answers for a cancelled upstream.
			http.Error(w, `{"code":"UPSTREAM_UNAVAILABLE"}`, http.StatusBadGateway)
		}))
		type answer struct {
			status     int
			refusal    string
			retryAfter string
			err        error
		}
		got := make(chan answer, 1)
		go func() {
			resp, err := http.Post(m.public.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{}`))
			if err != nil {
				got <- answer{err: err}
				return
			}
			defer resp.Body.Close()
			_, _ = io.Copy(io.Discard, resp.Body)
			got <- answer{status: resp.StatusCode, refusal: resp.Header.Get(businessRefusalHeader), retryAfter: resp.Header.Get("Retry-After")}
		}()
		<-admitted
		closedAt := time.Now()
		m.closed.closeBusinessAdmission(closeMaterialPass)
		select {
		case a := <-got:
			t.Fatalf("the admitted request was answered %+v after %v, inside the drain", a, time.Since(closedAt))
		case <-time.After(generationRequestDrain / 2):
		}
		// A request arriving now is refused at once: the handler is withdrawn.
		resp, err := http.Get(m.public.URL + "/v1/models")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("a request during the drain was answered %d", resp.StatusCode)
		}
		a := <-got
		elapsed := time.Since(closedAt)
		if a.err != nil || a.status != http.StatusServiceUnavailable || a.refusal != refusalGenerationChanged || a.retryAfter == "" {
			t.Fatalf("a request cut by the drain got %+v, want 503 %s with Retry-After", a, refusalGenerationChanged)
		}
		if elapsed < generationRequestDrain-100*time.Millisecond || elapsed > generationRequestDrain+2*time.Second {
			t.Fatalf("the request was cut %v after the close, want about %v", elapsed, generationRequestDrain)
		}
		if err := m.generation.Wait(t.Context()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a stopping member drains for the same bound as a withdraw", func(t *testing.T) {
		// On a stop the listener's shutdown and this drain start together
		// (ADR 0112): the admitted request gets the same 5 s, then its coded
		// refusal, and the whole stop still fits its budget.
		admitted := make(chan struct{})
		m := newDrainMember(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(admitted)
			<-r.Context().Done()
		}))
		type answer struct {
			status  int
			refusal string
			err     error
		}
		got := make(chan answer, 1)
		go func() {
			resp, err := http.Get(m.public.URL + "/v1/chat/completions")
			if err != nil {
				got <- answer{err: err}
				return
			}
			_ = resp.Body.Close()
			got <- answer{status: resp.StatusCode, refusal: resp.Header.Get(businessRefusalHeader)}
		}()
		<-admitted
		m.closed.markServerStopping()
		closedAt := time.Now()
		m.closed.closeBusinessAdmission(closeMemberStopping)
		select {
		case a := <-got:
			t.Fatalf("a stopping member cut its admitted request %v after the stop, inside the drain: %+v", time.Since(closedAt), a)
		case <-time.After(generationRequestDrain / 2):
		}
		ctx, cancel := context.WithTimeout(t.Context(), memberBusinessStopTimeoutFor(cluster.ProcessStorageTier()))
		defer cancel()
		if err := m.generation.Wait(ctx); err != nil {
			t.Fatalf("the stop of the member did not finish within its budget: %v", err)
		}
		a := <-got
		if a.err != nil || a.status != http.StatusServiceUnavailable || a.refusal != refusalGenerationChanged {
			t.Fatalf("a request cut by a stopping member got %+v, want 503 %s", a, refusalGenerationChanged)
		}
		if elapsed := time.Since(closedAt); elapsed < generationRequestDrain-100*time.Millisecond || elapsed > memberBusinessStopTimeoutFor(cluster.ProcessStorageTier()) {
			t.Fatalf("the stop took %v, want the %v drain and no more than %v", elapsed, generationRequestDrain, memberBusinessStopTimeoutFor(cluster.ProcessStorageTier()))
		}
	})
}

// A request a follower forwards reaches the leader's generation through the
// member route (serveForwarded), inside that generation's request set: it
// holds the leader's drain open while it runs, a request forwarded after the
// drain started never reaches the generation, and one the drain cuts before
// its answer reaches the client as the coded 503.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags dqlite,nosqlite3 -count=1 \
//	  -run TestTheLeaderDrainsTheRequestsItsMembersForward ./internal/server/app
func TestTheLeaderDrainsTheRequestsItsMembersForward(t *testing.T) {
	var leaderRequests *requestdrain.Set
	c := newForwardClusterWith(t, func(m *forwardMember) {
		m.forward.withoutReach = true
		if m.id == 2 {
			leaderRequests = newGenerationRequests(m.forward.refusals)
			m.forward.admitted = func() *requestdrain.Set { return leaderRequests }
		}
	}, 1, 2)
	c.lead(2)
	type answer struct {
		status  int
		refusal string
		err     error
	}
	held := make(chan answer, 1)
	// A failure must not leave the held request open: the cluster's
	// cleanup would wait for it.
	holdCtx, release := context.WithCancel(context.Background())
	t.Cleanup(release)
	go func() {
		req, _ := http.NewRequestWithContext(holdCtx, http.MethodGet, c.members[1].public.URL+"/hold", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			held <- answer{err: err}
			return
		}
		_ = resp.Body.Close()
		held <- answer{status: resp.StatusCode, refusal: resp.Header.Get(businessRefusalHeader)}
	}()
	select {
	case r := <-c.members[2].seen:
		if r.URL.Path != "/hold" {
			t.Fatalf("the leader served %s first", r.URL.Path)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the forwarded request never reached the leader's generation")
	}

	leaderRequests.Drain(time.Hour)
	select {
	case <-leaderRequests.Idle():
		t.Fatal("the leader's drain saw its generation idle while a forwarded request runs")
	default:
	}
	status, _, header := forwardGet(t, c.members[1].public.URL+"/api/v1/nodes")
	if status != http.StatusServiceUnavailable || header.Get(businessRefusalHeader) != refusalGenerationChanged || header.Get("Retry-After") == "" {
		t.Fatalf("a request forwarded after the drain started: %d refusal %q Retry-After %q, want the coded 503",
			status, header.Get(businessRefusalHeader), header.Get("Retry-After"))
	}
	if len(c.members[2].seen) != 0 {
		t.Fatal("a request forwarded after the drain started reached the leader's generation")
	}

	// The drain's bound runs out: the forwarded request is cut before its
	// answer began.
	leaderRequests.Cut()
	select {
	case a := <-held:
		if a.err != nil || a.status != http.StatusServiceUnavailable || a.refusal != refusalGenerationChanged {
			t.Fatalf("a forwarded request cut before its answer got %+v, want 503 %s", a, refusalGenerationChanged)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cut forwarded request never got an answer")
	}
	select {
	case <-leaderRequests.Idle():
	case <-time.After(5 * time.Second):
		t.Fatal("the cut forwarded request never left the leader's request set")
	}
}

// The forwarder a generation's member handler builds counts forwarded
// requests in the request set of the generation its closed member retains:
// generationRuntime hands the generation the owner's accessor, which
// memberRuntime.handler gives the forwarder. The generation App never
// retains a generation, so its own accessor would count nothing.
func TestAGenerationsForwarderUsesTheClosedMembersRequestSet(t *testing.T) {
	m := newDrainMember(t, http.NotFoundHandler())
	closedRuntime := &memberRuntime{refusals: newBusinessRefusals(), upgradeHold: newClusterUpgradeHold(nil),
		certificates: new(atomic.Pointer[memberCertificateRenewer]), route: &memberRoute{}}
	runtime := closedRuntime.generationRuntime(nil, nil, false, &proofGrace{}, newBusinessHandlerGate(), m.closed.admittedRequests)
	business := &App{store: m.closed.store, hub: hub.New(m.closed.store, nil)}
	runtime.business = business
	business.ha = runtime
	business.memberHandler(http.NotFoundHandler())
	switch {
	case runtime.forward == nil || runtime.forward.admitted == nil:
		t.Fatal("the generation's forwarder has no request set")
	case business.admittedRequests() != nil:
		t.Fatal("the generation App retains a generation of its own")
	case runtime.forward.admitted() != m.generation.requests:
		t.Fatal("the generation's forwarder does not count in the closed member's request set")
	}
}
