//go:build linux && dqlite

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// A leader whose database stalls for longer than the election timeout hands
// the leadership to a voting member whose own record is clean
// (docs/adr/0125-storage-stalls-against-the-election-timeout.md, decision 9).
// It asks each one over the member route; the member reached answers from
// its own storage stall window, whether or not it leads, and reads no
// database.

// memberStallsPath is the member route's question "when did your database
// last stall for longer than the election timeout".
const memberStallsPath = memberRoutePrefix + "stalls"

// memberStallsAnswer is the answer's body. Stalled is false when the
// member's window has counted no such stall since its server started;
// SinceMS is then 0. Unobserved is true while the member's stall window is
// still excluding records (startup before its first countable interval, or
// upgrade grace) and omitted when false for wire compatibility. A duration,
// not an instant: the members' clocks need not agree.
type memberStallsAnswer struct {
	Stalled    bool  `json:"stalled"`
	SinceMS    int64 `json:"since_ms"`
	Unobserved bool  `json:"unobserved,omitempty"`
}

// serveStalls answers a peer the stall question.
func (f *memberForward) serveStalls(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var status cluster.PeerStalls
	switch {
	case f.stallStatus != nil:
		status = f.stallStatus()
	case f.sinceStall != nil:
		status.Since, status.Stalled = f.sinceStall()
	default:
		status = cluster.StallHandoverStatus()
	}
	answer := memberStallsAnswer{Stalled: status.Stalled, Unobserved: status.Unobserved}
	if status.Stalled {
		answer.SinceMS = status.Since.Milliseconds()
	}
	body, err := json.Marshal(answer)
	if err != nil {
		http.Error(w, "storage stalls unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(append(body, '\n'))
}

// askStalls puts the stall question to member. A member whose program does
// not know the question answers 404: cluster.ErrStallsQuestionUnknown.
func (f *memberForward) askStalls(ctx context.Context, member uint64) (cluster.PeerStalls, error) {
	f.mu.Lock()
	address := f.routes[member]
	configured := f.peerTLS != nil
	f.mu.Unlock()
	if !configured {
		return cluster.PeerStalls{}, ErrMemberRouteNotReady
	}
	proxy := f.proxyTo(member)
	if proxy == nil || address == "" {
		return cluster.PeerStalls{}, fmt.Errorf("%w: member %d has no route", ErrMemberUnreachable, member)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+address+memberStallsPath, nil)
	if err != nil {
		return cluster.PeerStalls{}, err
	}
	resp, err := proxy.Transport.RoundTrip(req)
	if err != nil {
		return cluster.PeerStalls{}, fmt.Errorf("%w: member %d: %v", ErrMemberUnreachable, member, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512))
	if err != nil {
		return cluster.PeerStalls{}, fmt.Errorf("%w: member %d: %v", ErrMemberUnreachable, member, err)
	}
	return readStallsAnswer(member, resp.StatusCode, body)
}

// readStallsAnswer reads one member's answer to the stall question.
func readStallsAnswer(member uint64, status int, body []byte) (cluster.PeerStalls, error) {
	switch {
	case status == http.StatusNotFound:
		return cluster.PeerStalls{}, cluster.ErrStallsQuestionUnknown
	case status != http.StatusOK:
		return cluster.PeerStalls{}, fmt.Errorf("%w: member %d answered %d", ErrMemberUnreachable, member, status)
	}
	var answer memberStallsAnswer
	if err := json.Unmarshal(body, &answer); err != nil || answer.SinceMS < 0 {
		return cluster.PeerStalls{}, fmt.Errorf("member %d gave no readable stall answer", member)
	}
	return cluster.PeerStalls{Stalled: answer.Stalled, Since: time.Duration(answer.SinceMS) * time.Millisecond, Unobserved: answer.Unobserved}, nil
}

// askStalls asks over the member route of the generation serving now.
func (m *memberRoute) askStalls(ctx context.Context, member uint64) (cluster.PeerStalls, error) {
	if m == nil {
		return cluster.PeerStalls{}, ErrMemberRouteNotReady
	}
	forward := m.current.Load()
	if forward == nil {
		return cluster.PeerStalls{}, ErrMemberRouteNotReady
	}
	return forward.askStalls(ctx, member)
}

// startStallHandover hands this member's leader stalls to a handover of the
// leadership until ctx ends or the returned function is called. A store
// without a database node of its own has nothing to hand over.
func (r *memberRuntime) startStallHandover(ctx context.Context, a *App) (stop func()) {
	node, ok := a.store.DatabaseHandoverNode()
	if !ok || r.route == nil {
		return func() {}
	}
	return cluster.StartStallHandover(ctx, node, r.route.askStalls, func() *slog.Logger {
		if a.log != nil {
			return a.log
		}
		return slog.Default()
	})
}
