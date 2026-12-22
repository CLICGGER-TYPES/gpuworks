package planning

import (
	"encoding/json"
	"fmt"
	"maps"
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
		Node: &store.Node{Name: "node-a", UUID: "node-a", GPUVendor: "ascend"},
		Topology: DistTopology{NNodes: 2, NetworkName: "mesh", Network: deploy.ComputeNetwork{
			Type: netplan.TypeAcceleratorUB, HCAs: []string{"npu0", "npu2"},
		}},
	}
	check := func(indexes []int, want string) {
		t.Helper()
		code, params := productCodeAndParams(t, checkDirectAllocation(req, indexes))
		if want != "" && !maps.Equal(params, map[string]any{"node": "node-a", "card": "npu1", "network": "mesh"}) {
			t.Errorf("wrong card parameters %v", params)
		}
		if code != want {
			t.Errorf("allocated %v on %s: got %s, want %s", indexes, req.Topology.Network.Type, code, want)
		}
	}
	check([]int{2, 0}, "")
	check([]int{0, 1}, "COMPUTE_NETWORK_CARD_UNAVAILABLE")
	req.Topology.NNodes = 1
	check([]int{1}, "")
	mode, _ := pdmode.Lookup("vllm-ascend-mooncake-hccl")
	unit := PDUnit{NodeUUID: "node-a"}
	pd := &PDPlacement{Roles: map[string]PDRole{pdmode.RolePrefill: {TP: 1, Units: []PDUnit{unit}}, pdmode.RoleDecode: {TP: 1, Units: []PDUnit{unit}}}}
	pd.RankLaunch(mode, pdmode.RolePrefill, unit, 0, req.Topology, PDRankPorts{}).Apply(&req)
	check([]int{1}, "")
	pd.Roles[pdmode.RoleDecode].Units[0].NodeUUID = "node-b"
	pd.RankLaunch(mode, pdmode.RolePrefill, unit, 0, req.Topology, PDRankPorts{}).Apply(&req)
	check([]int{1}, "COMPUTE_NETWORK_CARD_UNAVAILABLE")
	for _, typ := range []string{netplan.TypeAcceleratorHCCS, netplan.TypeAcceleratorRDMA, netplan.TypeHostRDMA} {
		req.Topology.Network.Type = typ
		check([]int{1}, "")
	}
}

func TestDirectFabricFollowerCard(t *testing.T) {
	node := store.Node{Name: "b", UUID: "b", GPUVendor: "ascend"}
	unit := PDUnit{NodeUUID: "a", GPUIndexes: []int{0}, Followers: []PDRank{{NodeUUID: "b", GPUIndexes: []int{2}}}}
	pd := &PDPlacement{Roles: map[string]PDRole{pdmode.RolePrefill: {Units: []PDUnit{unit}}}}
	group := networkGroup(netplan.TypeAcceleratorUB, map[uint][]string{node.ID: {"npu0"}})
	_, err := pd.directRanks(&node, group)
	code, params := productCodeAndParams(t, err)
	if code != "COMPUTE_NETWORK_CARD_UNAVAILABLE" || !maps.Equal(params, map[string]any{"node": "b", "network": "shared", "card": "npu2"}) {
		t.Fatalf("unattached follower: %s %v", code, params)
	}
	group.Ranks[node.ID] = netplan.Resolved{HCAs: []string{"npu0", "npu2"}}
	got, err := pd.directRanks(&node, group)
	if err != nil || len(got) != 1 || len(got[0].rails) != 1 || got[0].rails[0].Name != "npu2" {
		t.Fatalf("wrong follower cards %v: %v", got, err)
	}
}

func TestDirectFabricMixedCards(t *testing.T) {
	node := store.Node{UUID: "a", GPUVendor: "ascend"}
	group := networkGroup(netplan.TypeAcceleratorUB, map[uint][]string{node.ID: {"npu0", "npu2"}})
	auto := PDUnit{NodeUUID: "a"}
	pin := PDUnit{NodeUUID: "a", GPUIndexes: []int{1}}
	for _, units := range [][]PDUnit{{auto, pin}, {pin, auto}} {
		pd := &PDPlacement{Roles: map[string]PDRole{pdmode.RolePrefill: {Units: units}}}
		if _, err := pd.directRanks(&node, group); err == nil {
			t.Fatal("an automatic rank hid an unavailable pin")
		}
	}
	pd := &PDPlacement{Roles: map[string]PDRole{
		pdmode.RolePrefill: {Units: []PDUnit{auto}},
		pdmode.RoleDecode:  {Units: []PDUnit{{NodeUUID: "a", GPUIndexes: []int{2}}}},
	}}
	got, err := pd.directRanks(&node, group)
	if err != nil || len(got) != 2 {
		t.Fatalf("ranks: %v %v", got, err)
	}
	for _, rank := range got {
		if rank.role == pdmode.RolePrefill && (len(rank.rails) != 2 || rank.rails[0].Name != "npu0" || rank.rails[1].Name != "npu2") {
			t.Fatalf("lost candidates: %v", rank)
		}
		if rank.role == pdmode.RoleDecode && (len(rank.rails) != 1 || rank.rails[0].Name != "npu2") {
			t.Fatalf("lost pin: %v", rank)
		}
	}
	pd.Roles[pdmode.RoleDecode] = PDRole{Units: []PDUnit{pin}}
	if _, err := pd.directRanks(&node, group); err == nil {
		t.Fatal("an automatic rank hid a pin in another role")
	}
}

// A has a link to both B and C. Only a collective or KV transfer
// between B and C needs the missing third link.
func TestDirectFabricRequiredPairs(t *testing.T) {
	group := networkGroup(netplan.TypeAcceleratorUB, map[uint][]string{1: {"npu0"}, 2: {"npu0"}, 3: {"npu0"}})
	var nodes []store.Node
	for i, name := range []string{"a", "b", "c"} {
		card := &proto.UBCard{Domain: "mesh", LocalID: i}
		for j := range 3 {
			if i == j || i != 0 && j != 0 {
				continue
			}
			card.Ports = append(card.Ports, proto.UBPort{State: "UP", Port: fmt.Sprintf("0/%d", j), PeerPort: fmt.Sprintf("0/%d", i), PeerID: j, EID: fmt.Sprintf("%032x", i*3+j+1)})
		}
		raw, err := json.Marshal(proto.NetInventory{AcceleratorPorts: []proto.AcceleratorPort{{Name: "npu0", UB: card}}})
		if err != nil {
			t.Fatal(err)
		}
		nodes = append(nodes, store.Node{ID: uint(i + 1), UUID: name, Name: name, GPUVendor: "ascend", NetworkInventory: string(raw)})
	}
	a, b, c := PDUnit{NodeUUID: "a"}, PDUnit{NodeUUID: "b"}, PDUnit{NodeUUID: "c"}
	multi := PDUnit{NodeUUID: "b", Followers: []PDRank{{NodeUUID: "c"}}}
	for _, tc := range []struct {
		name    string
		p, d    []PDUnit
		blocked bool
	}{
		{"1P2D", []PDUnit{a}, []PDUnit{b, c}, false},
		{"2P1D", []PDUnit{b, c}, []PDUnit{a}, false},
		{"missing KV", []PDUnit{b}, []PDUnit{a, c}, true},
		{"decode collective", []PDUnit{a}, []PDUnit{multi}, true},
		{"prefill collective", []PDUnit{multi}, []PDUnit{a}, true},
		{"ordinary TP", nil, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pd *PDPlacement
			if tc.p != nil {
				pd = &PDPlacement{Roles: map[string]PDRole{pdmode.RolePrefill: {Units: tc.p}, pdmode.RoleDecode: {Units: tc.d}}}
			}
			code, _ := productCodeAndParams(t, checkDirectNetwork(nodes, group, pd))
			if tc.blocked && code != "COMPUTE_NETWORK_CARD_PAIR" || !tc.blocked && code != "" {
				t.Errorf("code %q", code)
			}
		})
	}
}
