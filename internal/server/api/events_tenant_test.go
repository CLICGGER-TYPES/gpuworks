package api

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestEventStream(OutsideTheDefaultTenantNamesNoRow|InTheDefaultTenantKeepsItsKeys)' ./internal/server/api/

// openTenantEventStream opens /api/v1/events as claims, as the router's
// authentication leaves the request, and returns its frames after the
// initial one. The stream also re-checks its login on its own clock, which
// needs a real session: the admin's. Until sessions carry a tenant (ADR 0094
// step 3) no account outside the default tenant can sign in, so the claims
// in the request are what places the stream in a tenant, as they will be.
func openTenantEventStream(t *testing.T, claims auth.Claims) (*store.Store, <-chan sseFrame) {
	t.Helper()
	st, signer, router := newSessionRouter(t)
	cookie, _ := sessionLogin(t, router, "gpuworks-test-password-2026")
	h := &apiHandlers{d: Deps{Store: st, Bus: st.Bus, AuthSigner: signer}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.events(w, as(r, claims))
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/events", nil)
	req.AddCookie(cookie)
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	if response.StatusCode != http.StatusOK {
		t.Fatalf("SSE status=%d", response.StatusCode)
	}
	frames := readSSEFrames(t, bufio.NewReader(response.Body))
	if first := <-frames; first.topic != "node" || first.reason != "connected" {
		t.Fatalf("initial frame = %+v", first)
	}
	return st, frames
}

// streamFrame is what a caller receives for a probe: its key and reason,
// or nothing.
type streamFrame struct {
	key, reason string
	dropped     bool
}

// streamProbe is an event the stream is sent, and the frame a caller of
// the default tenant and one of tenant 2 receive.
type streamProbe struct {
	ev                   bus.Event
	inDefault, inTenant2 streamFrame
}

// whole is the frame of ev as it was published.
func whole(ev bus.Event) streamFrame { return streamFrame{key: ev.Key, reason: ev.Reason} }

var streamProbes = func() []streamProbe {
	var probes []streamProbe
	add := func(ev bus.Event, inDefault, inTenant2 streamFrame) {
		probes = append(probes, streamProbe{ev, inDefault, inTenant2})
	}
	// Tenant data: the reason is a word, the key a row.
	for _, ev := range []bus.Event{
		{Topic: "deployment", Key: "41", Reason: "state:active"},
		{Topic: "instance", Key: "their-instance-uuid", Reason: "running"},
		{Topic: "batch", Key: "batch_their", Reason: "in_progress"},
		{Topic: "benchmark", Key: "42", Reason: "status"},
		{Topic: "apikey", Key: "gw-their", Reason: "created"},
		{Topic: "modelfile", Key: "9", Reason: "progress"},
	} {
		add(ev, whole(ev), streamFrame{reason: ev.Reason})
	}
	// A reason on those topics that is not a short lower-case word may
	// carry an id or an agent's text.
	for _, reason := range []string{"failed on 10.0.0.7", "Running", "retry3", strings.Repeat("a", maxStreamWord+1)} {
		odd := bus.Event{Topic: "instance", Key: "their-instance-uuid", Reason: reason}
		add(odd, whole(odd), streamFrame{})
	}
	longest := bus.Event{Topic: "instance", Key: "their-instance-uuid", Reason: strings.Repeat("a", maxStreamWord)}
	add(longest, whole(longest), streamFrame{reason: longest.Reason})
	// Platform data the role ceiling keeps from other tenants (ADR 0101):
	// a node's state changes and status reports keep their reason, any
	// other reason, a state the store does not publish included, may carry
	// an id or an agent's text.
	for _, ev := range []bus.Event{
		{Topic: "node", Key: "node-uuid", Reason: "state:" + store.NodeStateConnecting},
		{Topic: "node", Key: "node-uuid", Reason: "state:" + store.NodeStateOnline},
		{Topic: "node", Key: "node-uuid", Reason: "state:" + store.NodeStateOffline},
		{Topic: "node", Key: "node-uuid", Reason: store.NodeChangeStatus},
	} {
		add(ev, whole(ev), streamFrame{reason: ev.Reason})
	}
	for _, ev := range []bus.Event{
		{Topic: "node", Key: "node-uuid", Reason: "state:offline7"},
		{Topic: "node", Key: "node-uuid", Reason: "state:draining"},
		{Topic: "node", Key: "node-uuid", Reason: store.NodeChangeScheduling},
		{Topic: "node", Key: "node-uuid", Reason: "deleted:3"},
		{Topic: "node", Key: "node-uuid", Reason: "reject:agent text"},
		{Topic: "storage", Key: "6", Reason: "updated"},
		{Topic: "a-topic-added-later", Key: "their-row", Reason: "created"},
	} {
		add(ev, whole(ev), streamFrame{})
	}
	// The shared catalog every tenant reads.
	for _, ev := range []bus.Event{
		{Topic: "model", Key: "3", Reason: "metadata"},
		{Topic: "image", Key: "5", Reason: "node"},
		{Topic: store.InferenceTemplateTopic, Key: "7", Reason: ""},
	} {
		add(ev, whole(ev), whole(ev))
	}
	// An account event names its tenant and goes only to that tenant's
	// callers; one that cannot be read goes to nobody.
	gone := streamFrame{dropped: true}
	locked := string(store.AccountLocked)
	add(bus.Event{Topic: store.AccountStateTopic, Key: "1:7", Reason: locked}, streamFrame{key: "1:7", reason: locked}, gone)
	add(bus.Event{Topic: store.AccountStateTopic, Key: "2:9", Reason: locked}, gone, streamFrame{key: "2:9", reason: locked})
	add(bus.Event{Topic: store.AccountStateTopic, Key: "3:4", Reason: locked}, gone, gone)
	add(bus.Event{Topic: store.AccountStateTopic, Key: "x", Reason: locked}, gone, gone)
	// A tenant's state is the platform's: the default tenant's callers get
	// it whole, the tenant itself and every other tenant nothing.
	for _, state := range []store.TenantState{store.TenantStateDisabled, store.TenantStateEnabled} {
		ev := bus.Event{Topic: store.TenantStateTopic, Key: "2", Reason: string(state)}
		add(ev, whole(ev), gone)
	}
	return probes
}()

// assertStreamFrames publishes every probe on a stream opened as claims and
// checks the frames that arrive, in order.
func assertStreamFrames(t *testing.T, claims auth.Claims, want func(streamProbe) streamFrame) {
	t.Helper()
	st, frames := openTenantEventStream(t, claims)
	var expected []sseFrame
	for _, p := range streamProbes {
		st.Bus.Publish(p.ev)
		if f := want(p); !f.dropped {
			expected = append(expected, sseFrame{topic: p.ev.Topic, key: f.key, reason: f.reason})
		}
	}
	got := collectSSE(frames, 500*time.Millisecond)
	if len(got) != len(expected) {
		t.Fatalf("frames = %+v, want %+v", got, expected)
	}
	for i, f := range got {
		if w := expected[i]; f.topic != w.topic || f.key != w.key || f.reason != w.reason {
			t.Errorf("frame %d = %+v, want topic %q, key %q and reason %q", i, f, w.topic, w.key, w.reason)
		}
	}
}

// The event stream carries no action, so every account opens it (ADR 0099
// 实施状态). Outside the default tenant it keeps a key only for the shared
// catalog, a reason only where it is a word on the topics a tenant's lists
// follow, and an account event only for the caller's own tenant: no
// deployment, instance, batch, run, key or account of another tenant, no
// platform data the role ceiling keeps from it, and nothing of a topic the
// stream does not know.
func TestEventStreamOutsideTheDefaultTenantNamesNoRow(t *testing.T) {
	assertStreamFrames(t, auth.Claims{UserID: 9, Username: "carol", Role: "user", TenantID: 2},
		func(p streamProbe) streamFrame { return p.inTenant2 })
}

// The default tenant's accounts get every event whole but another tenant's
// account events: their platform-scope views name every tenant's
// deployments by design (ADR 0101 decisions 1 and 3).
func TestEventStreamInTheDefaultTenantKeepsItsKeys(t *testing.T) {
	assertStreamFrames(t, auth.Claims{UserID: 2, Username: "member", Role: "user", TenantID: auth.DefaultTenantID},
		func(p streamProbe) streamFrame { return p.inDefault })
}
