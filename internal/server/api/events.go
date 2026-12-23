package api

import (
	"encoding/json"
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// streamConnectedEvent is the initial node event payload sent when /api/v1/events
// opens. On a single server MemoryScope is omitted so the wire payload stays
// {"reason":"connected"}. LeaderChange says why the leadership moved here.
type streamConnectedEvent struct {
	Reason string `json:"reason"`
	dto.MemoryScope
	LeaderChange *dto.LeaderChange `json:"leader_change,omitempty"`
}

// streamEndEvent is the terminal "end" SSE payload sent when /api/v1/events
// closes proactively so clients reconnect and resync cleanly.
type streamEndEvent struct {
	Code  string `json:"code"`
	Error string `json:"error"`
	Retry bool   `json:"retry"`
}

const eventStreamLeaderLostFallback = "this control-plane member is no longer the leader; reconnect to follow live updates"

// nodeStatusWindow bounds how often one stream forwards routine node status
// reports. Every agent reports once a minute, so a thousand nodes would
// otherwise make each open page refetch its lists many times a second; the
// first report in a window goes out at once and the rest collapse into one
// event at the window's end. Other node changes are never held back.
var nodeStatusWindow = 5 * time.Second

// streamAuthRecheck is how often an open stream re-checks its login for what
// no bus event announces: a login that expires, and one revoked by another
// process (reset-password). Revocations made through this server's store are
// announced and cut the stream before its next event.
var streamAuthRecheck = time.Second

// streamKeepalive is how often an open stream sends a ping event. The console
// treats a stream that has delivered no frame for about two of these as dead
// and reconnects at once: a connection that hangs without a reset, as after
// the control-plane address moves to another member, otherwise stays silent
// until TCP gives up. The ping is a named event, not an SSE comment, because
// an EventSource never shows comments to the page.
var streamKeepalive = 2 * time.Second

// pingFrame is the keepalive on the wire. Its data is an empty object like
// every other event's, so a client that parses each event's data as JSON
// reads it too.
var pingFrame = []byte("event: ping\ndata: {}\n\n")

// events streams change notifications to the UI over Server-Sent Events.
// The UI re-fetches affected resources on each event (events carry no payload),
// which keeps the stream tiny and the client logic idempotent.
func (a *apiHandlers) events(w http.ResponseWriter, r *http.Request) {
	// The sign-in the route's check read as the request came in; the clock
	// below checks it again while the stream is open, and only ends the
	// stream (ADR 0147 decision 3 B: nothing in the handler may answer a
	// failed check after the ledger opened).
	viewer, ok := a.requestIdentity(w, r)
	if !ok {
		return
	}
	var leaderLost <-chan struct{}
	if a.d.Health.WatchLeaderStream != nil {
		var leading bool
		leaderLost, leading = a.d.Health.WatchLeaderStream()
		if !leading {
			writeErr(w, http.StatusServiceUnavailable, messages.Retryable(
				messages.ErrorClusterLeaderChanging, time.Second, nil, eventStreamLeaderLostFallback,
			).Because("not_the_leader"))
			return
		}
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, errStreamingUnsupported)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	// A buffering reverse proxy would hold the pings back and the console
	// would take the stream for dead.
	w.Header().Set("X-Accel-Buffering", "no")

	// Who the caller is decides which rows an event may name to it. The
	// login checks below read it again, so a role or a restriction changed
	// while the stream is open counts from the next check.
	caller := streamCallerOf(viewer.claims)
	sub := a.d.Bus.Subscribe(128) // all topics
	defer sub.Close()

	// Prime the client so it does an initial fetch on connect, and show it at
	// once that this stream sends keepalives (the console only watches for
	// silence on a stream that has sent a ping).
	writeSSE(w, "node", streamConnectedEvent{Reason: "connected", MemoryScope: a.memoryScope(), LeaderChange: a.leaderChange(viewer.claims)})
	_, _ = w.Write(pingFrame)
	fl.Flush()

	ticker := time.NewTicker(streamKeepalive)
	defer ticker.Stop()
	authTicker := time.NewTicker(streamAuthRecheck)
	defer authTicker.Stop()
	var lastStatus time.Time
	var statusFlush <-chan time.Time

	for {
		select {
		case <-r.Context().Done():
			return
		case <-leaderLost:
			writeSSE(w, "end", streamEndEvent{
				Code:  messages.ErrorClusterLeaderChanging,
				Error: eventStreamLeaderLostFallback,
				Retry: true,
			})
			fl.Flush()
			return
		case <-authTicker.C:
			// The clock catches what no event here announces: a login
			// that expires, and one revoked by another process (reset-password).
			claims, ok := a.managementStreamClaims(r, auth.NoAction)
			if !ok {
				return
			}
			caller = streamCallerOf(claims)
		case ev := <-sub.C():
			// Only a change to a login can revoke this one: re-reading it
			// for every other change made the session table's read rate the
			// fleet's change rate times the open consoles.
			if ev.Topic == "management-session" {
				claims, ok := a.managementStreamClaims(r, auth.NoAction)
				if !ok {
					return
				}
				caller = streamCallerOf(claims)
				continue
			}
			if ev.Topic == "node" && ev.Reason == store.NodeChangeStatus {
				if statusFlush != nil {
					continue
				}
				if wait := nodeStatusWindow - time.Since(lastStatus); wait > 0 {
					statusFlush = time.After(wait)
					continue
				}
				lastStatus = time.Now().UTC()
			}
			ev, ok := tenantStreamEvent(caller, ev)
			if !ok {
				continue
			}
			writeSSE(w, ev.Topic, map[string]string{"key": ev.Key, "reason": ev.Reason})
			fl.Flush()
		case <-statusFlush:
			// The held reports name several nodes; the event carries none.
			statusFlush = nil
			lastStatus = time.Now().UTC()
			writeSSE(w, "node", map[string]string{"key": "", "reason": store.NodeChangeStatus})
			fl.Flush()
		case <-ticker.C:
			// One write and one flush per tick: nothing here reads the store.
			_, _ = w.Write(pingFrame)
			fl.Flush()
		}
	}
}

func writeSSE(w http.ResponseWriter, event string, data any) {
	b, _ := json.Marshal(data)
	_, _ = w.Write([]byte("event: " + event + "\ndata: "))
	_, _ = w.Write(b)
	_, _ = w.Write([]byte("\n\n"))
}
