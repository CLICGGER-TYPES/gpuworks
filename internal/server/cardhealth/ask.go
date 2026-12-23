package cardhealth

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// recheckTimeout is how long the card re-check RPC is waited for: the agent's
// own bound on it (proto.CardRecheckTimeout) and a little more for the answer
// to come back. A card that times out is checked once more with three times
// the budget before it is judged, which in a container takes minutes; the
// doctor's two minutes would give up on the card's answer.
const recheckTimeout = proto.CardRecheckTimeout + 15*time.Second

// FetchDetail asks a node's agent for the last run of one check on one card;
// Details.Detail is one.
type FetchDetail func(ctx context.Context, nodeUUID, ident, check string) (proto.CardCheckDetail, error)

// LastRun is the last run of check on the card of node uuid, as its agent
// remembers it; nothing is run.
//
// It is KindNotFound when the node cannot be read, KindInvalid for a request
// that names no card or no card check, and KindConflict for a node that is
// offline or whose agent predates card checks; a session that is moving here
// is a *messages.Refusal. None of these asks the agent. Too many requests in
// flight are KindBusy, any other failure to get the answer KindUpstream.
func LastRun(ctx context.Context, st NodeStore, sessions Sessions, fetch FetchDetail, uuid, card, check string) (proto.CardCheckDetail, error) {
	node, err := st.Node(uuid)
	if err != nil {
		return proto.CardCheckDetail{}, refused(KindNotFound, err)
	}
	if card == "" {
		return proto.CardCheckDetail{}, unnamedCard()
	}
	if _, ok := accelerator.CardCheckFor(check); !ok {
		return proto.CardCheckDetail{}, unknownCheck(check)
	}
	if err := sessions.reachable(node.UUID); err != nil {
		return proto.CardCheckDetail{}, err
	}
	detail, err := fetch(ctx, node.UUID, card, check)
	switch {
	case errors.Is(err, ErrBusy):
		return proto.CardCheckDetail{}, refused(KindBusy, err)
	case err != nil:
		return proto.CardCheckDetail{}, refused(KindUpstream, err)
	}
	proto.NormalizeCardCheckDetail(&detail)
	return detail, nil
}

// Recheck runs the runtime check on the card of node uuid now and returns
// that run. The agent records it like the periodic check's own, so the card's
// state follows at the next report.
//
// It is KindInvalid for a request that names no card, KindNotFound when the
// node cannot be read, and KindConflict for a node that is offline or whose
// agent predates card checks; a server without call and a session that is
// moving here are a *messages.Refusal. None of these asks the agent. A call
// that fails is KindConflict, an answer that cannot be read KindUpstream.
func Recheck(ctx context.Context, st NodeStore, sessions Sessions, call CallNode, uuid, card string) (proto.CardCheckDetail, error) {
	if card == "" {
		return proto.CardCheckDetail{}, unnamedCard()
	}
	node, err := st.Node(uuid)
	if err != nil {
		return proto.CardCheckDetail{}, refused(KindNotFound, err)
	}
	if call == nil {
		return proto.CardCheckDetail{}, messages.Persistent(messages.ErrorNodeRPCUnavailable, nil, "node RPC is not configured")
	}
	if err := sessions.reachable(node.UUID); err != nil {
		return proto.CardCheckDetail{}, err
	}
	ctx, cancel := rpccontext.WithTimeout(ctx, recheckTimeout)
	defer cancel()
	raw, err := call(ctx, node.UUID, proto.RPCNodeCardRecheck, proto.CardRecheckRequest{Ident: card})
	if err != nil {
		return proto.CardCheckDetail{}, refused(KindConflict, err)
	}
	var detail proto.CardCheckDetail
	if err := json.Unmarshal(raw, &detail); err != nil {
		return proto.CardCheckDetail{}, refused(KindUpstream, err)
	}
	proto.NormalizeCardCheckDetail(&detail)
	return detail, nil
}
