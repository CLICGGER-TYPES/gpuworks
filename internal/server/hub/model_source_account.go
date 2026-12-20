package hub

import (
	"context"
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// modelSourceAccountTail is how long the wait for a model send's answer
// outlives the copy that asked for it. A copy whose target reports it failed
// is cancelled at once; the source refuses its send as soon as its own copy
// fails, which is what made the target's receiver stop, so its answer is
// usually already on its way. It is a variable so a test can shrink it.
var modelSourceAccountTail = 5 * time.Second

// modelSendFailedPrefix starts the message of a model copy whose send
// failed; the copy's own ending and the source's late account read the same.
const modelSendFailedPrefix = "send peer model archive"

// modelSyncCallKeepingSourceAccount is callNodeForModelSync for one model
// copy, with two additions for the long send it asks of the source, both
// through keepModelSourceAccount (ADR 0127 decision 5).
//
// A refusal the source answers while the copy runs is recorded by
// copyModelPath once the copy has returned it (after the target's receiver
// was told to stop): the copy's caller may be cancelled by the target's
// report before it reads the error, and would then record nothing.
//
// When the copy's context ends before the source answers, the caller gets
// the context's error at once, as before, and the answer is still listened
// for, for modelSourceAccountTail. That tail does one thing: a refusal is
// recorded the same way. Any other answer is dropped: a dial error does not
// go on to the relay, a busy relay or a remount parks nothing, a late
// success confirms nothing. The tail runs no context of its own and reads
// nothing from the store; it holds the call's entry in the session and
// nothing else, and ends with the answer, the session, the bound or the
// hub's session work, whichever is first.
//
// A send that is not long (none is today) is an ordinary bounded call and
// gets neither.
func (h *Hub) modelSyncCallKeepingSourceAccount(req proto.ModelSyncCopyRequest) modelSyncCall {
	return func(ctx context.Context, uuid, method string, params any, long bool) (json.RawMessage, error) {
		if method != proto.RPCModelSyncSend || uuid != req.SourceNodeUUID || !long {
			return h.callNodeForModelSync(ctx, uuid, method, params, long)
		}
		s := h.session(uuid)
		if s == nil {
			return nil, nodeNotConnected(uuid)
		}
		// As CallLong: the context alone bounds the wait.
		raw, late, err := s.exchange(ctx, method, params, true)
		if late == nil {
			return raw, err
		}
		epoch, done, ok := h.sessionWork.begin()
		if !ok {
			late.forget()
			return raw, err
		}
		go func() {
			defer done()
			defer late.forget()
			timer := time.NewTimer(modelSourceAccountTail)
			defer timer.Stop()
			select {
			case env := <-late.answer:
				if _, refusal := rpcAnswer(method, env); refusal != nil {
					h.keepModelSourceAccount(req, refusal, boundedSendFailure(modelSendFailedPrefix+": "+refusal.Error()))
				}
			case <-s.closed:
			case <-timer.C:
			case <-epoch.Done():
			}
		}()
		return raw, err
	}
}

// keepModelSourceAccount records err on the copy's row when it is the
// source's refusal for a failure of its own copy
// (messages.PeerSourceRefusalCode), with store.KeepModelSourceAccount: one
// conditional write that changes the row only when it is this attempt's and
// its target reported it failed without a cause of its own. While the row is
// still syncing it changes nothing, and the copy's caller records the ending;
// after that ending, or a target's own cause, it changes nothing either.
// Any other err is not the source's account and is not recorded here.
// message is the row's message for err, the one the copy's caller records.
//
// The write is session work of the hub: it is not made once StopSessions
// has begun, and StopSessions waits for one that is under way, so it cannot
// reach a store the App closes afterwards. That holds for both callers, the
// tail and the copy's return (which comes after the stop round trip to the
// target and is not otherwise bounded by the tail's time).
func (h *Hub) keepModelSourceAccount(req proto.ModelSyncCopyRequest, err error, message string) {
	code := messages.PeerSourceRefusalCode(err)
	if code == "" {
		return
	}
	_, done, ok := h.sessionWork.begin()
	if !ok {
		return
	}
	defer done()
	_ = h.store.KeepModelSourceAccount(req.Key, req.TransferID, message, code)
}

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

// boundedSendFailure is message as the row of a failed model copy holds it:
// at most 480 bytes, as the controller bounds the copy's own.
func boundedSendFailure(message string) string {
	if len(message) > 480 {
		message = message[:480]
		for !utf8.ValidString(message) {
			message = message[:len(message)-1]
		}
	}
	return message
}
