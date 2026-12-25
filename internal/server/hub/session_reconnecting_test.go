package hub

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestCallNodeReturnsRetryableRefusalDuringSessionMigrationGrace(t *testing.T) {
	st, err := store.Open(t.TempDir()+"/reconnecting.db", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	onlineNode, err := st.RegisterNode("node-migrating", store.HashToken("tok-1"), "node-migrating")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetNodeState(onlineNode.UUID, store.NodeStateOnline); err != nil {
		t.Fatal(err)
	}
	offlineNode, err := st.RegisterNode("node-offline", store.HashToken("tok-2"), "node-offline")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	if _, err := st.SetNodesOfflineAt(map[string]time.Time{offlineNode.UUID: now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}

	h := New(st, slog.Default())
	h.SetClusterClock(func() time.Time { return now })
	h.SetReconnectGrace(ReconnectGraceConfig{Grace: 10 * time.Second})

	// Before observation starts (no takeover / StartSessions), even an online
	// node without a session keeps the plain not-connected error.
	if h.SessionReconnecting(onlineNode.UUID) {
		t.Fatal("SessionReconnecting before NoteObservationStart = true, want false")
	}
	if _, err := h.CallNode(context.Background(), onlineNode.UUID, proto.RPCFSList, nil); err == nil || !strings.Contains(err.Error(), "node not connected") {
		t.Fatalf("CallNode before observation = %v, want plain node not connected", err)
	}

	// Simulate new leader taking over: observation clock starts.
	h.NoteObservationStart()
	now = now.Add(500 * time.Millisecond)

	if !h.SessionReconnecting(onlineNode.UUID) {
		t.Fatal("SessionReconnecting during grace = false, want true")
	}
	assertReconnectingRefusal := func(name string, err error) {
		t.Helper()
		var refusal *messages.Refusal
		if !errors.As(err, &refusal) {
			t.Fatalf("%s err = %v (%T), want *messages.Refusal", name, err, err)
		}
		if refusal.Code() != messages.ErrorNodeSessionReconnecting || !refusal.Retry() || refusal.RetryAfterSeconds() != 1 || refusal.Reason != "node_session_reconnecting" {
			t.Fatalf("%s refusal = code=%q retry=%v after=%d reason=%q", name, refusal.Code(), refusal.Retry(), refusal.RetryAfterSeconds(), refusal.Reason)
		}
		if refusal.Params()["node"] != onlineNode.UUID {
			t.Fatalf("%s params = %+v, want node=%s", name, refusal.Params(), onlineNode.UUID)
		}
	}

	_, callErr := h.CallNode(context.Background(), onlineNode.UUID, proto.RPCModelInspectDir, nil)
	assertReconnectingRefusal("CallNode", callErr)
	_, logErr := h.OpenLogtail(context.Background(), onlineNode.UUID, "inst-1")
	assertReconnectingRefusal("OpenLogtail", logErr)
	_, termErr := h.OpenTerminal(onlineNode.UUID, proto.TermTargetHost, "", 24, 80, 0)
	assertReconnectingRefusal("OpenTerminal", termErr)

	// Genuinely offline node and unknown node stay plain not-connected errors.
	for _, uuid := range []string{offlineNode.UUID, "no-such-node"} {
		if h.SessionReconnecting(uuid) {
			t.Fatalf("SessionReconnecting(%q) = true, want false", uuid)
		}
		_, err := h.CallNode(context.Background(), uuid, proto.RPCFSList, nil)
		var refusal *messages.Refusal
		if err == nil || errors.As(err, &refusal) || !strings.Contains(err.Error(), "node not connected") {
			t.Fatalf("CallNode(%q) = %v, want plain node not connected", uuid, err)
		}
	}

	// Once the migration grace window passes, the node is no longer treated as reconnecting.
	now = now.Add(11 * time.Second)
	if h.SessionReconnecting(onlineNode.UUID) {
		t.Fatal("SessionReconnecting after grace expiry = true, want false")
	}
	_, expiredErr := h.CallNode(context.Background(), onlineNode.UUID, proto.RPCFSList, nil)
	var refusal *messages.Refusal
	if expiredErr == nil || errors.As(expiredErr, &refusal) || !strings.Contains(expiredErr.Error(), "node not connected") {
		t.Fatalf("CallNode after grace expiry = %v, want plain node not connected", expiredErr)
	}
}
