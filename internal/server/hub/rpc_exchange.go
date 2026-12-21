package hub

import (
	"context"
	"encoding/json"
	"errors"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// lateAnswer is the answer to a call whose caller left before it came: the
// call's entry is still in the session, and forget removes it.
type lateAnswer struct {
	answer <-chan proto.Envelope
	forget func()
}

// exchange sends one RPC on the session's control stream and waits for its
// answer, the context or the session's end. It is the one place a control
// RPC registers its answer entry (Session.call is exchange with leave
// false; CallOnDataStream registers its own, for a request that travels on a
// data stream).
//
// With leave, a call whose context ends first keeps its entry and returns it
// as late, with the context's error: the caller listens on late.answer for
// as long as it wants the answer and then calls late.forget. In every other
// case late is nil and the entry is already removed.
func (s *Session) exchange(ctx context.Context, method string, params any, leave bool) (json.RawMessage, *lateAnswer, error) {
	if err := s.waitHandshake(ctx); err != nil {
		return nil, nil, err
	}
	id := s.rpcSeq.Add(1)
	ch := make(chan proto.Envelope, 1)
	s.pendMu.Lock()
	s.pending[id] = ch
	s.pendMu.Unlock()
	forget := func() {
		s.pendMu.Lock()
		delete(s.pending, id)
		s.pendMu.Unlock()
	}
	if !proto.ReadOnlyRPC(method) {
		// Marked before it is sent: once sent, the agent may run it, so a
		// later refusal of the request is not "nothing ran" (ADR 0147
		// decision 3 B).
		rpccontext.Sending(ctx, rpccontext.RPCSend)
	}
	if err := s.send(proto.TRPCReq, id, rpcRequest{Method: method, Params: params}); err != nil {
		forget()
		var ended *sessionEndedError
		if errors.As(err, &ended) {
			return nil, nil, err
		}
		if s.isClosed() {
			return nil, nil, sessionClosedWithCause(s.NodeUUID, err)
		}
		return nil, nil, err
	}
	select {
	case <-ctx.Done():
		if leave {
			return nil, &lateAnswer{answer: ch, forget: forget}, ctx.Err()
		}
		forget()
		return nil, nil, ctx.Err()
	case <-s.closed:
		forget()
		return nil, nil, sessionClosed(s.NodeUUID)
	case env := <-ch:
		forget()
		raw, err := rpcAnswer(method, env)
		return raw, nil, err
	}
}

// rpcAnswer reads an rpc.resp: its result, or the agent's refusal.
func rpcAnswer(method string, env proto.Envelope) (json.RawMessage, error) {
	var resp rpcResponse
	if err := json.Unmarshal(env.D, &resp); err != nil {
		return nil, err
	}
	if resp.Error != "" {
		return nil, remoteRPCError(method, resp.Code, resp.Error, resp.Params)
	}
	return resp.Result, nil
}
