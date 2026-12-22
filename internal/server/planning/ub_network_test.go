package planning

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Same physical index on both hosts. The adjacent card is identified by
// its domain-local ID (0 and 8), never by the host-local GPU ordinal.
func TestDirectFabricAdmission(t *testing.T) {
	mode, ok := pdmode.Lookup("vllm-ascend-mooncake-hccl")
	if !ok {
		t.Fatal("missing mode")
	}
	for _, tt := range []struct {
		name string
		edit func(*proto.UBCard)
		want string
	}{
		{"reciprocal direct ports", nil, ""},
		{"different domain", func(c *proto.UBCard) { c.Domain = "other" }, "COMPUTE_NETWORK_CARD_PAIR"},
		{"mismatched endpoint", func(c *proto.UBCard) { c.Ports[0].PeerPort = "0/5" }, "COMPUTE_NETWORK_CARD_PAIR"},
		{"wrong peer", func(c *proto.UBCard) { c.Ports[0].PeerID = 2 }, "COMPUTE_NETWORK_CARD_PAIR"},
		{"duplicate address", func(c *proto.UBCard) { c.Ports[0].EID = "000000000000000000000000df000001" }, "COMPUTE_NETWORK_CARD_PAIR"},
		{"unmapped port", func(c *proto.UBCard) { c.Ports[0].EID = "" }, "COMPUTE_NETWORK_NO_CARDS"},
		{"link down", func(c *proto.UBCard) { c.Ports[0].State = "DOWN" }, "COMPUTE_NETWORK_NO_CARDS"},
		{"missing domain", func(c *proto.UBCard) { c.Domain = "" }, "COMPUTE_NETWORK_NO_CARDS"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var members []store.Node
			input := netplan.Inputs{Networks: []netplan.Network{{ID: 1, Name: "fabric", Type: "accelerator_ub", Roles: []string{"compute"}}}}
			for i := range 2 {
				id := uint(i + 1)
				ip := fmt.Sprintf("192.0.2.%d", id)
				card := &proto.UBCard{Domain: "one", LocalID: 8 * i, Ports: []proto.UBPort{{State: "UP", Port: "0/1", PeerPort: "0/1", PeerID: 8 * (1 - i), EID: fmt.Sprintf("000000000000000000000000df00000%d", id)}}}
				if tt.edit != nil && i == 1 {
					tt.edit(card)
				}
				inv := proto.NetInventory{Interfaces: []proto.NetInterface{{Name: "eth0", Addrs: []string{ip + "/24"}}}, Management: &proto.ManagementAddress{Interface: "eth0", IP: ip}, AcceleratorPorts: []proto.AcceleratorPort{{Name: "npu0", UB: card}}}
				raw, err := json.Marshal(inv)
				if err != nil {
					t.Fatal(err)
				}
				members = append(members, store.Node{ID: id, Name: ip, UUID: ip, GPUVendor: "ascend", NetworkInventory: string(raw)})
				input.Attachments = append(input.Attachments, netplan.Attachment{ID: id, NetworkID: 1, NodeID: id})
			}
			input.Nodes = network.Nodes(members)
			group, err := netplan.ComputeGroup(input.Nodes, netplan.Resolve(input))
			if err != nil {
				t.Fatal(err)
			}
			if group.Network.Type != "accelerator_ub" || group.Ranks[1].IP != "192.0.2.1" || group.Ranks[1].LinkLayer != "ub" {
				t.Fatal(group)
			}
			for kind, err := range map[string]error{"TP": CheckGroupNetwork(members, group), "PD": CheckPDNetwork(mode, members, group, false, nil)} {
				code, _ := productCodeAndParams(t, err)
				if code != tt.want {
					t.Errorf("%s returned %q, want %q", kind, code, tt.want)
				}
			}
		})
	}
}

func TestDirectFabricAllocation(t *testing.T) {
	req := LaunchRequest{
		Node: &store.Node{UUID: "node-a", GPUVendor: "ascend"},
		Topology: DistTopology{NNodes: 2, NetworkName: "mesh", Network: deploy.ComputeNetwork{
			Type: netplan.TypeAcceleratorUB, HCAs: []string{"npu0", "npu2"},
		}},
	}
	check := func(indexes []int, want string) {
		t.Helper()
		code, _ := productCodeAndParams(t, checkDirectAllocation(req, indexes))
		if code != want {
			t.Errorf("allocated %v on %s: got %s, want %s", indexes, req.Topology.Network.Type, code, want)
		}
	}
	check([]int{2, 0}, "")
	check([]int{0, 1}, "COMPUTE_NETWORK_NO_CARDS")
	req.Topology.NNodes = 1
	check([]int{1}, "")
	req.PD = &deploy.PDLaunch{}
	check([]int{1}, "COMPUTE_NETWORK_NO_CARDS")
	for _, typ := range []string{netplan.TypeAcceleratorHCCS, netplan.TypeAcceleratorRDMA, netplan.TypeHostRDMA} {
		req.Topology.Network.Type = typ
		check([]int{1}, "")
	}
}

func TestDirectFabricFollowerCard(t *testing.T) {
	node := store.Node{UUID: "b", GPUVendor: "ascend"}
	unit := PDUnit{NodeUUID: "a", GPUIndexes: []int{0}, Followers: []PDRank{{NodeUUID: "b", GPUIndexes: []int{2}}}}
	pd := &PDPlacement{Roles: map[string]PDRole{pdmode.RolePrefill: {Units: []PDUnit{unit}}}}
	if _, err := pd.directCards(node, []string{"npu0"}); err == nil {
		t.Fatal("accepted an unattached follower card")
	}
	got, err := pd.directCards(node, []string{"npu0", "npu2"})
	if err != nil || len(got) != 1 || got[0] != "npu2" {
		t.Fatalf("wrong follower cards %v: %v", got, err)
	}
}

func TestDirectFabricMixedCards(t *testing.T) {
	node := store.Node{UUID: "a", GPUVendor: "ascend"}
	candidates := []string{"npu0", "npu2"}
	auto := PDUnit{NodeUUID: "a"}
	pin := PDUnit{NodeUUID: "a", GPUIndexes: []int{1}}
	for _, units := range [][]PDUnit{{auto, pin}, {pin, auto}} {
		pd := &PDPlacement{Roles: map[string]PDRole{pdmode.RolePrefill: {Units: units}}}
		if _, err := pd.directCards(node, candidates); err == nil {
			t.Fatal("an automatic rank hid an unavailable pin")
		}
	}
	pd := &PDPlacement{Roles: map[string]PDRole{
		pdmode.RolePrefill: {Units: []PDUnit{auto}},
		pdmode.RoleDecode:  {Units: []PDUnit{{NodeUUID: "a", GPUIndexes: []int{2}}}},
	}}
	if got, err := pd.directCards(node, candidates); err != nil || !slices.Equal(got, candidates) {
		t.Fatalf("automatic placement lost candidates: %v %v", got, err)
	}
	pd.Roles[pdmode.RoleDecode] = PDRole{Units: []PDUnit{pin}}
	if _, err := pd.directCards(node, candidates); err == nil {
		t.Fatal("an automatic rank hid a pin in another role")
	}
}
