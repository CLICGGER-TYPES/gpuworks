//go:build linux && dqlite

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"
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
	status, body, err := f.call(ctx, member, http.MethodGet, memberStallsPath, nil, nil, 512)
	if err != nil {
		return cluster.PeerStalls{}, err
	}
	return readStallsAnswer(member, status, body)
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
	forward, err := m.serving()
	if err != nil {
		return cluster.PeerStalls{}, err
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
	node.Changes.TellThrough(r.route.tellHandover)
	r.changes.Store(node.Changes)
	return cluster.StartStallHandover(ctx, node, r.route.askStalls, a.logger)
}

// tellHandover delivers the note of a leadership handover to member, or to
// every other member this one has a route to when member is 0
// (cluster.LeaderChanges).
func (m *memberRoute) tellHandover(ctx context.Context, member uint64, note []byte) error {
	forward, err := m.serving()
	if err != nil {
		return err
	}
	members := []uint64{member}
	if member == 0 {
		forward.mu.Lock()
		members = slices.DeleteFunc(slices.Collect(maps.Keys(forward.routes)), func(id uint64) bool { return id == forward.id })
		forward.mu.Unlock()
	}
	errs := make([]error, len(members))
	var wg sync.WaitGroup
	for i, id := range members {
		wg.Go(func() { _, errs[i] = forward.ask(ctx, id, cluster.HandoverNoteName, note) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// ownHandoverNoteAnswerer takes the notes the other members send.
func (a *App) ownHandoverNoteAnswerer(name string) MemberAnswerer {
	node, ok := a.store.DatabaseHandoverNode()
	if name != cluster.HandoverNoteName || !ok {
		return nil
	}
	return func(_ context.Context, note []byte) ([]byte, error) { return nil, node.Changes.Noted(note) }
}
