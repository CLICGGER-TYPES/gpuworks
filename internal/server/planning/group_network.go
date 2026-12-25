package planning

import (
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A group's collectives run in the library its accelerators bring, and that
// library decides which kind of network can carry them. Accelerators whose
// cards own network ports (accelerator.CardNetworkOf: Ascend) move data
// between hosts only on those ports: there is no switch that sends it over a
// host interface and no fallback, so a group that starts on any other network
// fails at its first collective (docs/adr/0030-network-objects.md).

// CheckGroupNetwork reports why the network a multi-node group shares cannot
// carry its collectives: nodes whose cards own network ports need an
// accelerator network, a node on one must have a card on it, and a host
// RDMA network needs a runtime that can hand the verbs devices to a
// container, which udocker cannot. A single node has no collective across
// hosts and always passes.
func CheckGroupNetwork(nodes []store.Node, group netplan.Group) error {
	if len(nodes) < 2 {
		return nil
	}
	onCards := netplan.IsAccelerator(group.Network.Type)
	for _, node := range nodes {
		if transport, ok := accelerator.CrossHostTransportOf(node.GPUVendor); ok {
			if err := checkRankTransport(node, group, transport); err != nil {
				return err
			}
		}
		if _, cards := accelerator.CardNetworkOf(node.GPUVendor); cards && !onCards {
			return messages.NewProductError(messages.ErrorComputeNetworkAcceleratorRequired,
				fmt.Sprintf("node %s runs %s accelerators, whose collectives across hosts need an accelerator network; the group shares %s", node.DisplayName(), accelerator.NormalizeVendor(node.GPUVendor), group.Network.Name),
				map[string]any{"node": node.DisplayName(), "network": group.Network.Name})
		}
		if err := checkCards(node, group); err != nil {
			return err
		}
		if group.Network.Type == netplan.TypeHostRDMA && node.RuntimeDriver == "udocker" {
			return messages.NewProductError(messages.ErrorComputeNetworkRuntime,
				fmt.Sprintf("node %s runs udocker, which cannot expose RDMA devices for compute network %s", node.DisplayName(), group.Network.Name),
				map[string]any{"node": node.DisplayName(), "network": group.Network.Name, "runtime": node.RuntimeDriver})
		}
	}
	return checkDirectNetwork(nodes, group, nil)
}

func checkRankTransport(node store.Node, group netplan.Group, transport accelerator.CrossHostTransport) error {
	rank := group.Ranks[node.ID]
	params := map[string]any{"node": node.DisplayName()}
	if transport.NeedsHostRDMA {
		if group.Network.Type != netplan.TypeHostRDMA || len(rank.HCAs) == 0 {
			return messages.NewProductError(messages.ErrorRankHostRDMA, "an active host RDMA rail is required", params)
		}
		if rank.Interface == "" || rank.Interface == "lo" {
			return messages.NewProductError(messages.ErrorRankComputeInterface, "a routable compute interface is required", params)
		}
	}
	if inv := network.Inventory(node); inv != nil {
		if ready, observed := inv.CrossHostDevices[transport.Device]; observed && !ready {
			params["device"] = transport.Device
			return messages.NewProductError(messages.ErrorRankTransportDevice, "cross-host device unavailable", params)
		}
	}
	return nil
}

// CheckPDNetwork reports why the network a PD group shares cannot carry its
// KV transfer in this mode. A mode whose transport is HCCL needs an
// accelerator network as soon as the group spans hosts; a mode whose
// transport drives host devices (UCX, Mooncake) cannot use one. On an
// accelerator network an HCCL rank's bootstrap host interface and address
// must be the pair the node reported, because HCCL uses them for the socket
// handshake before moving data on the cards' ports. A sleepable deployment
// cannot move its KV over such a transport on a host RDMA network: NIXL
// registers the engine's KV cache with the NIC, and once the engine has slept
// it cannot allocate that memory again (wake_up: CUDA out of memory, measured
// with dma-buf registration; collectives over the same NIC sleep fine, they
// register buffers of their own). Mooncake registers the KV cache with the NIC
// the same way, so it is refused alike.
func CheckPDNetwork(mode pdmode.Mode, nodes []store.Node, group netplan.Group, sleepable bool, pd *PDPlacement) error {
	onCards := netplan.IsAccelerator(group.Network.Type)
	params := map[string]any{"mode": mode.Name, "network": group.Network.Name}
	switch {
	case mode.Transport == pdmode.TransportHCCL && len(nodes) > 1 && !onCards:
		return messages.NewProductError(messages.ErrorPDNetworkAcceleratorRequired,
			fmt.Sprintf("PD mode %s moves KV on the accelerator fabric, so a group across hosts needs an accelerator network; the group shares %s", mode.Name, group.Network.Name), params)
	case mode.Transport == pdmode.TransportMooncakeRDMA && group.Network.Type != netplan.TypeHostRDMA:
		return messages.NewProductError(messages.ErrorPDNetworkRDMARequired,
			fmt.Sprintf("PD mode %s moves KV over RDMA, so its nodes need a host RDMA compute network, even on one host; the group shares %q", mode.Name, group.Network.Name), params)
	case mode.Transport.OnHostNetwork() && onCards:
		return messages.NewProductError(messages.ErrorPDNetworkHostRequired,
			fmt.Sprintf("PD mode %s moves KV over %s, which needs a host network; the group shares accelerator network %s", mode.Name, mode.Transport, group.Network.Name), params)
	case sleepable && mode.Transport.OnHostNetwork() && group.Network.Type == netplan.TypeHostRDMA:
		return messages.NewProductError(messages.ErrorPDSleepRDMAUnsupported,
			fmt.Sprintf("a sleepable PD deployment cannot move KV over RDMA network %s: the KV cache registered with the NIC cannot be allocated again after sleep; turn sleep off or use an Ethernet compute network", group.Network.Name), params)
	}
	for _, node := range nodes {
		if mode.RuntimeFeature != "" {
			vendor := pdNodeVendor(&node, mode)
			if !accelerator.SupportsRuntimeFeature(vendor, node.RuntimeDriver, mode.RuntimeFeature) {
				targets := strings.Join(accelerator.FeatureRuntimes(vendor, mode.RuntimeFeature), ", ")
				return messages.NewProductError(messages.ErrorPDMooncakeRuntime,
					fmt.Sprintf("PD mode %s requires one of [%s] on %s", mode.Name, targets, node.DisplayName()),
					map[string]any{"mode": mode.Name, "node": node.DisplayName(), "runtimes": targets})
			}
		}
		if mode.Transport == pdmode.TransportMooncakeRDMA {
			rank := group.Ranks[node.ID]
			if _, err := PeerHost(rank.IP); err != nil || len(rank.HCAs) == 0 {
				return messages.NewProductError(messages.ErrorPDRDMAEndpoint,
					fmt.Sprintf("node %s needs a routable address and an HCA on %s", node.DisplayName(), group.Network.Name),
					map[string]any{"node": node.DisplayName(), "network": group.Network.Name})
			}
		}
	}
	if len(nodes) > 1 {
		for _, node := range nodes {
			if err := checkCards(node, group); err != nil {
				return err
			}
		}
	}
	if mode.Transport == pdmode.TransportHCCL && onCards {
		for _, node := range nodes {
			if err := checkBootstrap(node, group, mode); err != nil {
				return err
			}
		}
	}
	return checkDirectNetwork(nodes, group, pd)
}

// checkBootstrap refuses an accelerator PD rank whose resolved bootstrap pair
// is absent from the node's last reported inventory. The node may have no
// inventory (older agents and synthetic fixtures), in which case the resolved
// pair is trusted. Pinned pairs can otherwise survive resolution with only a
// warning, and on Ascend that leaves the deployment running with HCCL
// pointing at an interface or address that does not exist. It runs only for
// HCCL on an accelerator network: a host-network transport cannot use an
// accelerator network at all, and the IPC transport copies inside one host
// without a host bootstrap pair. One host's loopback fallback is not exempt:
// a group's ranks are separate hosts whenever the group spans them, and a
// pinned address the whole group resolves to loopback is the same mistake.
func checkBootstrap(node store.Node, group netplan.Group, mode pdmode.Mode) error {
	inv := network.Inventory(node)
	if inv == nil {
		return nil
	}
	resolved, ok := group.Ranks[node.ID]
	if !ok {
		return nil
	}
	if bootstrapReported(inv, resolved.Interface, resolved.IP) {
		return nil
	}
	params := map[string]any{"mode": mode.Name, "network": group.Network.Name, "node": node.DisplayName(), "interface": resolved.Interface, "ip": resolved.IP}
	return messages.NewProductError(messages.ErrorPDNetworkBootstrapMismatch,
		fmt.Sprintf("node %s reports no interface %q with address %q for accelerator PD network %s, so HCCL cannot use the resolved bootstrap endpoint", node.DisplayName(), resolved.Interface, resolved.IP, group.Network.Name), params)
}

// bootstrapReported reports whether the inventory lists the interface and
// one of its addresses matches ip. Both halves must belong to the same
// interface: an interface name combined with another interface's address is
// not a usable bootstrap endpoint.
func bootstrapReported(inv *proto.NetInventory, iface, ip string) bool {
	if iface == "" || ip == "" {
		return false
	}
	for _, candidate := range inv.Interfaces {
		if candidate.Name != iface {
			continue
		}
		for _, addr := range candidate.Addrs {
			parsed, _, err := net.ParseCIDR(addr)
			if err == nil && parsed.String() == ip {
				return true
			}
		}
	}
	return false
}

// checkCards refuses a node that is on an accelerator network without a
// usable card on it.
func checkCards(node store.Node, group netplan.Group) error {
	if !netplan.IsAccelerator(group.Network.Type) || len(group.Ranks[node.ID].HCAs) > 0 {
		return nil
	}
	return messages.NewProductError(messages.ErrorComputeNetworkNoCards,
		fmt.Sprintf("node %s has no accelerator card on compute network %s", node.DisplayName(), group.Network.Name),
		map[string]any{"node": node.DisplayName(), "network": group.Network.Name})
}

// A rank talks to the other ranks of its unit for collectives, and to
// the opposite PD role for KV. Ordinary TP ranks all belong to one unit.
type directRank struct {
	node  string
	role  string
	unit  int
	rails []netplan.Rail
}

// Pinned and allocated cards must belong to the same network selection.
// Before allocation an automatic rank can use any candidate on its node.
func directCards(node *store.Node, networkName string, candidates []string, indexes []int) ([]string, error) {
	if len(indexes) == 0 {
		return candidates, nil
	}
	names := make([]string, 0, len(indexes))
	for _, index := range indexes {
		card := accelerator.PortRailName(node.GPUVendor, index)
		if !slices.Contains(candidates, card) {
			return nil, messages.NewProductError(messages.ErrorComputeNetworkCardUnavailable,
				fmt.Sprintf("card %s on %s is unavailable on network %s", card, node.DisplayName(), networkName),
				map[string]any{"node": node.DisplayName(), "card": card, "network": networkName})
		}
		names = append(names, card)
	}
	return names, nil
}

// Keep the cards of different ranks on a shared host separate. A pin on
// one unit must neither restrict another unit nor escape validation.
func (pd *PDPlacement) directRanks(node *store.Node, group netplan.Group) ([]directRank, error) {
	inv := network.Inventory(*node)
	candidates := group.Ranks[node.ID].HCAs
	if pd == nil {
		return []directRank{{node: node.DisplayName(), rails: netplan.Rails(inv, group.Network.Type, candidates)}}, nil
	}
	var out []directRank
	for _, role := range slices.Sorted(maps.Keys(pd.Roles)) {
		for u, unit := range pd.Units(role) {
			for _, rank := range unit.Ranks() {
				if rank.NodeUUID != node.UUID {
					continue
				}
				names, err := directCards(node, group.Network.Name, candidates, rank.GPUIndexes)
				if err != nil {
					return nil, err
				}
				out = append(out, directRank{node: node.DisplayName(), role: role, unit: u, rails: netplan.Rails(inv, group.Network.Type, names)})
			}
		}
	}
	return out, nil
}

func checkDirectNetwork(nodes []store.Node, group netplan.Group, pd *PDPlacement) error {
	if len(nodes) < 2 || !netplan.Direct(group.Network.Type) {
		return nil
	}
	var previous []directRank
	for i := range nodes {
		ranks, err := pd.directRanks(&nodes[i], group)
		if err != nil {
			return err
		}
		for _, a := range previous {
			for _, b := range ranks {
				if a.role == b.role && a.unit != b.unit {
					continue
				}
				if err := checkDirectPair(a, b, group.Network.Name); err != nil {
					return err
				}
			}
		}
		previous = append(previous, ranks...)
	}
	return nil
}

func checkDirectPair(a, b directRank, networkName string) error {
	for _, src := range a.rails {
		for _, dst := range b.rails {
			if _, _, ok := netplan.DirectEndpoints(src, dst); !ok {
				left, right := a.node+"/"+src.Name, b.node+"/"+dst.Name
				return messages.NewProductError(messages.ErrorComputeNetworkCardPair,
					fmt.Sprintf("no matching direct endpoints for %s and %s on %s", left, right, networkName),
					map[string]any{"source": left, "target": right, "network": networkName})
			}
		}
	}
	return nil
}

// The scheduler may choose cards outside a pinned rail set.
func checkDirectAllocation(req LaunchRequest, indexes []int) error {
	n := req.Topology.Network
	if !netplan.Direct(n.Type) || (req.Topology.NNodes <= 1 && !req.Topology.PDCrossHost) {
		return nil
	}
	_, err := directCards(req.Node, req.Topology.NetworkName, n.HCAs, indexes)
	return err
}
