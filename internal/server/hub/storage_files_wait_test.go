package hub

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// registeredDualLaneSession registers a session with sessionID set and no data
// lane attached yet (DataLaneState == "none"), as happens right after a leader
// change when the agent's ctrl session connects before its data lane attaches.
func registeredDualLaneSession(t *testing.T, h *Hub, uuid, sessionID string) *Session {
	t.Helper()
	sess := dualLaneSession(t, h, uuid)
	sess.sessionID = sessionID
	registerForTest(t, h, sess)
	return sess
}

// A dual-lane session whose ctrl connection is online before its data lane
// attaches waits for the data lane within the hub's reattach budget and opens
// the download over the data lane, never falling back to ctrl (GWKS-1211).
func TestStorageDownloadWaitsForDualLaneAttach(t *testing.T) {
	h := newTestHub(t)
	uuid, _ := newTestNode(t, h.store)
	sess := registeredDualLaneSession(t, h, uuid, "dual-session-1")
	parked := parkSignal(t, h)

	type result struct {
		head proto.StorageDownloadHead
		body io.ReadCloser
		err  error
	}
	done := make(chan result, 1)
	go func() {
		head, body, err := h.OpenStorageDownload(context.Background(), uuid, proto.StreamHeader{StorageID: 1, Rel: "files/weights.bin"})
		done <- result{head, body, err}
	}()
	parked(waitSiteDataLane)

	data, agent := yamuxPairData(t)
	agentDone := fakeStorageAgent(t, agent, func(hdr proto.StreamHeader, _ *bufio.Reader, s *yamux.Stream) {
		if hdr.Kind != proto.StreamStorageDownload || hdr.StorageID != 1 || hdr.Rel != "files/weights.bin" {
			t.Errorf("header = %+v", hdr)
		}
		writeLine(t, s, proto.StorageDownloadHead{Size: 7, Name: "weights.bin"})
		_, _ = io.WriteString(s, "payload")
		_ = s.Close()
	})
	sess.attachData(data)

	select {
	case r := <-done:
		if r.err != nil || r.body == nil || r.head.Size != 7 || r.head.Name != "weights.bin" {
			t.Fatalf("download = (%+v, %v, %v)", r.head, r.body, r.err)
		}
		got, err := io.ReadAll(r.body)
		_ = r.body.Close()
		if err != nil || string(got) != "payload" {
			t.Fatalf("body = %q err = %v", got, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("OpenStorageDownload did not wake after data lane attached")
	}
	waitDone(t, agentDone)
	if got := sess.CtrlDataPlaneStreamCount(); got != 0 {
		t.Fatalf("ctrl data-plane streams = %d, want 0 (never fall back to ctrl)", got)
	}
}

// A detached data lane waits for reattachment before uploading and never falls
// back to ctrl.
func TestStorageUploadWaitsForDetachedDataLaneReattach(t *testing.T) {
	h := newTestHub(t)
	uuid, _ := newTestNode(t, h.store)
	sess := detachedSession(t, h, uuid)
	parked := parkSignal(t, h)

	type result struct {
		status proto.StorageFilesStatus
		err    error
	}
	done := make(chan result, 1)
	go func() {
		status, err := h.UploadStorageFile(context.Background(), uuid, proto.StreamHeader{StorageID: 2, Rel: "files/a.bin", Size: 5}, strings.NewReader("hello"))
		done <- result{status, err}
	}()
	parked(waitSiteDataLane)

	data, agent := yamuxPairData(t)
	agentDone := fakeStorageAgent(t, agent, func(hdr proto.StreamHeader, r *bufio.Reader, s *yamux.Stream) {
		defer s.Close()
		got, err := io.ReadAll(r)
		if err != nil || string(got) != "hello" {
			t.Errorf("agent read %q err=%v", got, err)
		}
		writeLine(t, s, proto.StorageFilesStatus{State: proto.StorageFilesDone, Bytes: int64(len(got)), Files: 1})
	})
	sess.attachData(data)

	select {
	case r := <-done:
		if r.err != nil || r.status.State != proto.StorageFilesDone || r.status.Bytes != 5 {
			t.Fatalf("upload = (%+v, %v)", r.status, r.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("UploadStorageFile did not wake after data lane reattached")
	}
	waitDone(t, agentDone)
	if got := sess.CtrlDataPlaneStreamCount(); got != 0 {
		t.Fatalf("ctrl data-plane streams = %d, want 0", got)
	}
}

// When the ctrl session being waited on closes and the agent registers a
// replacement dual-lane session, AwaitDataLane follows to the replacement
// session and returns once its data lane attaches.
func TestStorageAwaitDataLaneFollowsSessionReplacement(t *testing.T) {
	h := newTestHub(t)
	uuid, _ := newTestNode(t, h.store)
	old := registeredDualLaneSession(t, h, uuid, "old-session")
	parked := parkSignal(t, h)

	done := make(chan error, 1)
	go func() {
		done <- h.AwaitDataLane(context.Background(), uuid)
	}()
	parked(waitSiteDataLane)

	h.deregister(old)
	old.End(retireSessionClosed)
	parked(waitSiteSession)

	replacement := registeredDualLaneSession(t, h, uuid, "new-session")
	parked(waitSiteDataLane)

	data, _ := yamuxPairData(t)
	replacement.attachData(data)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("AwaitDataLane across replacement = %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("AwaitDataLane did not follow session replacement")
	}
}

// AwaitDataLane is bounded by the hub's wait budget, the caller's context, and
// StopSessions.
func TestStorageAwaitDataLaneBudgetCancelAndStop(t *testing.T) {
	h := newTestHub(t)
	uuid, _ := newTestNode(t, h.store)
	h.waits.tunnelBudget = 120 * time.Millisecond
	sess := registeredDualLaneSession(t, h, uuid, "budget-session")

	start := time.Now()
	err := h.AwaitDataLane(context.Background(), uuid)
	elapsed := time.Since(start)
	if !errors.Is(err, ErrDataLaneUnavailable) {
		t.Fatalf("budget err = %v, want ErrDataLaneUnavailable", err)
	}
	if elapsed < h.waits.tunnelBudget || elapsed > 2*time.Second {
		t.Fatalf("wait took %v, want ~%v", elapsed, h.waits.tunnelBudget)
	}
	if sess.CtrlDataPlaneStreamCount() != 0 {
		t.Fatal("budget expiry must never fall back to ctrl")
	}

	// Shorter caller deadline cuts the wait short with the caller's error.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start = time.Now()
	if err := h.AwaitDataLane(ctx, uuid); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ctx deadline err = %v, want context.DeadlineExceeded", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("caller deadline did not cut the wait short")
	}

	// StopSessions wakes a parked waiter immediately and marks the failure as
	// retryable data-lane unavailability rather than offline.
	h.waits.tunnelBudget = 5 * time.Second
	parked := parkSignal(t, h)
	done := make(chan error, 1)
	go func() {
		done <- h.AwaitDataLane(context.Background(), uuid)
	}()
	parked(waitSiteDataLane)
	stopStart := time.Now()
	h.StopSessions()
	if time.Since(stopStart) > time.Second {
		t.Fatal("StopSessions blocked on AwaitDataLane")
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrDataLaneUnavailable) || !errors.Is(err, errSessionsStopped) {
			t.Fatalf("StopSessions err = %v, want ErrDataLaneUnavailable wrapping errSessionsStopped", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("AwaitDataLane did not exit on StopSessions")
	}
}

// After a cluster majority outage (e.g. two members down for 2 minutes) or an
// upgrade migration window, a node still marked online in the store has an old
// last_seen_at. Once sessions open or a leadership term starts
// (StartSessions / NoteObservationStart), the hub treats that node as
// reconnecting for nodeRecentlyOnlineWindow from that moment, waits for its
// agent to reconnect and attach its data lane, and refuses offline nodes or
// nodes past the window at once (GWKS-1213).
func TestStorageWaitsAfterClusterOutageObservationClock(t *testing.T) {
	h := newTestHub(t)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }

	onlineNode, err := h.store.RegisterNode("outage-online", store.HashToken("tok-online"), "outage-online")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetNodeState(onlineNode.UUID, store.NodeStateOnline); err != nil {
		t.Fatal(err)
	}
	offlineNode, err := h.store.RegisterNode("outage-offline", store.HashToken("tok-offline"), "outage-offline")
	if err != nil {
		t.Fatal(err)
	}
	twoMinAgo := now.Add(-2 * time.Minute)
	if err := h.store.TouchNodesAt(map[string]time.Time{onlineNode.UUID: twoMinAgo, offlineNode.UUID: twoMinAgo}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.SetNodesOfflineAt(map[string]time.Time{offlineNode.UUID: twoMinAgo}); err != nil {
		t.Fatal(err)
	}

	// Before observation starts, a 2-minute-old heartbeat is stale and cached.
	if h.Reconnecting(onlineNode.UUID) {
		t.Fatal("expected stale before observation start")
	}

	// Observation starts (business generation opens / leadership term starts):
	// the cached false answer is cleared and onlineNode is now reconnecting,
	// while offlineNode stays offline.
	h.NoteObservationStart()
	if !h.Reconnecting(onlineNode.UUID) {
		t.Fatal("online node with old last_seen_at must be reconnecting right after observation starts")
	}
	if h.Reconnecting(offlineNode.UUID) {
		t.Fatal("node recorded offline must not be treated as reconnecting")
	}

	// Offline node is rejected at once without ErrDataLaneUnavailable.
	start := time.Now()
	err = h.AwaitDataLane(context.Background(), offlineNode.UUID)
	if err == nil || errors.Is(err, ErrDataLaneUnavailable) {
		t.Fatalf("offline node err = %v, want immediate non-retryable offline error", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("offline node was waited for")
	}

	// Online node whose agent does not return within the wait budget yields
	// retryable ErrDataLaneUnavailable (not offline).
	h.waits.tunnelBudget = 100 * time.Millisecond
	start = time.Now()
	err = h.AwaitDataLane(context.Background(), onlineNode.UUID)
	if !errors.Is(err, ErrDataLaneUnavailable) {
		t.Fatalf("reconnecting budget expiry err = %v, want ErrDataLaneUnavailable", err)
	}
	if time.Since(start) < h.waits.tunnelBudget {
		t.Fatal("reconnecting node did not wait out its budget")
	}

	// Online node whose agent reconnects (ctrl then data lane) within the
	// budget succeeds and serves the download.
	h.waits.tunnelBudget = 3 * time.Second
	parked := parkSignal(t, h)
	type dlResult struct {
		body io.ReadCloser
		err  error
	}
	done := make(chan dlResult, 1)
	go func() {
		_, body, err := h.OpenStorageDownload(context.Background(), onlineNode.UUID, proto.StreamHeader{StorageID: 1, Rel: "files/weights.bin"})
		done <- dlResult{body, err}
	}()
	parked(waitSiteSession)

	sess := registeredDualLaneSession(t, h, onlineNode.UUID, "post-outage-session")
	parked(waitSiteDataLane)

	data, agent := yamuxPairData(t)
	agentDone := fakeStorageAgent(t, agent, func(_ proto.StreamHeader, _ *bufio.Reader, s *yamux.Stream) {
		writeLine(t, s, proto.StorageDownloadHead{Size: 4, Name: "weights.bin"})
		_, _ = io.WriteString(s, "data")
		_ = s.Close()
	})
	sess.attachData(data)

	select {
	case r := <-done:
		if r.err != nil || r.body == nil {
			t.Fatalf("download after outage reconnect = (%v, %v)", r.body, r.err)
		}
		got, err := io.ReadAll(r.body)
		_ = r.body.Close()
		if err != nil || string(got) != "data" {
			t.Fatalf("body = %q err = %v", got, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("download did not succeed after agent reconnected")
	}
	waitDone(t, agentDone)

	// Once past nodeRecentlyOnlineWindow from observation start, an unreturned
	// online node stops waiting and fails immediately as offline.
	h.deregister(sess)
	sess.End(retireSessionClosed)
	if err := h.store.TouchNodesAt(map[string]time.Time{onlineNode.UUID: twoMinAgo}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(nodeRecentlyOnlineWindow + time.Second)
	if h.Reconnecting(onlineNode.UUID) {
		t.Fatal("node past nodeRecentlyOnlineWindow from observation start must not be reconnecting")
	}
	err = h.AwaitDataLane(context.Background(), onlineNode.UUID)
	if err == nil || errors.Is(err, ErrDataLaneUnavailable) {
		t.Fatalf("past-window err = %v, want non-retryable offline error", err)
	}
}
