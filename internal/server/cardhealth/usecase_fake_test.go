package cardhealth

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

var errInjected = errors.New("injected failure")

// surroundings is all the card check use cases read and call: the store,
// the sessions, what memory holds and the agent of the node n1. calls is
// what they did, in order; the one named fail fails.
type surroundings struct {
	calls []string
	fail  string

	cards    []NodeCard
	snapshot *NodeSnapshot
	rows     []Episode
	total    int64
	live     []Episode

	offline, reconnecting, old bool

	query    EpisodeQuery
	detail   proto.CardCheckDetail
	fetchErr error
	reply    string
	budget   time.Duration
}

func (s *surroundings) call(name string) error {
	s.calls = append(s.calls, name)
	if s.fail == name {
		return errInjected
	}
	return nil
}

func (s *surroundings) Node(uuid string) (Node, error) {
	if err := s.call("node " + uuid); err != nil {
		return Node{}, err
	}
	return Node{ID: 7, UUID: uuid}, nil
}

func (s *surroundings) NodeWithCards(uuid string) (Node, error) {
	if err := s.call("cards " + uuid); err != nil {
		return Node{}, err
	}
	return Node{ID: 7, UUID: uuid, Cards: s.cards}, nil
}

func (s *surroundings) Episodes(q EpisodeQuery) ([]Episode, int64, error) {
	s.query = q
	if err := s.call("episodes"); err != nil {
		return nil, 0, err
	}
	return slices.Clone(s.rows), s.total, nil
}

func (s *surroundings) last(uuid string) (NodeSnapshot, bool) {
	_ = s.call("snapshot " + uuid)
	if s.snapshot == nil {
		return NodeSnapshot{}, false
	}
	out := *s.snapshot
	out.Cards = slices.Clone(out.Cards)
	return out, true
}

func (s *surroundings) liveEpisodes(nodeID uint) []Episode {
	_ = s.call("live")
	if nodeID != 7 {
		return nil
	}
	return s.live
}

func (s *surroundings) sessions() Sessions {
	return Sessions{
		Online:       func(uuid string) bool { _ = s.call("online " + uuid); return !s.offline },
		Reconnecting: func(uuid string) bool { _ = s.call("reconnecting " + uuid); return s.reconnecting },
		Caps: func(uuid string) []string {
			_ = s.call("caps " + uuid)
			if s.old {
				return []string{"something_else"}
			}
			return []string{"something_else", proto.CapCardChecks}
		},
	}
}

func (s *surroundings) fetch(_ context.Context, uuid, ident, check string) (proto.CardCheckDetail, error) {
	_ = s.call("fetch " + uuid + " " + ident + " " + check)
	return s.detail, s.fetchErr
}

func (s *surroundings) agent(ctx context.Context, uuid, method string, params any) (json.RawMessage, error) {
	if deadline, ok := ctx.Deadline(); ok {
		s.budget = time.Until(deadline)
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	if err := s.call(method + " " + uuid + " " + string(raw)); err != nil {
		return nil, err
	}
	return json.RawMessage(s.reply), nil
}

func (s *surroundings) wantCalls(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(s.calls, want) {
		t.Fatalf("calls = %q, want %q", s.calls, want)
	}
}

// wantFailure checks a failure that carries no code: its Kind and the error
// it stands for.
func wantFailure(t *testing.T, err error, kind Kind, is error) {
	t.Helper()
	var product *messages.ProductError
	if err == nil || KindOf(err) != kind || !errors.Is(err, is) || err.Error() != is.Error() || errors.As(err, &product) {
		t.Fatalf("err = %v (kind %d), want %v of kind %d", err, KindOf(err), is, kind)
	}
}

// wantProduct checks a refusal with a code, its English text and params.
func wantProduct(t *testing.T, err error, kind Kind, code, text string, params map[string]any) {
	t.Helper()
	var product *messages.ProductError
	if !errors.As(err, &product) || KindOf(err) != kind || product.Code() != code || err.Error() != text || !maps.Equal(product.Params(), params) {
		t.Fatalf("err = %v (kind %d), want %s %q %v of kind %d", err, KindOf(err), code, text, params, kind)
	}
}

// wantRefusal checks a refusal before work (messages.Refusal).
func wantRefusal(t *testing.T, err error, code string, retry bool) {
	t.Helper()
	var refusal *messages.Refusal
	if !errors.As(err, &refusal) || refusal.Code() != code || refusal.Retry() != retry {
		t.Fatalf("err = %v, want the refusal %s, retry %t", err, code, retry)
	}
}
