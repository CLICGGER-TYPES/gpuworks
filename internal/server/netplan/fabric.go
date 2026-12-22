package netplan

import "gpuworks.ai/gpuworks/internal/proto"

// A card fabric owns its rail interpretation and probe protocol. Legacy
// RoCE probes use the empty wire protocol for compatibility with old agents.
type cardFabric struct {
	layer, protocol string
	describe        func(proto.AcceleratorPort) Rail
	direct          bool
}

var cardFabrics = map[string]cardFabric{
	TypeAcceleratorRDMA: {layer: LinkLayerRoCE, describe: func(p proto.AcceleratorPort) Rail { return describeAcceleratorRail(p, false) }},
	TypeAcceleratorHCCS: {layer: LinkLayerHCCS, protocol: proto.AcceleratorPingProtocolHCCS, describe: func(p proto.AcceleratorPort) Rail { return describeAcceleratorRail(p, true) }},
	TypeAcceleratorUB:   {layer: LinkLayerUB, protocol: proto.AcceleratorPingProtocolUB, describe: describeUB, direct: true},
}

// CardProtocol selects the agent's reachability test for this network.
func CardProtocol(t string) string { return cardFabrics[t].protocol }

// Direct reports whether the network needs matching physical endpoints
// for each pair of cards, as opposed to a routable per-card address.
func Direct(t string) bool { return cardFabrics[t].direct }

// DirectProtocol also identifies the transport when neither inventory
// contains the manually selected rails.
func DirectProtocol(protocol string) bool {
	for _, fabric := range cardFabrics {
		if fabric.protocol == protocol && fabric.direct {
			return true
		}
	}
	return false
}

// The physical state remains observable without a topology. Only a
// mapped, live endpoint makes a direct rail usable for placement.
func describeUB(p proto.AcceleratorPort) Rail {
	r := Rail{Name: p.Name, LinkLayer: LinkLayerUB}
	if p.UB == nil {
		return r
	}
	for _, link := range p.UB.Ports {
		switch link.State {
		case "UP":
			r.State = "UP"
			if p.UB.Domain != "" && link.EID != "" && link.Port != "" && link.PeerPort != "" {
				r.endpoints = p.UB
				r.SpeedGbps = max(r.SpeedGbps, link.SpeedGbps)
			}
		case "DOWN":
			if r.State == "" {
				r.State = "DOWN"
			}
		}
	}
	return r
}

// Direct reports whether this rail uses a different endpoint for each peer.
func (r Rail) Direct() bool { return r.LinkLayer == LinkLayerUB }

// DirectEndpoints matches the two independent inventories. A local link
// alone does not identify a usable remote endpoint.
func DirectEndpoints(left, right Rail) (string, string, bool) {
	a, b := left.endpoints, right.endpoints
	if a == nil || b == nil || a.Domain == "" || a.Domain != b.Domain || a.LocalID == b.LocalID {
		return "", "", false
	}
	for _, src := range a.Ports {
		if src.State != "UP" || src.PeerID != b.LocalID || src.EID == "" || src.Port == "" || src.PeerPort == "" {
			continue
		}
		for _, dst := range b.Ports {
			if dst.State == "UP" && dst.PeerID == a.LocalID && dst.Port == src.PeerPort && dst.PeerPort == src.Port && dst.EID != "" && src.EID != dst.EID {
				return src.EID, dst.EID, true
			}
		}
	}
	return "", "", false
}
