package api

import (
	"context"
	"encoding/json"
	"net"
	"sync"
	"time"

	"github.com/coder/websocket"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/webterm"
)

// termWriter keeps the bridge's own writes in order. coder/websocket already
// takes a lock per message (one message is never split by another), and that
// lock gives up with its context; this one does not, so a write that must not
// wait behind a pump blocked on a slow browser goes on the connection itself
// (writeTermControl / writeTermServerMsg, with its bound).
type termWriter struct {
	mu sync.Mutex
	c  *websocket.Conn
}

func (tw *termWriter) write(ctx context.Context, typ websocket.MessageType, b []byte) error {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	return tw.c.Write(ctx, typ, b)
}

// bridgeTerminal pumps bytes both ways until one side ends, and reports the
// close reason for the audit record.
func bridgeTerminal(ctx context.Context, c *websocket.Conn, stream net.Conn, sess *webterm.Session, checkAccess func(context.Context) streamAccess, changes <-chan bus.Event) string {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	tw := &termWriter{c: c}

	// Agent to browser.
	agentDone := make(chan string, 1)
	go func() {
		agentDone <- pumpAgentToClient(ctx, tw, stream, sess)
	}()

	// Browser to agent.
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		pumpClientToAgent(ctx, c, stream, sess)
	}()

	// Keep database-backed revocation checks off both the I/O pumps and the
	// bridge select loop: a stalled store read during leader failover must not
	// delay delivering agentDone or closing the terminal WebSocket.
	accessFailed := make(chan streamAccess, 1)
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case _, ok := <-changes:
				if !ok {
					changes = nil
					continue
				}
			case <-ticker.C:
			}
			if ctx.Err() != nil {
				return
			}
			if access := checkAccess(ctx); access != streamAllowed {
				if ctx.Err() != nil {
					return
				}
				accessFailed <- access
				return
			}
		}
	}()

	for {
		select {
		case access := <-accessFailed:
			endForAccess(ctx, c, access)
			return webterm.ReasonClientClosed
		case reason := <-agentDone:
			// A browser close tears down the peer stream too, so the agent pump can
			// observe EOF at the same time as the client reader. Prefer the client
			// cause when both are already complete; otherwise an ordinary tab close
			// is mis-audited as a node/shell disconnect.
			select {
			case <-clientDone:
				return webterm.ReasonClientClosed
			default:
			}
			if reason == webterm.ReasonNodeGone {
				// Said here, before the bridge returns and its context ends:
				// the pump itself must not write after an idle timeout, a
				// revocation or a browser close has ended the session.
				writeTermServerMsg(ctx, c, termServerMsg{Type: "exit", Code: intPtr32(-1), Cause: terminalAgentDisconnected()})
			}
			return reason
		case <-clientDone:
			// The tab closed or the socket broke. Closing the stream ends the agent's
			// pty, which reaps the whole terminal session on the node.
			return webterm.ReasonClientClosed
		case <-sess.Expired():
			// An unattended root shell is the risk this timeout exists for.
			writeTermServerMsg(ctx, c, termServerMsg{
				Type: "exit", Reason: "idle timeout", Code: intPtr32(-1),
			})
			return webterm.ReasonIdleTimeout
		case <-ctx.Done():
			return webterm.ReasonClientClosed
		}
	}
}

// pumpAgentToClient forwards pty output and control frames to the browser.
func pumpAgentToClient(ctx context.Context, tw *termWriter, stream net.Conn, sess *webterm.Session) string {
	fr := proto.NewTermFrameReader(stream)
	for {
		f, err := fr.Next()
		if err != nil {
			// The agent ends every session it runs with an exit frame (the
			// shell's, or a setup failure's); a stream that ends without one
			// was cut under the shell: the agent's connection to this member
			// ended (bridgeTerminal tells the browser), or this side closed
			// it (the bridge already returned and nothing more is said).
			return webterm.ReasonNodeGone
		}
		switch f.Type {
		case proto.TermData:
			sess.AddOut(len(f.Payload))
			if err := tw.write(ctx, websocket.MessageBinary, f.Payload); err != nil {
				return webterm.ReasonClientClosed
			}
		case proto.TermInfo:
			var info proto.TermSessionInfo
			if json.Unmarshal(f.Payload, &info) != nil {
				continue
			}
			uid := info.UID
			// Agents run as root under systemd but as the installing user via the
			// nohup fallback, so the UI states what the shell actually is instead
			// of assuming.
			writeTermMsg(ctx, tw, termServerMsg{
				Type: "info", User: info.User, UID: &uid,
				Shell: info.Shell, Cwd: info.Cwd, Host: info.Host,
			})
		case proto.TermExit:
			code, reason, err := proto.DecodeExit(f.Payload)
			if err != nil {
				return webterm.ReasonShellExited
			}
			msg := termServerMsg{Type: "exit", Code: &code, Reason: reason}
			if reason == proto.TermExitInputFailed {
				msg.Reason, msg.Cause = "", terminalInputFailed()
				writeTermMsg(ctx, tw, msg)
				return webterm.ReasonInputFailed
			}
			writeTermMsg(ctx, tw, msg)
			return webterm.ReasonShellExited
		default:
			// Ignore unknown frame types so a newer agent stays compatible.
		}
	}
}

// pumpClientToAgent forwards keystrokes, resize requests and keepalive pings.
func pumpClientToAgent(ctx context.Context, c *websocket.Conn, stream net.Conn, sess *webterm.Session) {
	for {
		typ, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		switch typ {
		case websocket.MessageBinary:
			// Only operator input refreshes the idle deadline. Keying it on output
			// would let `watch nvidia-smi` hold a root shell open forever.
			sess.Touch()
			sess.AddIn(len(data))
			if err := proto.WriteTermData(stream, data); err != nil {
				return
			}
		case websocket.MessageText:
			var msg termClientMsg
			if json.Unmarshal(data, &msg) != nil {
				continue
			}
			switch msg.Type {
			case "ping":
				// Keepalive from the browser: reply directly on the socket with
				// a bounded wait, without refreshing the idle deadline (only
				// operator input counts) and without touching the agent stream.
				if err := writeTermControl(ctx, c, termServerMsg{Type: "pong"}); err != nil {
					return
				}
			case "resize":
				// A resize is the browser reporting geometry, not the operator working,
				// so it does not refresh the idle deadline.
				if err := proto.WriteTermFrame(stream, proto.TermResize, proto.EncodeResize(msg.Rows, msg.Cols)); err != nil {
					return
				}
			}
		}
	}
}

func writeTermMsg(ctx context.Context, tw *termWriter, msg termServerMsg) {
	b, err := json.Marshal(msg)
	if err != nil {
		return
	}
	_ = tw.write(ctx, websocket.MessageText, b)
}

// writeTermControl writes one bounded control message on the connection itself.
func writeTermControl(ctx context.Context, c *websocket.Conn, msg termServerMsg) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return c.Write(ctx, websocket.MessageText, b)
}

// writeTermServerMsg writes one control message on a connection with no shared
// writer yet (before or instead of the pumps).
func writeTermServerMsg(ctx context.Context, c *websocket.Conn, msg termServerMsg) {
	_ = writeTermControl(ctx, c, msg)
}
