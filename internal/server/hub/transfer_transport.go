package hub

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/prepobs"
)

// TransferHooks lets an external transfer orchestrator (such as
// internal/server/imagetransfer) react to session lifecycle events without
// coupling hub to transfer business logic.
type TransferHooks struct {
	OnNodeConnected func(nodeUUID string)
	OnStartSessions func()
}

// SetTransferHooks registers lifecycle callbacks invoked when a node session
// connects or when StartSessions reopens session admission.
func (h *Hub) SetTransferHooks(hooks TransferHooks) {
	copyHooks := hooks
	h.transferHooks.Store(&copyHooks)
}

// HasCap reports whether a currently connected node advertised capability cap.
func (h *Hub) HasCap(uuid, cap string) bool {
	s := h.session(uuid)
	return s != nil && s.HasCap(cap)
}

// OpenStream opens a multiplexed stream with hdr to nodeUUID.
func (h *Hub) OpenStream(ctx context.Context, nodeUUID string, hdr proto.StreamHeader) (net.Conn, error) {
	s := h.session(nodeUUID)
	if s == nil {
		return nil, h.nodeNotConnectedErr(nodeUUID)
	}
	return s.openStream(ctx, hdr)
}

// CallNodeForTransfer issues a transfer-scoped RPC (bounded by the session
// epoch; long calls omit the ordinary 30-second management timeout).
func (h *Hub) CallNodeForTransfer(ctx context.Context, uuid, method string, params any, long bool) (json.RawMessage, error) {
	ctx, stopEpoch := h.withSessionEpoch(ctx)
	defer stopEpoch()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := h.session(uuid)
	if s == nil {
		return nil, h.nodeNotConnectedErr(uuid)
	}
	if long {
		return s.CallLong(ctx, method, params)
	}
	return s.Call(ctx, method, params)
}

// CallNodeLongWithTail issues a long RPC whose late refusal is still observed
// for tail after ctx ends (bounded by session close and StopSessions).
func (h *Hub) CallNodeLongWithTail(ctx context.Context, uuid, method string, params any, tail time.Duration, onLateRefusal func(error)) (json.RawMessage, error) {
	s := h.session(uuid)
	if s == nil {
		return nil, nodeNotConnected(uuid)
	}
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
		timer := time.NewTimer(tail)
		defer timer.Stop()
		select {
		case env := <-late.answer:
			if _, refusal := rpcAnswer(method, env); refusal != nil && onLateRefusal != nil {
				onLateRefusal(refusal)
			}
		case <-s.closed:
		case <-timer.C:
		case <-epoch.Done():
		}
	}()
	return raw, err
}

// AwaitReconnecting waits up to the tunnel reconnect budget for a recently
// seen node without a current session to register its next one.
func (h *Hub) AwaitReconnecting(ctx context.Context, uuid string) error {
	uuid = strings.TrimSpace(uuid)
	if uuid == "" {
		return nil
	}
	epoch, done, ok := h.sessionWork.begin()
	if !ok {
		return ErrSessionsStopped
	}
	defer done()
	waitCtx, cancel := context.WithTimeout(ctx, h.tunnelWaitBudget())
	defer cancel()
	stop := context.AfterFunc(epoch, cancel)
	defer stop()
	if _, _, err := h.awaitSession(ctx, waitCtx, uuid, nil); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if epoch.Err() != nil {
			return ErrSessionsStopped
		}
	}
	return nil
}

// BeginSessionWork registers work against the hub's session epoch.
func (h *Hub) BeginSessionWork() (context.Context, func(), bool) {
	return h.sessionWork.begin()
}

// TrackSessionWork runs fn in a goroutine counted by the hub's session work.
func (h *Hub) TrackSessionWork(fn func()) {
	h.trackSessionWork(fn)
}

// BeginObservedPeerTransfer starts peer transfer observation and event logging.
func (h *Hub) BeginObservedPeerTransfer(ctx context.Context, spec prepobs.PeerTransferSpec) (context.Context, func(error, bool)) {
	return h.beginObservedPeerTransfer(ctx, spec)
}

// ObservedArchiveRelayFor returns an observed data-lane relay function for a
// peer transfer between sourceUUID and targetUUID, or nil if relay is unavailable.
func (h *Hub) ObservedArchiveRelayFor(sourceUUID, targetUUID, kind, transferID string, onBusy func()) func(context.Context, string, string, any) (json.RawMessage, error) {
	return h.observeArchiveRelay(transferID, h.archiveRelayFor(sourceUUID, targetUUID, kind), onBusy)
}

// NodeNotConnectedErr returns the typed offline/reconnecting error for uuid.
func (h *Hub) NodeNotConnectedErr(uuid string) error {
	return h.nodeNotConnectedErr(uuid)
}
