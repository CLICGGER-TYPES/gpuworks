package planning

import (
	"fmt"
	"net"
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
// fails at its first collective (docs/adr/0024-network-objects.md).

// CheckGroupNetwork reports why the network a multi-node group shares cannot
// carry its collectives: nodes whose cards own network ports need an
// accelerator network (RoCE or HCCS), a node on one must have a card on it, and a host
// RDMA network needs a runtime that can hand the verbs devices to a
// container, which udocker cannot. A single node has no collective across
// hosts and always passes.
func CheckGroupNetwork(nodes []store.Node, group netplan.Group) error {
	if len(nodes) < 2 {
		return nil
	}
	onCards := netplan.IsAccelerator(group.Network.Type)
	for _, node := range nodes {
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
func CheckPDNetwork(mode pdmode.Mode, nodes []store.Node, group netplan.Group, sleepable bool) error {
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
	return nil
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
