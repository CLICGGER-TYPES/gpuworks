package network

import (
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// PeerRelayAllowed permits archive traffic over the management connection only
// when both nodes allow that network to carry storage synchronization.
func PeerRelayAllowed(source, target *store.Node) bool {
	return source != nil && target != nil &&
		!Node(*source).RolesOff[netplan.RoleStorageSync] &&
		!Node(*target).RolesOff[netplan.RoleStorageSync]
}

// PeerRelayAllowedByID evaluates PeerRelayAllowed for two persisted node IDs.
func (s *Service) PeerRelayAllowedByID(sourceID, targetID uint) bool {
	if s == nil || s.store == nil {
		return false
	}
	source, err := s.store.NodeByID(sourceID)
	if err != nil {
		return false
	}
	target, err := s.store.NodeByID(targetID)
	if err != nil {
		return false
	}
	return PeerRelayAllowed(source, target)
}
