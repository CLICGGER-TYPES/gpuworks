package hub

import (
	"encoding/json"
	"errors"
	"slices"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ErrAccessAddressNodeOffline is returned when pushing an access-address update
// to a node with no active session on this hub.
var ErrAccessAddressNodeOffline = errors.New("node offline")

// AccessAddressHooks connects hub sessions to the access-address converger and
// entry-proof verifier without coupling hub to internal/server/accessaddress.
type AccessAddressHooks struct {
	// ActiveURL returns the currently saved access address URL ("" if unset).
	ActiveURL func() string
	// DesiredFor returns the Registered.AccessAddress payload for a connecting
	// node (nil for agents without CapAccessAddress).
	DesiredFor func(nodeUUID, dialedURL string, caps []string, status *proto.AccessAddressStatus) *proto.AccessAddress
	// OnHello notifies the converger of a node's handshake facts and status.
	OnHello func(nodeID uint, nodeUUID, nodeName, connectMode, dialedURL string, kubeClusterID, slurmClusterID uint, caps []string, status *proto.AccessAddressStatus)
	// OnStatus notifies the converger when an agent sends access.address.status.
	OnStatus func(nodeUUID string, status proto.AccessAddressStatus)
	// OnDisconnect notifies the converger when a session leaves the hub.
	OnDisconnect func(nodeUUID string)
	// VerifyProof validates an agent's access.address.verify payload.
	VerifyProof func(req proto.AccessAddressVerifyRequest) proto.AccessAddressVerifyResult
}

// SetAccessAddressHooks installs the access-address convergence and proof
// verification callbacks on Hub. Call before serving agent connections.
func (h *Hub) SetAccessAddressHooks(hooks *AccessAddressHooks) {
	h.accessAddress = hooks
}

// PushAccessAddress sends a TAccessAddress envelope to an online capable agent.
func (h *Hub) PushAccessAddress(nodeUUID string, desired proto.AccessAddress) error {
	s := h.session(nodeUUID)
	if s == nil {
		return ErrAccessAddressNodeOffline
	}
	if !slices.Contains(s.caps, proto.CapAccessAddress) {
		return nil
	}
	return s.send(proto.TAccessAddress, 0, desired)
}

// AccessAddressStatus returns the last unpersisted access-address status
// reported by nodeUUID's active session, or nil.
func (h *Hub) AccessAddressStatus(nodeUUID string) *proto.AccessAddressStatus {
	s := h.session(nodeUUID)
	if s == nil {
		return nil
	}
	if st := s.accessAddressStatus.Load(); st != nil {
		cp := *st
		return &cp
	}
	return nil
}

// SessionCaps returns a copy of the capabilities advertised by nodeUUID's
// active session, or nil if offline.
func (h *Hub) SessionCaps(nodeUUID string) []string {
	s := h.session(nodeUUID)
	if s == nil {
		return nil
	}
	return slices.Clone(s.caps)
}

func (s *Session) onAccessAddressHandshake(n *store.Node, hello proto.Hello) *proto.AccessAddress {
	if hello.AccessAddress != nil {
		cp := *hello.AccessAddress
		s.accessAddressStatus.Store(&cp)
	}
	hooks := s.hub.accessAddress
	if hooks == nil {
		return nil
	}
	if hooks.OnHello != nil {
		hooks.OnHello(n.ID, n.UUID, n.Name, hello.ConnectMode, s.dialedServerURL, n.KubeClusterID, n.SlurmClusterID, s.caps, hello.AccessAddress)
	}
	if hooks.DesiredFor == nil || !slices.Contains(s.caps, proto.CapAccessAddress) {
		return nil
	}
	return hooks.DesiredFor(n.UUID, s.dialedServerURL, s.caps, hello.AccessAddress)
}

func (s *Session) handleAccessAddressVerify(env proto.Envelope) {
	if !s.verifyInFlight.CompareAndSwap(false, true) {
		_ = s.send(proto.TAccessAddressVerifyResult, env.ID, proto.AccessAddressVerifyResult{
			OK:     false,
			Reason: proto.AccessAddressReasonBusy,
		})
		return
	}
	go func() {
		defer s.verifyInFlight.Store(false)
		var req proto.AccessAddressVerifyRequest
		if err := json.Unmarshal(env.D, &req); err != nil {
			_ = s.send(proto.TAccessAddressVerifyResult, env.ID, proto.AccessAddressVerifyResult{
				OK:     false,
				Reason: proto.AccessAddressReasonProofRejected,
			})
			return
		}
		res := proto.AccessAddressVerifyResult{
			OK:     false,
			Reason: proto.AccessAddressReasonProofRejected,
		}
		if s.hub.accessAddress != nil && s.hub.accessAddress.VerifyProof != nil {
			res = s.hub.accessAddress.VerifyProof(req)
		}
		_ = s.send(proto.TAccessAddressVerifyResult, env.ID, res)
	}()
}

func (s *Session) handleAccessAddressStatus(raw json.RawMessage) {
	var st proto.AccessAddressStatus
	if err := json.Unmarshal(raw, &st); err != nil {
		s.hub.log.Warn("bad access.address.status", "node", s.NodeUUID, "err", err)
		return
	}
	cp := st
	s.accessAddressStatus.Store(&cp)
	if s.hub.accessAddress != nil && s.hub.accessAddress.OnStatus != nil {
		s.hub.accessAddress.OnStatus(s.NodeUUID, st)
	}
}
