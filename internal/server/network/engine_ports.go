package network

import (
	"encoding/json"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// TakenEnginePorts are the host ports of a node an engine cannot bind: the
// ports its instances hold, a stopped one's aside, and the listeners inside
// the engine port range its agent last reported (inv; nil when none). Engines
// run on the host network, so placement allocates around both, and the deploy
// preview reports a port a manual command states among them.
func TakenEnginePorts(inv *proto.NetInventory, instances []store.Instance) map[int]bool {
	taken := map[int]bool{}
	for _, instance := range instances {
		if instance.State == proto.InstStopped {
			continue
		}
		var ports []int
		if err := json.Unmarshal([]byte(instance.Ports), &ports); err != nil {
			continue
		}
		for _, port := range ports {
			taken[port] = true
		}
	}
	if inv != nil {
		for _, port := range inv.EnginePortListeners {
			taken[port] = true
		}
	}
	return taken
}

// RequestedPortTaken reports whether port, the API port a deployment's own
// command states, cannot be its instance's on the node: an instance holds it
// whose engine may still be listening - any state but stopped and failed, a
// replica of the same deployment draining for a restart included - or the
// agent reports a listener on it. A failed attempt does not: its engine is
// gone, and a deployment's failed attempt holds the very port its retry asks
// for again. A listener outside the engine port range is not reported; the
// agent refuses that launch (proto.ErrorEnginePortRefused) instead.
func RequestedPortTaken(inv *proto.NetInventory, instances []store.Instance, port int) bool {
	if port <= 0 {
		return false
	}
	holders := make([]store.Instance, 0, len(instances))
	for _, instance := range instances {
		if instance.State != proto.InstFailed {
			holders = append(holders, instance)
		}
	}
	return TakenEnginePorts(inv, holders)[port]
}
