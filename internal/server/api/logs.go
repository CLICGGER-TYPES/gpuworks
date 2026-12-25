package api

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// instanceLogs streams an instance's container logs to the browser over SSE,
// sourced from the agent's logtail yamux stream via the hub.
func (a *apiHandlers) instanceLogs(w http.ResponseWriter, r *http.Request) {
	uuid := chi.URLParam(r, "uuid")
	inst, err := a.inTenant(r).InstanceByUUID(uuid)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	node, err := a.d.Store.NodeByID(inst.NodeID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if a.d.NodeStreams == nil {
		writeErr(w, http.StatusServiceUnavailable, unavailable(errNoLogtail))
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, errStreamingUnsupported)
		return
	}

	conn, err := a.d.NodeStreams.OpenLogtail(r.Context(), node.UUID, uuid)
	if err != nil {
		// The open can wait several seconds for the agent's data lane: the
		// node's row is read after it, so an agent that registered meanwhile
		// is not answered as one long gone.
		if fresh, readErr := a.d.Store.NodeByID(inst.NodeID); readErr == nil {
			node = fresh
		}
		if nodeAwayForLong(node, time.Now().UTC()) {
			// Not a state that passes by itself: no Retry-After, so the
			// console stops asking and shows the reason.
			name := nodeDisplayName(node)
			writeProductError(w, http.StatusConflict, ErrorNodeOffline, "node "+name+" is offline", map[string]any{"node": name})
			return
		}
		// The node's agent is away or its data lane is not attached yet:
		// both pass by themselves, so the console asks again after
		// Retry-After instead of giving up (an agent reconnects within
		// seconds of a member or network event). Nothing was sent to the
		// node: a refusal (ADR 0147 decision 2), with the code it had.
		writeErr(w, http.StatusServiceUnavailable, logStreamRefusal(err))
		return
	}
	defer conn.Close()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	// Flush headers and an initial keepalive ping at once (matching events.go)
	// so the console sees the stream open immediately even for quiet containers
	// and arms its silence watchdog without a blind window.
	if _, err := w.Write(pingFrame); err != nil {
		return
	}
	fl.Flush()

	// One helper goroutine watches both client disconnect (closing conn to
	// unblock sc.Scan) and periodic keepalive pings while the container is quiet.
	// writeMu serializes writes and flushes; waiting for watcherDone before
	// returning guarantees no write happens after the handler exits.
	var writeMu sync.Mutex
	var writeClosed bool
	done := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		ticker := time.NewTicker(logStreamKeepalive)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				_ = conn.Close()
				return
			case <-done:
				return
			case <-ticker.C:
				writeMu.Lock()
				if writeClosed || r.Context().Err() != nil {
					writeMu.Unlock()
					return
				}
				_, err := w.Write(pingFrame)
				if err == nil {
					fl.Flush()
				}
				writeMu.Unlock()
				if err != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()
	defer func() {
		writeMu.Lock()
		writeClosed = true
		writeMu.Unlock()
		close(done)
		<-watcherDone
	}()

	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		text, end := proto.ReadLogtailLine(sc.Text())
		writeMu.Lock()
		if end != nil {
			_ = writeSSELogEnd(w, logStreamEndOf(end))
			fl.Flush()
			writeMu.Unlock()
			return
		}
		err := writeSSELogLine(w, text)
		if err == nil {
			fl.Flush()
		}
		writeMu.Unlock()
		if err != nil {
			return
		}
	}
	if r.Context().Err() != nil {
		return // the browser left; nobody reads an end
	}
	// The stream ended without the agent saying why: an agent older than
	// proto.CapLogtailEnd, or the stream was cut (the agent's connection).
	writeMu.Lock()
	_ = writeSSELogEnd(w, logStreamEnd{Code: ErrorLogStreamEnded, Error: logStreamEndedFallback, Retry: true})
	fl.Flush()
	writeMu.Unlock()
}

// logStreamEnd is the data of a live log stream's last SSE event (event
// "end"): why it ended, as a code with parameters, and whether the console
// follows the instance again. The server decides that per code, so the
// console makes no judgement of its own.
type logStreamEnd struct {
	Code   string         `json:"code"`
	Error  string         `json:"error"`
	Params map[string]any `json:"params,omitempty"`
	Retry  bool           `json:"retry"`
}

// logStreamEndedFallback is the English text of ErrorLogStreamEnded.
const logStreamEndedFallback = "the live log ended without a reason; following again"

// logStreamEndOf turns the agent's end frame into the console's end event.
// Following again cannot help a container that is not running, or one whose
// runtime log reader keeps ending (the reason says what does); an agent
// that could not open the log, or a code this server does not know, may do
// better on the next try.
func logStreamEndOf(end *proto.LogtailEnd) logStreamEnd {
	out := logStreamEnd{Code: end.Code, Error: end.Error(), Retry: true}
	params := map[string]any{}
	switch end.Code {
	case proto.ErrorLogFollowContainerStopped:
		out.Retry = false
	case proto.ErrorLogFollowBroken:
		out.Retry = false
		params["runtime"], params["restarts"] = end.Runtime, end.Restarts
	case proto.ErrorLogFollowUnavailable:
		params["runtime"] = end.Runtime
	}
	if len(params) > 0 {
		out.Params = params
	}
	return out
}

func writeSSELogEnd(w io.Writer, end logStreamEnd) error {
	raw, err := json.Marshal(end)
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, "event: end\ndata: "+string(raw)+"\n\n")
	return err
}

// writeSSELogLine writes a log line as a plain-text SSE event. Log lines used
// to be JSON-marshaled here, which made the browser display quotes and escaped
// control characters (for example, "\\u001b") instead of the original line.
// Prefix every physical line with data: so this remains valid SSE even if a
// custom runtime returns an embedded newline.
func writeSSELogLine(w io.Writer, line string) error {
	// A carriage return is a line terminator in the SSE grammar. Drop it rather
	// than allowing progress-bar output to split one event unexpectedly.
	line = strings.ReplaceAll(line, "\r", "")
	for _, part := range strings.Split(line, "\n") {
		if _, err := io.WriteString(w, "data: "+part+"\n"); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "\n")
	return err
}

type staticErr string

func (e staticErr) Error() string { return string(e) }

const errNoLogtail = staticErr("log streaming not available")

// logStreamNodeAwayLimit is how long a node may have been recorded offline
// before a live log stream that cannot reach its agent stops being answered
// with Retry-After. An agent that restarts, or reconnects after a member or
// network event, is back well within it.
const logStreamNodeAwayLimit = 2 * time.Minute

// nodeAwayForLong reports a node whose row has said offline for longer than
// logStreamNodeAwayLimit (the offline write stamps last_seen_at). A row that
// says online has an agent connected to some member, or about to be.
func nodeAwayForLong(node *store.Node, now time.Time) bool {
	return node.State == store.NodeStateOffline && (node.LastSeenAt == nil || now.Sub(*node.LastSeenAt) > logStreamNodeAwayLimit)
}

// logStreamKeepalive is how often an open live log stream sends a named ping
// event so the console's silence watchdog detects a hung connection within
// seconds even when the container is quiet.
var logStreamKeepalive = 2 * time.Second

// logStreamRetryAfter is the Retry-After of a live log stream that could not
// reach the node's agent.
const logStreamRetryAfter = 2 * time.Second

// logStreamRefusal is the refusal of a log stream the node's agent could not
// be asked for: the code err carries, SERVICE_UNAVAILABLE when it has none,
// retryable after logStreamRetryAfter. A refusal err already is answers as
// itself.
func logStreamRefusal(err error) error {
	var refusal *messages.Refusal
	if errors.As(err, &refusal) {
		return err
	}
	code, params := messages.HTTPErrorCode(http.StatusServiceUnavailable, err)
	return messages.Retryable(code, logStreamRetryAfter, params, err.Error()).Wrapping(err)
}
