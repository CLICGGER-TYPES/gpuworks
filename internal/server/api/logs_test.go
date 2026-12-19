package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestWriteSSELogLineUsesPlainTextPayload(t *testing.T) {
	var got bytes.Buffer
	if err := writeSSELogLine(&got, "INFO <ok>\x1b[32mready\x1b[0m"); err != nil {
		t.Fatal(err)
	}
	want := "data: INFO <ok>\x1b[32mready\x1b[0m\n\n"
	if got.String() != want {
		t.Fatalf("SSE payload = %q, want %q", got.String(), want)
	}
}

func TestWriteSSELogLinePrefixesEmbeddedLines(t *testing.T) {
	var got bytes.Buffer
	if err := writeSSELogLine(&got, "first\nsecond\r"); err != nil {
		t.Fatal(err)
	}
	if want := "data: first\ndata: second\n\n"; got.String() != want {
		t.Fatalf("SSE payload = %q, want %q", got.String(), want)
	}
}

// logtailStreams is the hub as the live log handler sees it: OpenLogtail
// fails the way the hub does when the node's agent is not connected, or
// hands back the agent's stream (a net.Pipe that ends at EOF).
type logtailStreams struct {
	fakeNodeStreams
	open func(nodeUUID, ref string) (net.Conn, error)
}

func (s *logtailStreams) OpenLogtail(_ context.Context, nodeUUID, ref string) (net.Conn, error) {
	return s.open(nodeUUID, ref)
}

func newLogtailHandlers(t *testing.T, open func(nodeUUID, ref string) (net.Conn, error)) (*apiHandlers, *store.Node) {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, "api_instance_logs"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	node, err := st.RegisterNode("gpu1", store.HashToken("a"), "gpu1")
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := createDeployment(st, &store.Deployment{Name: "logs", ServedName: "logs-served", State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateInstance(&store.Instance{UUID: "inst-logs", DeploymentID: deployment.ID, NodeID: node.ID, State: proto.InstRunning, APIPort: 31000}); err != nil {
		t.Fatal(err)
	}
	return &apiHandlers{d: Deps{Store: st, NodeStreams: &logtailStreams{open: open}}}, node
}

func serveInstanceLogs(h *apiHandlers, uuid string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/instances/"+uuid+"/logs", nil)
	route := chi.NewRouteContext()
	route.URLParams.Add("uuid", uuid)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, route))
	rec := httptest.NewRecorder()
	// As the router serves it: the request's scope outside, its write ledger
	// opened where the handler begins.
	answerScope(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r, end := beginLedger(w, r, "GET /api/v1/instances/{uuid}/logs")
		defer end()
		h.instanceLogs(w, r)
	})).ServeHTTP(rec, req)
	return rec
}

// While the node's agent is away the stream cannot open; the answer says when
// to ask again, so the console retries instead of giving up (GWKS-769). It is
// the registered refusal before work of the route, (GET
// /api/v1/instances/{uuid}/logs, SERVICE_UNAVAILABLE): the handler's ledger
// opened and nothing was sent inside it (ADR 0147 decision 2). So is the
// refusal of a server without the node streams.
func TestInstanceLogsAgentAwayAnswersRetryAfter(t *testing.T) {
	var opened []string
	h, node := newLogtailHandlers(t, func(nodeUUID, ref string) (net.Conn, error) {
		opened = append(opened, nodeUUID+"/"+ref)
		return nil, errors.New("node not connected: " + nodeUUID)
	})
	watch := watchLedgers(t)
	rec := serveInstanceLogs(h, "inst-logs")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body %s", rec.Code, rec.Body)
	}
	if opened, _, _, inside, _ := watch.seen(); opened != 1 || len(inside) != 0 {
		t.Fatalf("ledgers opened %d, sent %v before the refusal; want one handler that sent nothing", opened, inside)
	}
	if !refusalsBeforeWork["GET /api/v1/instances/{uuid}/logs"]["SERVICE_UNAVAILABLE"] {
		t.Fatal("the refusal is not registered for its route")
	}
	watch.reset()
	without := &apiHandlers{d: h.d}
	without.d.NodeStreams = nil
	if rec := serveInstanceLogs(without, "inst-logs"); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"SERVICE_UNAVAILABLE"`) {
		t.Fatalf("without node streams = %d %s, want the 503 refusal", rec.Code, rec.Body)
	}
	if opened, _, _, inside, _ := watch.seen(); opened != 1 || len(inside) != 0 {
		t.Fatalf("without node streams: ledgers opened %d, sent %v", opened, inside)
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After = %q, want 2", got)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q is not JSON: %v", rec.Body, err)
	}
	if body["code"] != "SERVICE_UNAVAILABLE" || body["error"] != "node not connected: "+node.UUID {
		t.Fatalf("body = %v", body)
	}
	if want := []string{node.UUID + "/inst-logs"}; len(opened) != 1 || opened[0] != want[0] {
		t.Fatalf("opened %v, want %v", opened, want)
	}
}

// An unknown instance is not a state that passes: no Retry-After, and the
// agent is never asked.
func TestInstanceLogsUnknownInstanceGivesNoRetryAfter(t *testing.T) {
	h, _ := newLogtailHandlers(t, func(string, string) (net.Conn, error) {
		t.Fatal("an unknown instance must not open a stream")
		return nil, nil
	})
	rec := serveInstanceLogs(h, "no-such-instance")
	if rec.Code != http.StatusNotFound || rec.Header().Get("Retry-After") != "" {
		t.Fatalf("status = %d, Retry-After = %q; want 404 without Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}
}

// A stream that opens answers text/event-stream with each agent line as one
// event, and no Retry-After.
func TestInstanceLogsStreamsTheAgentLines(t *testing.T) {
	h, _ := newLogtailHandlers(t, func(string, string) (net.Conn, error) {
		server, client := net.Pipe()
		go func() {
			_, _ = server.Write([]byte("first\nsecond\n"))
			_ = server.Close()
		}()
		return client, nil
	})
	rec := serveInstanceLogs(h, "inst-logs")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/event-stream" || rec.Header().Get("Retry-After") != "" {
		t.Fatalf("status = %d, headers %v", rec.Code, rec.Header())
	}
	// An agent that writes no end frame (an older one, or a stream cut off)
	// ends with a reason the console may follow again after.
	want := string(pingFrame) + "data: first\n\ndata: second\n\n" +
		"event: end\ndata: " + `{"code":"LOG_STREAM_ENDED","error":"the live log ended without a reason; following again","retry":true}` + "\n\n"
	if got := rec.Body.String(); got != want {
		t.Fatalf("body = %q, want %q", got, want)
	}
}

// agentStream is the agent's side of a logtail stream: what it writes, then
// the end of the stream.
func agentStream(body string) func(string, string) (net.Conn, error) {
	return func(string, string) (net.Conn, error) {
		server, client := net.Pipe()
		go func() {
			_, _ = server.Write([]byte(body))
			_ = server.Close()
		}()
		return client, nil
	}
}

// The agent's end frame becomes the stream's last event: its code and
// parameters, and whether the console follows again, which the server
// decides per code (GWKS-895). Escaped container lines arrive as written.
func TestInstanceLogsEndsWithTheAgentsReason(t *testing.T) {
	frame := func(end proto.LogtailEnd) string {
		var b bytes.Buffer
		if err := proto.WriteLogtailEnd(&b, end); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	var lines bytes.Buffer
	esc := proto.NewLogtailEscaper(&lines)
	_, _ = esc.Write([]byte("ready\n\x1e{\"code\":\"LOG_FOLLOW_BROKEN\"}\n"))
	for _, tc := range []struct {
		end  proto.LogtailEnd
		want string
	}{
		{proto.LogtailEnd{Code: proto.ErrorLogFollowBroken, Runtime: "docker", Restarts: 3},
			`{"code":"LOG_FOLLOW_BROKEN","error":"the docker log reader for the container ended 3 times in a row while the container runs; its log may be damaged, recreate the instance","params":{"restarts":3,"runtime":"docker"},"retry":false}`},
		{proto.LogtailEnd{Code: proto.ErrorLogFollowContainerStopped},
			`{"code":"LOG_FOLLOW_CONTAINER_STOPPED","error":"the instance's container is not running","retry":false}`},
		{proto.LogtailEnd{Code: proto.ErrorLogFollowUnavailable, Runtime: "nerdctl"},
			`{"code":"LOG_FOLLOW_UNAVAILABLE","error":"the container's log could not be opened through nerdctl","params":{"runtime":"nerdctl"},"retry":true}`},
		// A code of a newer agent: shown as it is, followed again.
		{proto.LogtailEnd{Code: proto.ErrorLogFollowNoRuntime},
			`{"code":"LOG_FOLLOW_NO_RUNTIME","error":"the node has no container runtime configured","retry":true}`},
		{proto.LogtailEnd{Code: "LOG_FOLLOW_SOMETHING_NEW"},
			`{"code":"LOG_FOLLOW_SOMETHING_NEW","error":"the log stream ended: LOG_FOLLOW_SOMETHING_NEW","retry":true}`},
	} {
		t.Run(tc.end.Code, func(t *testing.T) {
			h, _ := newLogtailHandlers(t, agentStream(lines.String()+frame(tc.end)))
			rec := serveInstanceLogs(h, "inst-logs")
			want := string(pingFrame) + "data: ready\n\ndata: \x1e{\"code\":\"LOG_FOLLOW_BROKEN\"}\n\n" + "event: end\ndata: " + tc.want + "\n\n"
			if got := rec.Body.String(); got != want {
				t.Fatalf("body\n%q\nwant\n%q", got, want)
			}
		})
	}
}

// A node the server has recorded offline for longer than
// logStreamNodeAwayLimit is not a state that passes by itself: the answer
// names it (NODE_OFFLINE) and carries no Retry-After, so the console stops
// asking and shows the reason. One recorded offline a moment ago (an agent
// restart, a network blip) still gets Retry-After (GWKS-798).
func TestInstanceLogsNodeLongOfflineGivesNoRetryAfter(t *testing.T) {
	h, node := newLogtailHandlers(t, func(nodeUUID, ref string) (net.Conn, error) {
		return nil, errors.New("node not connected: " + nodeUUID)
	})
	if err := h.d.Store.SetNodeState(node.UUID, store.NodeStateOffline); err != nil {
		t.Fatal(err)
	}
	rec := serveInstanceLogs(h, "inst-logs")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "2" {
		t.Fatalf("just offline: status = %d, Retry-After = %q; want 503 with Retry-After 2", rec.Code, rec.Header().Get("Retry-After"))
	}

	long := time.Now().UTC().Add(-logStreamNodeAwayLimit - time.Second)
	if err := h.d.Store.DB().Model(&store.Node{}).Where("uuid = ?", node.UUID).Update("last_seen_at", long).Error; err != nil {
		t.Fatal(err)
	}
	rec = serveInstanceLogs(h, "inst-logs")
	if rec.Code != http.StatusConflict || rec.Header().Get("Retry-After") != "" {
		t.Fatalf("long offline: status = %d, Retry-After = %q; want 409 without Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}
	var body struct {
		Code   string         `json:"code"`
		Error  string         `json:"error"`
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q is not JSON: %v", rec.Body, err)
	}
	if body.Code != "NODE_OFFLINE" || body.Params["node"] != "gpu1" {
		t.Fatalf("body = %+v, want NODE_OFFLINE naming the node", body)
	}

	// The node's row says online again (its agent registered with another
	// member, or is about to here): that passes.
	if err := h.d.Store.SetNodeState(node.UUID, store.NodeStateOnline); err != nil {
		t.Fatal(err)
	}
	if err := h.d.Store.DB().Model(&store.Node{}).Where("uuid = ?", node.UUID).Update("last_seen_at", long).Error; err != nil {
		t.Fatal(err)
	}
	if rec = serveInstanceLogs(h, "inst-logs"); rec.Header().Get("Retry-After") != "2" {
		t.Fatalf("online without a session here: Retry-After = %q, want 2", rec.Header().Get("Retry-After"))
	}
}

// Opening the stream can wait several seconds for the agent. A node that was
// long offline when the request came and registered during that wait is not
// answered as gone: the row is read after the wait, and the answer says to
// ask again.
func TestInstanceLogsNodeBackDuringTheOpenGetsRetryAfter(t *testing.T) {
	var h *apiHandlers
	var node *store.Node
	h, node = newLogtailHandlers(t, func(nodeUUID, ref string) (net.Conn, error) {
		// The agent registers while the open waits, and the open still fails
		// (its data lane is not attached yet).
		if err := h.d.Store.SetNodeState(nodeUUID, store.NodeStateOnline); err != nil {
			t.Error(err)
		}
		return nil, errors.New("data lane unavailable: " + nodeUUID)
	})
	if err := h.d.Store.SetNodeState(node.UUID, store.NodeStateOffline); err != nil {
		t.Fatal(err)
	}
	long := time.Now().UTC().Add(-logStreamNodeAwayLimit - time.Minute)
	if err := h.d.Store.DB().Model(&store.Node{}).Where("uuid = ?", node.UUID).Update("last_seen_at", long).Error; err != nil {
		t.Fatal(err)
	}
	rec := serveInstanceLogs(h, "inst-logs")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "2" {
		t.Fatalf("status = %d, Retry-After = %q, body %s; want 503 with Retry-After 2", rec.Code, rec.Header().Get("Retry-After"), rec.Body)
	}
}

func TestInstanceLogsEmitsKeepalivePingWhileQuiet(t *testing.T) {
	if logStreamKeepalive != 2*time.Second {
		t.Fatalf("logStreamKeepalive = %v, want 2s", logStreamKeepalive)
	}
	old := logStreamKeepalive
	logStreamKeepalive = 20 * time.Millisecond
	defer func() { logStreamKeepalive = old }()

	h, _ := newLogtailHandlers(t, func(string, string) (net.Conn, error) {
		server, client := net.Pipe()
		go func() {
			_, _ = server.Write([]byte("booting\n"))
			time.Sleep(65 * time.Millisecond)
			_ = server.Close()
		}()
		return client, nil
	})
	rec := serveInstanceLogs(h, "inst-logs")
	if rec.Code != http.StatusOK || rec.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatalf("status=%d headers=%v", rec.Code, rec.Header())
	}
	body := rec.Body.String()
	if !strings.HasPrefix(body, string(pingFrame)) {
		t.Fatalf("expected immediate initial keepalive ping on open, got %q", body)
	}
	if !strings.Contains(body, "data: booting\n\n") || strings.Count(body, string(pingFrame)) < 2 {
		t.Fatalf("expected initial + periodic keepalive pings alongside log line, got %q", body)
	}
}
