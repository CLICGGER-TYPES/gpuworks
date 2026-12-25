package hub

import (
	"encoding/json"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The agent's report of a broken log follow becomes an entry on the
// instance's timeline, with the code and its parameters. A report for an
// instance of another node, for an unknown instance, with a code that has no
// timeline entry, or from a session that was replaced writes nothing.
func TestBrokenLogFollowReportBecomesATimelineEntry(t *testing.T) {
	st, err := store.Open(t.TempDir()+"/logfollow.db", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	node, err := st.RegisterNode("follow-node", store.HashToken("a"), "follow-node")
	if err != nil {
		t.Fatal(err)
	}
	other, err := st.RegisterNode("other-node", store.HashToken("b"), "other-node")
	if err != nil {
		t.Fatal(err)
	}
	dep, err := createDeployment(st, &store.Deployment{Name: "follow", ServedName: "follow", ModelID: 1, NodeID: node.ID, State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	for uuid, on := range map[string]uint{"inst-here": node.ID, "inst-elsewhere": other.ID} {
		if _, err := st.CreateInstance(&store.Instance{UUID: uuid, DeploymentID: dep.ID, NodeID: on, State: proto.InstRunning}); err != nil {
			t.Fatal(err)
		}
	}
	h := New(st, quietLog())
	s := reportTestSession(h, node)
	h.sessions[node.UUID] = s
	// drainReports ends a session's worker, so each session reports all it
	// has and is drained once.
	report := func(s *Session, uuid, code string) {
		t.Helper()
		raw, err := json.Marshal(proto.InstanceLogFollow{UUID: uuid, End: proto.LogtailEnd{Code: code, Runtime: "docker", Restarts: 3}})
		if err != nil {
			t.Fatal(err)
		}
		s.handle(proto.Envelope{T: proto.TInstanceLogFollow, D: raw})
	}
	entries := func() []store.InstanceEvent {
		t.Helper()
		evs, err := st.DeploymentEventsByCode(dep.ID, []string{proto.ErrorLogFollowBroken, proto.ErrorLogFollowContainerStopped}, 20)
		if err != nil {
			t.Fatal(err)
		}
		return evs
	}

	report(s, "inst-elsewhere", proto.ErrorLogFollowBroken)
	report(s, "inst-unknown", proto.ErrorLogFollowBroken)
	report(s, "inst-here", proto.ErrorLogFollowContainerStopped)
	report(s, "inst-here", proto.ErrorLogFollowBroken)
	s.drainReports()
	got := entries()
	if len(got) != 1 {
		t.Fatalf("%d entries, want the one of this node's broken follow: %+v", len(got), got)
	}
	ev := got[0]
	if ev.InstanceUUID != "inst-here" || ev.NodeUUID != node.UUID || ev.Kind != store.EventKindLog || ev.Code != "LOG_FOLLOW_BROKEN" {
		t.Fatalf("entry = %+v", ev)
	}
	if want := `{"restarts":3,"runtime":"docker"}`; ev.Data != want {
		t.Fatalf("entry params = %s, want %s", ev.Data, want)
	}

	// A session that is no longer the node's registered one.
	replaced := reportTestSession(h, node)
	report(replaced, "inst-here", proto.ErrorLogFollowBroken)
	replaced.drainReports()
	if got := entries(); len(got) != 1 {
		t.Fatalf("a replaced session's report wrote an entry: %d entries", len(got))
	}
}

// A malformed report is dropped and does not stop the session's read loop.
func TestMalformedLogFollowReportIsDropped(t *testing.T) {
	h := New(nil, quietLog())
	s := reportTestSession(h, &store.Node{UUID: "bad-report"})
	s.handle(proto.Envelope{T: proto.TInstanceLogFollow, D: json.RawMessage(`{"uuid":`)})
	s.drainReports()
}
