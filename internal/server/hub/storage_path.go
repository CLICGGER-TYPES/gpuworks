package hub

import (
	"gpuworks.ai/gpuworks/internal/server/netplan"
)

// Networks answers the hub's network questions; the app wires
// internal/server/network's Service in.
type Networks interface {
	// StoragePath picks the network a direct copy from source to target uses.
	StoragePath(sourceID, targetID uint) (netplan.StoragePath, error)
	// ServingIP is where a node runs its serving forwarder, "" for none.
	ServingIP(nodeID uint) string
}

// SetNetworks replaces the network service. The app passes the one every
// component shares, so they all read the same catalog.
func (h *Hub) SetNetworks(n Networks) { h.networks = n }
