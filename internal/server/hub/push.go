package hub

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// SetEnginePorts gives the hub the controller's engine port range, which each
// state sync carries so agents report the host listeners inside it.
func (h *Hub) SetEnginePorts(ports func() proto.PortRange) { h.enginePorts = ports }

// PrepareRuntimeAssets verifies that every catalog runtime asset referenced
// by an instance to be launched is readable on this member, fetching its
// package on demand on a cluster member (ADR 0148 decision 5).
func (h *Hub) PrepareRuntimeAssets(assets []proto.RuntimeAsset) error {
	if h == nil || h.runtimeAssetLoader == nil {
		return nil
	}
	for _, asset := range assets {
		if len(asset.Content) > 0 || asset.PackageDigest == "" || asset.ModelID == "" {
			continue
		}
		if _, err := h.runtimeAssetLoader(asset.PackageDigest, asset.ModelID, asset.File); err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) hydrateRuntimeAssetContent(instances []proto.InstanceDesiredState) error {
	s.assetMu.RLock()
	defer s.assetMu.RUnlock()
	for instanceIndex := range instances {
		for assetIndex := range instances[instanceIndex].RuntimeAssets {
			asset := &instances[instanceIndex].RuntimeAssets[assetIndex]
			digest := strings.ToLower(strings.TrimSpace(asset.SHA256))
			if _, cached := s.assetDigests[digest]; cached || len(asset.Content) > 0 {
				continue
			}
			if s.hub == nil || s.hub.runtimeAssetLoader == nil || asset.PackageDigest == "" || asset.ModelID == "" {
				return fmt.Errorf("runtime asset %s has no content loader or persisted package reference", asset.File)
			}
			content, err := s.hub.runtimeAssetLoader(asset.PackageDigest, asset.ModelID, asset.File)
			if err != nil {
				return fmt.Errorf("load runtime asset %s for instance %s: %w", asset.File, instances[instanceIndex].UUID, err)
			}
			if asset.SizeBytes > 0 && int64(len(content)) != asset.SizeBytes {
				return fmt.Errorf("runtime asset %s size mismatch: got %d, want %d", asset.File, len(content), asset.SizeBytes)
			}
			actual := fmt.Sprintf("%x", sha256.Sum256(content))
			if actual != digest {
				return fmt.Errorf("runtime asset %s SHA-256 mismatch: got %s", asset.File, actual)
			}
			asset.Content = content
		}
	}
	return nil
}

func (s *Session) rememberAssetDigests(digests []string) {
	s.assetMu.Lock()
	defer s.assetMu.Unlock()
	for _, digest := range digests {
		digest = strings.ToLower(strings.TrimSpace(digest))
		if len(digest) == 64 && strings.Trim(digest, "0123456789abcdef") == "" {
			s.assetDigests[digest] = struct{}{}
		}
	}
}

func (s *Session) omitCachedAssetContent(instances []proto.InstanceDesiredState) {
	s.assetMu.RLock()
	defer s.assetMu.RUnlock()
	for instanceIndex := range instances {
		for assetIndex := range instances[instanceIndex].RuntimeAssets {
			digest := strings.ToLower(strings.TrimSpace(instances[instanceIndex].RuntimeAssets[assetIndex].SHA256))
			if _, cached := s.assetDigests[digest]; cached {
				instances[instanceIndex].RuntimeAssets[assetIndex].Content = nil
			}
		}
	}
}

// ---- server→agent RPC ----

// Call issues an RPC and waits for the response (or ctx/timeout).
//
// On a control-plane cluster member, a request-scoped read-only RPC carrying
// the request's admission wait budget W (ADR 0147 decision 4) is bounded by W
// so a briefly unreachable agent whose session is kept open by design does not
// hold the request until the ingress times out; when W expires while the caller
// is still waiting, it returns a coded retryable 503 NODE_RECONNECTING refusal
// without closing the session (GWKS-908). Archive decompression previews
// (RPCImagePreviewPath) keep their explicit scan deadline.
func (s *Session) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	timeout := rpccontext.Timeout(ctx, 30*time.Second)
	if s.hub != nil && s.hub.clusterMember && boundedClusterReadRPC(method) {
		if budget, ok := rpccontext.AdmissionWait(ctx); ok && budget < timeout {
			callCtx, cancel := context.WithTimeout(ctx, budget)
			defer cancel()
			raw, err := s.call(callCtx, method, params)
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) {
				return nil, messages.Retryable(
					messages.ErrorNodeReconnecting,
					2*time.Second,
					map[string]any{"node": s.NodeUUID},
					fmt.Sprintf("node %s did not answer within %s; retry shortly", s.NodeUUID, budget),
				).Because("node_reconnecting").Wrapping(context.DeadlineExceeded)
			}
			return raw, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return s.call(ctx, method, params)
}

func boundedClusterReadRPC(method string) bool {
	return proto.ReadOnlyRPC(method) && method != proto.RPCImagePreviewPath
}

// CallLong issues a cancellable RPC without the ordinary 30-second management
// timeout. It is used only for operations such as multi-terabyte model sync.
func (s *Session) CallLong(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return s.call(ctx, method, params)
}

func (s *Session) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	raw, _, err := s.exchange(ctx, method, params, false)
	return raw, err
}

// dispatchRPCResp routes an rpc.resp to the waiting caller.
func (s *Session) dispatchRPCResp(env proto.Envelope) {
	s.pendMu.Lock()
	ch := s.pending[env.ID]
	s.pendMu.Unlock()
	if ch != nil {
		select {
		case ch <- env:
		default:
		}
	}
}

type rpcRequest struct {
	Method string `json:"method"`
	Params any    `json:"params,omitempty"`
}

type rpcResponse struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
	// Code and Params are the agent's proto.RPCCoder refusal; agents older
	// than codes send neither (see remoteRPCError).
	Code   string         `json:"code,omitempty"`
	Params map[string]any `json:"params,omitempty"`
}

// ---- hub-level routing ----

// session returns the live session for a node UUID, or nil.
func (h *Hub) session(uuid string) *Session {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.sessions[uuid]
}

// Online reports whether a node currently has a live session.
func (h *Hub) Online(uuid string) bool { return h.session(uuid) != nil }

// InitialStateSettled reports whether a node's current session is past its
// first full desired-state replay: sent, or given up on (a failed build
// releases the session's buffered updates all the same). A session is online
// before that replay is built, on its own goroutine (serveSession), so a row
// written between the two can still reach the agent in that replay.
func (h *Hub) InitialStateSettled(uuid string) bool {
	s := h.session(uuid)
	return s != nil && s.initialPushFinished()
}

// PushToNode sends an incremental desired-state update to a node if connected.
func (h *Hub) PushToNode(uuid string, su proto.StateUpdate) error {
	s := h.session(uuid)
	if s == nil {
		return errors.New("node not connected: " + uuid)
	}
	return s.PushUpdate(su)
}

// SyncNode re-sends the full desired state to a node (used after big
// changes). It is for callers that serve no request (the controller, the
// benchmark executor); a request's handler calls SyncNodeContext.
func (h *Hub) SyncNode(uuid string) error {
	return h.SyncNodeContext(context.Background(), uuid)
}

// SyncNodeContext is SyncNode for a request: the replay changes what the
// node runs, so it is marked on ctx's write ledger before it is sent, like a
// node RPC that is not read-only (ADR 0147 decision 3 B). A node without a
// session is sent nothing and nothing is marked.
func (h *Hub) SyncNodeContext(ctx context.Context, uuid string) error {
	s := h.session(uuid)
	if s == nil {
		return errors.New("node not connected: " + uuid)
	}
	rpccontext.Sending(ctx, rpccontext.RPCSend)
	return s.pushInitialState()
}

// OpenTunnel opens a data-plane stream to a node's agent, which bridges it to
// dst (e.g. 127.0.0.1:30000). Returns a net.Conn (the yamux stream).
//
// It rides an agent reconnect: every wait it meets — for the node's session,
// for that session's data lane, for the node's next session — shares one
// budget, dataLaneReattachWait, never longer than ctx (see openTunnel).
func (h *Hub) OpenTunnel(ctx context.Context, nodeUUID, dst string) (net.Conn, error) {
	return h.openTunnel(ctx, nodeUUID, proto.StreamHeader{Kind: proto.StreamTunnel, Dst: dst})
}

// OpenLogtail opens a log stream for an instance (ref = instance uuid). The
// returned conn yields the container's log bytes; close it to stop following.
func (h *Hub) OpenLogtail(ctx context.Context, nodeUUID, ref string) (net.Conn, error) {
	s := h.session(nodeUUID)
	if s == nil {
		return nil, h.nodeNotConnectedErr(nodeUUID)
	}
	return s.openStream(ctx, proto.StreamHeader{Kind: proto.StreamLogtail, Ref: ref})
}

// OpenLargeFileRead opens a bounded single-file read from a node's agent (path
// = absolute path on that node). The returned conn yields the file's bytes and
// ends at EOF; close it to abandon the transfer.
//
// It requires an already-attached data lane rather than waiting for one: the
// point of this stream is to move a file of up to proto.LargeFileReadMaxBytes
// without it sharing a connection with the node's heartbeats, status and
// desired state, and the caller treats "no lane" as "no fetch" and takes its
// other path immediately, so a multi-second wait here would only delay that
// fallback. Falling back to ctrl itself is refused unconditionally, in both
// the "none" and "detached" states.
func (h *Hub) OpenLargeFileRead(ctx context.Context, nodeUUID, path string) (net.Conn, error) {
	s := h.session(nodeUUID)
	if s == nil {
		return nil, errors.New("node not connected: " + nodeUUID)
	}
	if s.DataLaneState() != "attached" {
		return nil, errors.New("node " + nodeUUID + " has no data lane for a file transfer")
	}
	return s.openStream(ctx, proto.StreamHeader{Kind: proto.StreamLargeFileRead, Dst: path})
}

// OpenTerminal opens an interactive pty stream on a node's agent. The returned
// conn carries terminal frames (see proto.TermData and friends) in both
// directions; close it to end the session.
//
// Initial window size and the teardown grace period travel in the header so the
// agent needs no settings of its own, and so the shell starts at the right size
// rather than redrawing after the first resize frame.
func (h *Hub) OpenTerminal(nodeUUID, target, ref string, rows, cols uint16, graceSec int) (net.Conn, error) {
	s := h.session(nodeUUID)
	if s == nil {
		return nil, h.nodeNotConnectedErr(nodeUUID)
	}
	if target == "" {
		target = proto.TermTargetHost
	}
	// Terminal always rides ctrl (proto.LaneFor(StreamTerminal) == LaneCtrl), so
	// it never waits on the data lane; context.Background() here only feeds
	// yamux's OpenStream and never blocks.
	return s.openStream(context.Background(), proto.StreamHeader{
		Kind: proto.StreamTerminal, Target: target, Ref: ref,
		Rows: rows, Cols: cols, GraceSec: graceSec,
	})
}

// NodeCaps returns the capabilities a connected agent advertised, or nil when
// the node is not connected. The terminal entry point is greyed out for agents
// that predate webterm rather than opening a session that can only go blank.
func (h *Hub) NodeCaps(nodeUUID string) []string {
	s := h.session(nodeUUID)
	if s == nil {
		return nil
	}
	return s.Caps()
}

// CallNode issues an RPC to a node's agent.
func (h *Hub) CallNode(ctx context.Context, uuid, method string, params any) (json.RawMessage, error) {
	s := h.session(uuid)
	if s == nil {
		return nil, h.nodeNotConnectedErr(uuid)
	}
	result, err := s.Call(ctx, method, params)
	if method == proto.RPCNodeConnectionDiagnostics && h.session(uuid) != s {
		return nil, errors.New("connection changed during diagnostics")
	}
	return result, err
}

// OpenDiagnosticsRead opens a node's part of a diagnostics collection: a tar
// of the agent's log and the named debug sessions' files, which the agent
// chooses (proto.StreamDiagnosticsRead).
func (h *Hub) OpenDiagnosticsRead(ctx context.Context, nodeUUID string, sessions []string) (net.Conn, error) {
	s := h.session(nodeUUID)
	if s == nil {
		return nil, errors.New("node not connected: " + nodeUUID)
	}
	return s.openStream(ctx, proto.StreamHeader{Kind: proto.StreamDiagnosticsRead, Ref: strings.Join(sessions, ",")})
}
