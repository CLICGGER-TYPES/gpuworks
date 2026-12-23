package cardhealth

import (
	"context"
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

const (
	askedFetch   = "fetch n1 uuid:a " + accelerator.CheckRuntime
	askedRecheck = proto.RPCNodeCardRecheck + ` n1 {"ident":"uuid:a"}`
)

func (s *surroundings) lastRun(card, check string) (proto.CardCheckDetail, error) {
	return LastRun(context.Background(), s, s.sessions(), s.fetch, "n1", card, check)
}

func (s *surroundings) recheck(card string) (proto.CardCheckDetail, error) {
	return Recheck(context.Background(), s, s.sessions(), s.agent, "n1", card)
}

// Everything a request can be refused for, in the order it is checked; the
// agent is not asked.
func TestLastRunRefusals(t *testing.T) {
	s := &surroundings{fail: "node n1", offline: true}
	_, err := s.lastRun("", "bogus")
	wantFailure(t, err, KindNotFound, errInjected)
	s.wantCalls(t, "node n1")

	s = &surroundings{offline: true}
	_, err = s.lastRun("", "bogus")
	wantProduct(t, err, KindInvalid, messages.ErrorFieldInvalid, "pcie_bdf or uuid names the card", map[string]any{"field": "pcie_bdf"})
	s.wantCalls(t, "node n1")

	for _, check := range []string{"bogus", ""} {
		s = &surroundings{offline: true}
		_, err = s.lastRun("uuid:a", check)
		wantProduct(t, err, KindInvalid, messages.ErrorFieldInvalid, "check is not a card check", map[string]any{"field": "check", "detail": check})
		s.wantCalls(t, "node n1")
	}
}

// The node's state refuses both requests alike, before the agent is asked.
func TestUnreachableNodeRefusals(t *testing.T) {
	for name, ask := range map[string]func(*surroundings) error{
		"last run": func(s *surroundings) error { _, err := s.lastRun("uuid:a", accelerator.CheckRuntime); return err },
		"recheck":  func(s *surroundings) error { _, err := s.recheck("uuid:a"); return err },
	} {
		t.Run(name, func(t *testing.T) {
			s := &surroundings{offline: true, old: true}
			wantProduct(t, ask(s), KindConflict, messages.ErrorNodeOffline, "the node is offline", nil)
			s.wantCalls(t, "node n1", "online n1", "reconnecting n1")

			s = &surroundings{offline: true, reconnecting: true, old: true}
			wantRefusal(t, ask(s), messages.ErrorNodeSessionReconnecting, true)
			s.wantCalls(t, "node n1", "online n1", "reconnecting n1")

			s = &surroundings{old: true}
			wantProduct(t, ask(s), KindConflict, messages.ErrorCardChecksUnsupported, "the node's agent predates card checks; upgrade it", nil)
			s.wantCalls(t, "node n1", "online n1", "caps n1")
		})
	}
}

// A server that does not know who is online asks the agent; one that knows no
// capabilities does not.
func TestRequestsWithoutSessions(t *testing.T) {
	s := &surroundings{}
	sessions := s.sessions()
	sessions.Online = nil
	if _, err := LastRun(context.Background(), s, sessions, s.fetch, "n1", "uuid:a", accelerator.CheckRuntime); err != nil {
		t.Fatal(err)
	}
	s.wantCalls(t, "node n1", "caps n1", askedFetch)

	s = &surroundings{offline: true}
	sessions = s.sessions()
	sessions.Reconnecting = nil
	_, err := LastRun(context.Background(), s, sessions, s.fetch, "n1", "uuid:a", accelerator.CheckRuntime)
	wantProduct(t, err, KindConflict, messages.ErrorNodeOffline, "the node is offline", nil)

	s = &surroundings{}
	_, err = LastRun(context.Background(), s, Sessions{}, s.fetch, "n1", "uuid:a", accelerator.CheckRuntime)
	wantProduct(t, err, KindConflict, messages.ErrorCardChecksUnsupported, "the node's agent predates card checks; upgrade it", nil)
	s.wantCalls(t, "node n1")
}

func TestLastRun(t *testing.T) {
	// An agent that predates check statuses says it in its own words.
	s := &surroundings{detail: proto.CardCheckDetail{Ident: "uuid:a", Check: accelerator.CheckRuntime, Last: &proto.CardCheckRun{Status: proto.CheckSkip, Code: "busy"}}}
	got, err := s.lastRun("uuid:a", accelerator.CheckRuntime)
	if err != nil || got.Ident != "uuid:a" || got.Last == nil || got.Last.Status != proto.CheckSkip || got.Last.Code != "CARD_CHECK_SKIPPED_BUSY" {
		t.Fatalf("last run = %+v, %v", got, err)
	}
	s.wantCalls(t, "node n1", "online n1", "caps n1", askedFetch)

	s = &surroundings{fetchErr: ErrBusy}
	_, err = s.lastRun("uuid:a", accelerator.CheckRuntime)
	wantFailure(t, err, KindBusy, ErrBusy)

	s = &surroundings{fetchErr: errInjected}
	_, err = s.lastRun("uuid:a", accelerator.CheckRuntime)
	wantFailure(t, err, KindUpstream, errInjected)
}

func TestRecheckRefusals(t *testing.T) {
	s := &surroundings{fail: "node n1"}
	_, err := s.recheck("")
	wantProduct(t, err, KindInvalid, messages.ErrorFieldInvalid, "pcie_bdf or uuid names the card", map[string]any{"field": "pcie_bdf"})
	s.wantCalls(t)

	_, err = Recheck(context.Background(), s, s.sessions(), nil, "n1", "uuid:a")
	wantFailure(t, err, KindNotFound, errInjected)
	s.wantCalls(t, "node n1")

	s = &surroundings{offline: true}
	_, err = Recheck(context.Background(), s, s.sessions(), nil, "n1", "uuid:a")
	wantRefusal(t, err, messages.ErrorNodeRPCUnavailable, false)
	s.wantCalls(t, "node n1")
}

func TestRecheck(t *testing.T) {
	s := &surroundings{reply: `{"ident":"uuid:a","check":"runtime","last":{"state":"skip","reason":"busy"}}`}
	got, err := s.recheck("uuid:a")
	if err != nil || got.Ident != "uuid:a" || got.Last == nil || got.Last.Code != "CARD_CHECK_SKIPPED_BUSY" {
		t.Fatalf("recheck = %+v, %v", got, err)
	}
	s.wantCalls(t, "node n1", "online n1", "caps n1", askedRecheck)
	if s.budget <= proto.CardRecheckTimeout || s.budget > recheckTimeout {
		t.Errorf("the agent has %s, want up to %s and more than its own %s", s.budget, recheckTimeout, proto.CardRecheckTimeout)
	}

	s = &surroundings{fail: askedRecheck}
	_, err = s.recheck("uuid:a")
	wantFailure(t, err, KindConflict, errInjected)

	s = &surroundings{reply: `{`}
	_, err = s.recheck("uuid:a")
	if err == nil || KindOf(err) != KindUpstream || err.Error() != "unexpected end of JSON input" {
		t.Fatalf("err = %v (kind %d), want an unreadable answer", err, KindOf(err))
	}
}

// A refusal of the agent call itself stays one behind the Kind.
func TestAgentCallsOwnRefusalIsKept(t *testing.T) {
	refusal := messages.NodeSessionReconnectingRefusal("n1")
	s := &surroundings{fetchErr: refusal}
	_, err := s.lastRun("uuid:a", accelerator.CheckRuntime)
	wantRefusal(t, err, messages.ErrorNodeSessionReconnecting, true)
	if !errors.Is(err, refusal) || KindOf(err) != KindUpstream {
		t.Errorf("err = %v (kind %d)", err, KindOf(err))
	}
}
