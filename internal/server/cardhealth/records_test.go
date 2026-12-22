package cardhealth

import (
	"reflect"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestFindNode(t *testing.T) {
	s := &surroundings{cards: []NodeCard{storedCard("a", "")}}
	if node, err := FindNode(s, "n1"); err != nil || node.ID != 7 || node.UUID != "n1" || len(node.Cards) != 1 {
		t.Fatalf("node = %+v, %v", node, err)
	}
	s.fail = "cards n1"
	_, err := FindNode(s, "n1")
	wantFailure(t, err, KindNotFound, errInjected)
}

func TestRecordsRefusals(t *testing.T) {
	s := &surroundings{}
	_, _, err := Records(s, s.liveEpisodes, 7, RecordFilter{Check: "bogus"}, atTableNow)
	wantProduct(t, err, KindInvalid, messages.ErrorFieldInvalid, "check is not a card check", map[string]any{"field": "check", "detail": "bogus"})
	s.wantCalls(t)

	s = &surroundings{fail: "episodes"}
	_, _, err = Records(s, s.liveEpisodes, 7, RecordFilter{}, atTableNow)
	wantFailure(t, err, KindInternal, errInjected)
	s.wantCalls(t, "episodes")
}

// A stored episode that memory still holds is answered as memory has it,
// except for what it keeps from its start; one not written yet is nobody's.
func TestRecordsTakeWhatMemoryHolds(t *testing.T) {
	started := tableNow.Add(-2 * time.Hour)
	ended := tableNow.Add(-time.Hour)
	row := func(id uint) Episode {
		return Episode{ID: id, NodeID: 7, CardIdent: "uuid:a", CheckID: accelerator.CheckRuntime, Status: proto.CheckWarn, Code: "OLD",
			StartedAt: started, LastSeenAt: started, Count: 1, FirstEvidence: "first", LatestEvidence: "old"}
	}
	live := Episode{ID: 2, NodeID: 7, CardIdent: "uuid:b", CheckID: accelerator.CheckXid, Status: proto.CheckFail, Code: "NEW",
		StartedAt: tableNow, EndedAt: &ended, LastSeenAt: ended, Count: 9, Flapping: true, FirstEvidence: "other", LatestEvidence: "new"}
	unwritten := live
	unwritten.ID = 0
	s := &surroundings{rows: []Episode{row(1), row(2), row(0)}, total: 12, live: []Episode{unwritten, live}}

	got, total, err := Records(s, s.liveEpisodes, 7, RecordFilter{Card: "uuid:a", Check: accelerator.CheckRuntime, Offset: 50, Limit: 25}, atTableNow)
	if err != nil {
		t.Fatal(err)
	}
	overlaid := row(2)
	overlaid.Status, overlaid.Code, overlaid.EndedAt, overlaid.LastSeenAt = proto.CheckFail, "NEW", &ended, ended
	overlaid.Count, overlaid.Flapping, overlaid.LatestEvidence = 9, true, "new"
	if want := []Episode{row(1), overlaid, row(0)}; total != 12 || !reflect.DeepEqual(got, want) {
		t.Fatalf("records = %+v of %d\nwant %+v of 12", got, total, want)
	}
	want := EpisodeQuery{NodeID: 7, CardIdent: "uuid:a", CheckID: accelerator.CheckRuntime, Offset: 50, Limit: 25, EndedSince: tableNow.Add(-Retention)}
	if s.query != want {
		t.Errorf("query = %+v, want %+v", s.query, want)
	}
	s.wantCalls(t, "episodes", "live")
}
