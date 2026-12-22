package cardhealth

import (
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

var tableNow = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

func atTableNow() time.Time { return tableNow }

func storedCard(uuid, ownership string) NodeCard {
	return NodeCard{Ident: accelerator.CardIdent(uuid, ""), UUID: uuid, Ownership: ownership}
}

func reportedCard(uuid string, checks ...string) CardSnapshot {
	card := CardSnapshot{Ident: accelerator.CardIdent(uuid, ""), UUID: uuid}
	for _, id := range checks {
		card.Checks = append(card.Checks, proto.CardCheck{ID: id, Status: proto.CheckPass})
	}
	return card
}

func reported(ago time.Duration, cards ...CardSnapshot) *NodeSnapshot {
	return &NodeSnapshot{NodeID: 7, ReceivedAt: tableNow.Add(-ago), Online: true, Reports: true, Cards: cards}
}

func TestNodeTableNotices(t *testing.T) {
	const mine = ""
	own, waiting := reportedCard("a", accelerator.CheckRuntime), reportedCard("a")
	warning := func(code string) *Notice { return &Notice{Code: code, Warning: true} }
	info := func(code string) *Notice { return &Notice{Code: code} }
	for _, tc := range []struct {
		name         string
		cards        []NodeCard
		snapshot     *NodeSnapshot
		selected     string
		offline, old bool
		want         *Notice
	}{
		{name: "checks to show", cards: []NodeCard{storedCard("a", mine)}, snapshot: reported(0, own)},
		{name: "offline comes first", offline: true, old: true, want: warning(messages.CardChecksOffline)},
		{name: "no report, old agent", old: true, want: info(messages.ErrorCardChecksUnsupported)},
		{name: "no report", want: info(messages.CardChecksWaiting)},
		{name: "stale, old agent", cards: []NodeCard{storedCard("a", accelerator.CardPassedThrough)}, snapshot: reported(time.Hour), old: true,
			want: info(messages.ErrorCardChecksUnsupported)},
		{name: "stale", cards: []NodeCard{storedCard("a", mine)}, snapshot: reported(time.Hour, own), want: warning(messages.CardChecksStale)},
		{name: "no cards", snapshot: reported(0), old: true, want: info(messages.CardChecksNoCards)},
		{name: "selected card is not on the node", cards: []NodeCard{storedCard("a", mine)}, snapshot: reported(0, own), selected: "uuid:gone",
			want: info(messages.CardChecksNoCards)},
		{name: "passed through, old agent", cards: []NodeCard{storedCard("a", accelerator.CardPassedThrough)}, snapshot: reported(0), old: true,
			want: info(messages.CardChecksPassthrough)},
		{name: "no driver", cards: []NodeCard{storedCard("a", accelerator.CardWithoutDriver)}, snapshot: reported(0), want: info(messages.CardChecksNoDriver)},
		{name: "held elsewhere", cards: []NodeCard{storedCard("a", accelerator.CardHeldElsewhere)}, snapshot: reported(0),
			want: info(messages.CardChecksHeldElsewhere)},
		{name: "unusable for different reasons", snapshot: reported(0),
			cards: []NodeCard{storedCard("a", accelerator.CardPassedThrough), storedCard("b", accelerator.CardWithoutDriver), storedCard("c", accelerator.CardPassedThrough)},
			want:  info(messages.CardChecksNoUsableCards)},
		{name: "one usable card is enough", cards: []NodeCard{storedCard("a", mine), storedCard("b", accelerator.CardPassedThrough)}, snapshot: reported(0, own)},
		{name: "selected card is passed through", cards: []NodeCard{storedCard("a", mine), storedCard("b", accelerator.CardPassedThrough)},
			snapshot: reported(0, own), selected: "uuid:b", want: info(messages.CardChecksPassthrough)},
		{name: "usable, old agent", cards: []NodeCard{storedCard("a", mine)}, snapshot: reported(0, own), old: true,
			want: info(messages.ErrorCardChecksUnsupported)},
		{name: "reported without checks", cards: []NodeCard{storedCard("a", mine)}, snapshot: reported(0, waiting), want: info(messages.CardChecksWaiting)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &surroundings{cards: tc.cards, snapshot: tc.snapshot, offline: tc.offline, old: tc.old}
			table, err := NodeTable(s, s.last, s.sessions(), "n1", tc.selected, atTableNow)
			if err != nil {
				t.Fatal(err)
			}
			if got := table.Notice; (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
				t.Fatalf("notice = %+v, want %+v", got, tc.want)
			}
			if table.NodeUUID != "n1" || table.Online == tc.offline {
				t.Fatalf("table = %+v", table)
			}
			s.wantCalls(t, "cards n1", "snapshot n1", "online n1", "caps n1")
		})
	}
}

func TestNodeTableUnreadableNode(t *testing.T) {
	s := &surroundings{fail: "cards n1"}
	_, err := NodeTable(s, s.last, s.sessions(), "n1", "", atTableNow)
	wantFailure(t, err, KindNotFound, errInjected)
	s.wantCalls(t, "cards n1")
}

// A card can be re-checked while the node is online, its agent supports it
// and the runtime check is one of those shown.
func TestNodeTableCanRecheck(t *testing.T) {
	both := []CardSnapshot{reportedCard("a", accelerator.CheckRuntime), reportedCard("b", accelerator.CheckPCIeLink)}
	for _, tc := range []struct {
		name         string
		selected     string
		offline, old bool
		want         bool
		cards        int
	}{
		{name: "online", want: true, cards: 2},
		{name: "offline", offline: true, cards: 2},
		{name: "old agent", old: true, cards: 2},
		{name: "a card with the runtime check", selected: "uuid:a", want: true, cards: 1},
		{name: "a card without it", selected: "uuid:b", cards: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &surroundings{cards: []NodeCard{storedCard("a", ""), storedCard("b", "")}, snapshot: reported(0, both...), offline: tc.offline, old: tc.old}
			table, err := NodeTable(s, s.last, s.sessions(), "n1", tc.selected, atTableNow)
			if err != nil || table.CanRecheck != tc.want || len(table.Cards) != tc.cards {
				t.Fatalf("table = %+v, %v; want can recheck %t on %d cards", table, err, tc.want, tc.cards)
			}
		})
	}
}

// Without the sessions the node's last report says whether it is online, and
// no agent is known to support the checks.
func TestNodeTableWithoutSessions(t *testing.T) {
	for _, online := range []bool{true, false} {
		s := &surroundings{cards: []NodeCard{storedCard("a", "")}, snapshot: reported(0, reportedCard("a", accelerator.CheckRuntime))}
		s.snapshot.Online = online
		table, err := NodeTable(s, s.last, Sessions{}, "n1", "", atTableNow)
		if err != nil || table.Online != online || table.CanRecheck {
			t.Fatalf("online %t: table = %+v, %v", online, table, err)
		}
	}
}
