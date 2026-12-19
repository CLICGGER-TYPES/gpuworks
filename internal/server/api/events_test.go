package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type sseFrame struct {
	at     time.Time
	topic  string
	key    string
	reason string
}

func readSSEFrames(t *testing.T, body *bufio.Reader) <-chan sseFrame {
	t.Helper()
	frames := make(chan sseFrame, 256)
	go func() {
		defer close(frames)
		var topic string
		for {
			line, err := body.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSuffix(line, "\n")
			switch {
			case strings.HasPrefix(line, "event: "):
				topic = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: ") && topic == "ping":
				// Keepalives have their own test (TestEventsStreamPingsAsANamedEventFromTheFirstFlush).
			case strings.HasPrefix(line, "data: "):
				var data struct{ Key, Reason string }
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &data); err != nil {
					t.Errorf("SSE data %q: %v", line, err)
					return
				}
				frames <- sseFrame{at: time.Now(), topic: topic, key: data.Key, reason: data.Reason}
			}
		}
	}()
	return frames
}

// collectSSE gathers frames until the stream stays quiet for idle.
func collectSSE(frames <-chan sseFrame, idle time.Duration) []sseFrame {
	var out []sseFrame
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				return out
			}
			out = append(out, f)
		case <-time.After(idle):
			return out
		}
	}
}

func TestEventsStreamCoalescesRoutineNodeStatus(t *testing.T) {
	old := nodeStatusWindow
	nodeStatusWindow = 400 * time.Millisecond
	defer func() { nodeStatusWindow = old }()

	st, _, router := newSessionRouter(t)
	cookie, _ := sessionLogin(t, router, "gpuworks-test-password-2026")
	server := httptest.NewServer(router)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/events", nil)
	req.AddCookie(cookie)
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("SSE status=%d", response.StatusCode)
	}
	frames := readSSEFrames(t, bufio.NewReader(response.Body))
	if first := <-frames; first.topic != "node" || first.reason != "connected" {
		t.Fatalf("initial frame = %+v", first)
	}

	publish := func(e bus.Event) {
		t.Helper()
		st.Bus.Publish(e)
	}
	start := time.Now()
	for i := 0; i < 30; i++ {
		publish(bus.Event{Topic: "node", Key: fmt.Sprintf("n%02d", i), Reason: store.NodeChangeStatus})
		if i == 10 {
			publish(bus.Event{Topic: "node", Key: "n10", Reason: store.NodeChangeScheduling})
		}
	}
	got := collectSSE(frames, 3*nodeStatusWindow)

	var status []sseFrame
	var scheduling *sseFrame
	for i, f := range got {
		switch {
		case f.topic == "node" && f.reason == store.NodeChangeStatus:
			status = append(status, f)
		case f.topic == "node" && f.reason == store.NodeChangeScheduling:
			scheduling = &got[i]
		default:
			t.Errorf("unexpected frame %+v", f)
		}
	}
	if len(status) != 2 {
		t.Fatalf("status frames = %d, want the first report plus one coalesced flush: %+v", len(status), got)
	}
	if status[0].key != "n00" || status[0].at.Sub(start) > nodeStatusWindow/2 {
		t.Fatalf("first status frame = %+v after %v, want n00 at once", status[0], status[0].at.Sub(start))
	}
	if status[1].key != "" {
		t.Fatalf("coalesced frame names node %q, want none", status[1].key)
	}
	if gap := status[1].at.Sub(status[0].at); gap < nodeStatusWindow*3/4 {
		t.Fatalf("coalesced frame %v after the first, want about one window (%v)", gap, nodeStatusWindow)
	}
	if scheduling == nil || scheduling.key != "n10" || scheduling.at.After(status[1].at) {
		t.Fatalf("scheduling change = %+v, want n10 forwarded before the coalesced flush", scheduling)
	}

	// After a quiet window the next report goes out at once again.
	quietStart := time.Now()
	publish(bus.Event{Topic: "node", Key: "n99", Reason: store.NodeChangeStatus})
	again := collectSSE(frames, 2*nodeStatusWindow)
	if len(again) != 1 || again[0].key != "n99" || again[0].at.Sub(quietStart) > nodeStatusWindow/2 {
		t.Fatalf("report after a quiet window = %+v, want n99 at once", again)
	}
}

// The console drops a change stream that has delivered no frame for about
// 4 s and reconnects at once, so the server pings every 2 s, starting in the
// first flush. The ping is a named event with an empty JSON object: an
// EventSource shows it to the page, which it never does for an SSE comment.
func TestEventsStreamPingsAsANamedEventFromTheFirstFlush(t *testing.T) {
	if streamKeepalive != 2*time.Second {
		t.Fatalf("streamKeepalive = %v, want 2s: the console treats about 4 s without a frame as a dead stream", streamKeepalive)
	}
	old := streamKeepalive
	streamKeepalive = 200 * time.Millisecond
	defer func() { streamKeepalive = old }()

	_, _, router := newSessionRouter(t)
	cookie, _ := sessionLogin(t, router, "gpuworks-test-password-2026")
	server := httptest.NewServer(router)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/events", nil)
	req.AddCookie(cookie)
	requested := time.Now()
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" || response.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("SSE status=%d headers=%v, want 200 text/event-stream unbuffered", response.StatusCode, response.Header)
	}
	reader := bufio.NewReader(response.Body)
	const ping = "event: ping\ndata: {}\n\n"
	readExactly := func(want, what string) {
		t.Helper()
		got := make([]byte, len(want))
		if _, err := io.ReadFull(reader, got); err != nil || string(got) != want {
			t.Fatalf("%s = %q (err %v), want %q", what, got, err, want)
		}
	}
	readExactly("event: node\ndata: {\"reason\":\"connected\"}\n\n"+ping, "first flush")

	// The next ping comes from the clock: never sooner than one interval
	// after the stream was asked for, and never more often than the clock.
	// Counted from the request (the clock starts after it), so a reader that
	// falls behind under load can only see fewer.
	readExactly(ping, "first clock ping")
	if since := time.Since(requested); since < streamKeepalive {
		t.Fatalf("first clock ping %v after the request, want at least %v", since, streamKeepalive)
	}
	pings := 1
	for time.Since(requested) < 6*streamKeepalive {
		readExactly(ping, "clock ping")
		pings++
	}
	if max := int(time.Since(requested) / streamKeepalive); pings > max {
		t.Fatalf("%d clock pings %v after the request, want at most %d at one per %v", pings, time.Since(requested), max, streamKeepalive)
	}
}

func newEventStreamRouterWithWatch(t *testing.T, watch func() (<-chan struct{}, bool)) (http.Handler, *http.Cookie) {
	t.Helper()
	st, err := store.Open(t.TempDir()+"/events.db", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, _, _, err := st.EnsureAdmin("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewTokenSigner("events-test-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	router := Router(Deps{
		Store:      st,
		Bus:        st.Bus,
		AuthSigner: signer,
		Health: HealthHooks{
			WatchLeaderStream: watch,
		},
	})
	cookie, _ := sessionLogin(t, router, "gpuworks-test-password-2026")
	return router, cookie
}

func TestEventsStreamClosesWithEndEventOnLeadershipLoss(t *testing.T) {
	lost := make(chan struct{})
	router, cookie := newEventStreamRouterWithWatch(t, func() (<-chan struct{}, bool) { return lost, true })
	server := httptest.NewServer(router)
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/events", nil)
	req.AddCookie(cookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	reader := bufio.NewReader(resp.Body)
	priming := "event: node\ndata: {\"reason\":\"connected\"}\n\nevent: ping\ndata: {}\n\n"
	buf := make([]byte, len(priming))
	if _, err := io.ReadFull(reader, buf); err != nil || string(buf) != priming {
		t.Fatalf("priming = %q (err %v), want %q", buf, err, priming)
	}

	// Simulate leadership loss: the stream must emit event: end and close
	// promptly rather than staying open and sending pings indefinitely.
	close(lost)
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read after leadership loss: %v", err)
	}
	wantPrefix := "event: end\ndata: "
	if !strings.HasPrefix(string(rest), wantPrefix) {
		t.Fatalf("closing frame = %q, want prefix %q", string(rest), wantPrefix)
	}
	payload := strings.TrimSuffix(strings.TrimPrefix(string(rest), wantPrefix), "\n\n")
	var end streamEndEvent
	if err := json.Unmarshal([]byte(payload), &end); err != nil {
		t.Fatalf("decode end payload %q: %v", payload, err)
	}
	if end.Code != messages.ErrorClusterLeaderChanging || !end.Retry || end.Error == "" {
		t.Fatalf("end event = %+v, want code=%s retry=true non-empty error", end, messages.ErrorClusterLeaderChanging)
	}
}

func TestEventsStreamRefusesBeforeOpenWhenNotLeading(t *testing.T) {
	closed := make(chan struct{})
	close(closed)
	router, cookie := newEventStreamRouterWithWatch(t, func() (<-chan struct{}, bool) { return closed, false })
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	req.AddCookie(cookie)
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("Retry-After = %q, want 1", rec.Header().Get("Retry-After"))
	}
	if rec.Header().Get(proto.RefusalHeader) != "not_the_leader" {
		t.Fatalf("%s = %q, want not_the_leader", proto.RefusalHeader, rec.Header().Get(proto.RefusalHeader))
	}
	var body struct {
		Code  string `json:"code"`
		Retry bool   `json:"retry"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body %q: %v", rec.Body.String(), err)
	}
	if body.Code != messages.ErrorClusterLeaderChanging || !body.Retry {
		t.Fatalf("body = %+v, want code=%s retry=true", body, messages.ErrorClusterLeaderChanging)
	}
}
