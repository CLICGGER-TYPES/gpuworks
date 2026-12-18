package api

import (
	"slices"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// nodeSleepOrderGen reports whether a node's connected agent echoes sleep/wake
// command generation numbers (proto.CapSleepOrderGen). An online agent that
// does not advertise the capability is flagged with AGENT_UPGRADE_REQUIRED so
// operators know to upgrade it; an offline node is unknown.
func nodeSleepOrderGen(online bool, caps []string) *dto.NodeSleepOrderGen {
	switch {
	case !online:
		return &dto.NodeSleepOrderGen{Status: containerLimitsUnknown}
	case slices.Contains(caps, proto.CapSleepOrderGen):
		return &dto.NodeSleepOrderGen{Status: containerLimitsSupported}
	}
	return &dto.NodeSleepOrderGen{Status: containerLimitsUnsupported, Code: messages.ErrorAgentUpgradeRequired}
}

// fillNodeSleepOrderGen sets each node's sleep-order generation capability;
// without a hub every node is unknown.
func (a *apiHandlers) fillNodeSleepOrderGen(out []dto.Node) {
	for i := range out {
		online := out[i].State == store.NodeStateOnline && a.d.NodeCaps != nil
		var caps []string
		if online {
			caps = a.d.NodeCaps(out[i].UUID)
		}
		out[i].SleepOrderGen = nodeSleepOrderGen(online, caps)
	}
}
