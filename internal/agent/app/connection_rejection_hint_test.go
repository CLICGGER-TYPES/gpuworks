package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/proto"
)

// A refused node token is the one rejection an operator on the host has to
// act on: the log names the remedies. A growth refusal says nothing on the
// host needs to change. The other reasons resolve by themselves (a new
// control session, an upgrade) and carry no step.
func TestRejectionNextStepNamesTheRemedyForAnUnknownNodeToken(t *testing.T) {
	next := rejectionNextStep(proto.RejectBadToken)
	for _, want := range []string{"node token", "gpuworks-agent uninstall", "install command", "another agent"} {
		if !strings.Contains(next, want) {
			t.Fatalf("next step %q does not mention %q", next, want)
		}
	}
	// The reason is the same while the server is read-only or locked, so the
	// step speaks of new nodes, not of growth.
	if next := rejectionNextStep(proto.RejectGrowthRefused); !strings.Contains(next, "currently refuses new nodes") || !strings.Contains(next, "nothing needs to change on this host") || strings.Contains(next, "growth") {
		t.Fatalf("growth refusal next step = %q", next)
	}
	for _, reason := range []string{proto.RejectStaleSession, proto.RejectProtoMismatch, "transport", ""} {
		if got := rejectionNextStep(reason); got != "" {
			t.Fatalf("reason %q carries a next step: %q", reason, got)
		}
	}
}

// The remedy has to be on the line the agent logs when a real server refuses
// its node token, and nowhere else: a server that refuses the handshake with
// bad_token, through the connection the agent runs, ends in one error line
// that names the reason and the next step. The token and the server's own
// detail are not on it.
func TestARefusedNodeTokenLogsItsRemedy(t *testing.T) {
	c, rejected := refusedConnection(t, proto.Reject{Reason: proto.RejectBadToken, Detail: "detail-from-the-server"})
	if rejected.Reason != proto.RejectBadToken {
		t.Fatalf("rejected for %q, want the server's refusal of the node token", rejected.Reason)
	}

	var out bytes.Buffer
	logConnectionFailure(slog.New(slog.NewTextHandler(&out, nil)), c, rejected)
	line := out.String()
	if strings.Count(line, "\n") != 1 || !strings.Contains(line, "level=ERROR") || !strings.Contains(line, "reason=bad_token") {
		t.Fatalf("log = %q, want one error line naming the reason", line)
	}
	if !strings.Contains(line, "next=") || !strings.Contains(line, rejectionNextStep(proto.RejectBadToken)) {
		t.Fatalf("log = %q, want the next step on the refusal's own line", line)
	}
	for _, private := range []string{"the-node-token", "detail-from-the-server"} {
		if strings.Contains(line, private) {
			t.Fatalf("log carries %q: %s", private, line)
		}
	}

	// A connection that merely ended is not a refusal and names no step.
	out.Reset()
	logConnectionFailure(slog.New(slog.NewTextHandler(&out, nil)), c, nil)
	if strings.Contains(out.String(), "next=") || !strings.Contains(out.String(), "level=WARN") {
		t.Fatalf("ended connection log = %q", out.String())
	}
}

// A node that has never joined, refused because the server refuses growth,
// logs the reason, the limit's code and that nothing on the host needs to
// change: the agent keeps trying and joins once the limit lifts. The
// server's own text is not on the line.
func TestAGrowthRefusalLogsItsCodeAndThatTheAgentWaits(t *testing.T) {
	c, rejected := refusedConnection(t, proto.Reject{Reason: proto.RejectGrowthRefused, Code: "FAKE_OVER_QUOTA", Detail: "detail-from-the-server"})
	if rejected.Reason != proto.RejectGrowthRefused || rejected.Code != "FAKE_OVER_QUOTA" {
		t.Fatalf("rejected = %+v, want the growth refusal with its code", rejected)
	}
	var out bytes.Buffer
	logConnectionFailure(slog.New(slog.NewTextHandler(&out, nil)), c, rejected)
	line := out.String()
	for _, want := range []string{"level=ERROR", "reason=growth_refused", "code=FAKE_OVER_QUOTA", "joins once an administrator lifts the limit"} {
		if !strings.Contains(line, want) {
			t.Fatalf("log = %q, want %q on it", line, want)
		}
	}
	for _, private := range []string{"the-node-token", "detail-from-the-server"} {
		if strings.Contains(line, private) {
			t.Fatalf("log carries %q: %s", private, line)
		}
	}
	// A code that is not one of the server's is not logged as sent.
	out.Reset()
	logConnectionFailure(slog.New(slog.NewTextHandler(&out, nil)), c, &conn.RejectError{Reason: proto.RejectGrowthRefused, Code: "<script>"})
	if !strings.Contains(out.String(), "code=other") {
		t.Fatalf("log = %q, want the foreign code logged as other", out.String())
	}
}

// refusedConnection runs a connection against a server that refuses the
// handshake with reject, as the hub does, and returns it with the refusal.
func refusedConnection(t *testing.T, reject proto.Reject) (*conn.Conn, *conn.RejectError) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer ws.CloseNow()
		session, err := yamux.Server(websocket.NetConn(context.Background(), ws, websocket.MessageBinary), yamux.DefaultConfig(), nil)
		if err != nil {
			return
		}
		defer session.Close()
		stream, err := session.AcceptStream()
		if err != nil {
			return
		}
		defer stream.Close()
		reader := bufio.NewReader(stream)
		_, _ = reader.ReadString('\n') // the stream's kind
		var hello proto.Envelope
		_ = json.NewDecoder(reader).Decode(&hello)
		body, _ := json.Marshal(reject)
		_ = json.NewEncoder(stream).Encode(proto.Envelope{T: proto.TReject, D: body})
		_, _ = io.Copy(io.Discard, reader)
	}))
	t.Cleanup(server.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c := conn.New(conn.Credentials{ServerURL: server.URL, NodeUUID: "refused-node", NodeToken: "the-node-token"}, nil, nil, gpu.NoAccelerator{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var rejected *conn.RejectError
	if err := c.Run(ctx); !errors.As(err, &rejected) {
		t.Fatalf("run = %v, want the server's refusal", err)
	}
	return c, rejected
}
