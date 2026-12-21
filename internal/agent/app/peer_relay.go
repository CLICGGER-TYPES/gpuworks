package app

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"time"

	agentmodelsync "gpuworks.ai/gpuworks/internal/agent/modelsync"
	"gpuworks.ai/gpuworks/internal/proto"
)

// nodeRelay owns relayed peer transfers between nodes: it attaches to either
// the model or image owner's transfer without parsing their payloads (ADR 0066).
type nodeRelay struct {
	deps relayDeps
}

type relayDeps struct {
	sendModelRelay     func(context.Context, json.RawMessage, net.Conn) (any, error)
	sendImageRelay     func(context.Context, json.RawMessage, net.Conn) (any, error)
	probeImageRelay    func(context.Context, json.RawMessage, net.Conn) (any, error)
	attachModelRelay   func(transferID string) (*agentmodelsync.Receiver, func())
	attachImageRelay   func(transferID string) (*agentmodelsync.Receiver, func())
	modelRelayAttached func(transferID string) <-chan struct{}
	imageRelayAttached func(transferID string) <-chan struct{}
}

func (n *NodeRuntime) relayWork() *nodeRelay {
	return &nodeRelay{deps: relayDeps{
		sendModelRelay:     n.modelWork().modelSyncSend,
		sendImageRelay:     n.imageWork().relaySend,
		probeImageRelay:    n.imageWork().relayProbe,
		attachModelRelay:   n.modelWork().attachRelay,
		attachImageRelay:   n.imageWork().attachRelay,
		modelRelayAttached: n.modelWork().relayAttached,
		imageRelayAttached: n.imageWork().relayAttached,
	}}
}

var relayHandlers = map[string]func(*nodeRelay, context.Context, json.RawMessage) (any, error){
	proto.RPCPeerRelayWaitClosed: (*nodeRelay).rpcPeerRelayWaitClosed,
}

func (r *nodeRelay) handler(method string) func(context.Context, json.RawMessage) (any, error) {
	if handle := relayHandlers[method]; handle != nil {
		return func(ctx context.Context, raw json.RawMessage) (any, error) { return handle(r, ctx, raw) }
	}
	return nil
}

// StreamPeerSend retains the direct protocol and reports its result on ctrl.
func (n *NodeRuntime) StreamPeerSend(ctx context.Context, method string, params json.RawMessage, raw net.Conn) (any, error) {
	return n.relayWork().streamPeerSend(ctx, method, params, raw)
}

func (r *nodeRelay) streamPeerSend(ctx context.Context, method string, params json.RawMessage, raw net.Conn) (any, error) {
	if raw == nil {
		return nil, peerRefusal(proto.ErrorPeerTransferFailed, errors.New("peer relay connection is required"))
	}
	defer raw.Close()
	switch method {
	case proto.RPCModelSyncSend:
		return relayModelSend(ctx, params, raw, r.deps.sendModelRelay)
	case proto.RPCImageSyncSend:
		return r.deps.sendImageRelay(ctx, params, raw)
	case proto.RPCImageSyncProbe:
		return r.deps.probeImageRelay(ctx, params, raw)
	case proto.RPCModelSyncProbe:
		return relayModelProbe(ctx, params, raw)
	default:
		return nil, peerRefusal(proto.ErrorPeerTransferFailed, errors.New("unsupported peer relay method"))
	}
}

// relayModelProbe checks a relayed connection reaches the receiving node's
// model listener when the server allowed the transfer to be relayed. A probe
// starts no copy, so its refusal ends none and is the probe's own answer.
func relayModelProbe(ctx context.Context, params json.RawMessage, raw net.Conn) (any, error) {
	var p proto.ModelSyncSendParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	if !p.AllowRelay {
		return nil, errors.New("peer relay is not authorized")
	}
	if err := agentmodelsync.ProbeOnConnWithMagic(ctx, raw, p.Token, p.Fingerprint, "GPUWORKS-MODEL/1"); err != nil {
		return nil, err
	}
	return map[string]string{"state": "ready"}, nil
}

// relayModelSend sends a model over a relayed connection when the server
// allowed the transfer to be relayed.
func relayModelSend(ctx context.Context, params json.RawMessage, raw net.Conn, send func(context.Context, json.RawMessage, net.Conn) (any, error)) (any, error) {
	var p proto.ModelSyncSendParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, peerRefusal(proto.ErrorPeerTransferFailed, err)
	}
	if !p.AllowRelay {
		return nil, peerRefusal(proto.ErrorPeerTransferFailed, errors.New("model relay is not authorized"))
	}
	return send(ctx, params, raw)
}

type peerReceiverConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *peerReceiverConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

func (c *peerReceiverConn) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return nil
}

// PeerRelayReceiver resolves only a live transfer's private local listener.
// The caller supplies no network destination and cannot turn this into a proxy.
func (n *NodeRuntime) PeerRelayReceiver(ctx context.Context, kind, transferID string) (net.Conn, error) {
	return n.relayWork().peerRelayReceiver(ctx, kind, transferID)
}

func (r *nodeRelay) peerRelayReceiver(ctx context.Context, kind, transferID string) (net.Conn, error) {
	if transferID == "" {
		return nil, errors.New("peer relay requires transfer_id")
	}
	var receiver *agentmodelsync.Receiver
	var release func()
	switch kind {
	case "model":
		receiver, release = r.deps.attachModelRelay(transferID)
	case "image":
		receiver, release = r.deps.attachImageRelay(transferID)
	default:
		return nil, errors.New("unsupported peer relay receiver kind")
	}
	if receiver == nil {
		return nil, errors.New("peer relay transfer is unavailable or already attached")
	}
	raw, err := receiver.DialLocal(ctx)
	if err != nil {
		release()
		return nil, err
	}
	return &peerReceiverConn{Conn: raw, release: release}, nil
}

// rpcPeerRelayWaitClosed acknowledges that the target stream has released its
// transfer attachment. This makes a following probe/send independent of wire
// scheduling between the control and data lanes.
func (r *nodeRelay) rpcPeerRelayWaitClosed(ctx context.Context, params json.RawMessage) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var p proto.PeerRelayWaitClosedParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	if p.TransferID == "" {
		return nil, errors.New("peer relay wait requires transfer_id")
	}
	var done <-chan struct{}
	switch p.Kind {
	case "model":
		done = r.deps.modelRelayAttached(p.TransferID)
	case "image":
		done = r.deps.imageRelayAttached(p.TransferID)
	default:
		return nil, errors.New("unsupported peer relay receiver kind")
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return proto.PeerRelayReady{}, nil
}
