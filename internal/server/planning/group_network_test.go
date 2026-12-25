package planning

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func networkGroup(typ string, cards map[uint][]string) netplan.Group {
	group := netplan.Group{Network: netplan.Network{ID: 3, Name: "shared", Type: typ}, Ranks: map[uint]netplan.Resolved{}}
	if typ == netplan.TypeHostEthernet {
		group.Network = netplan.Management()
	}
	for id, rails := range cards {
		group.Ranks[id] = netplan.Resolved{NodeID: id, IP: "10.0.0.1", HCAs: rails}
	}
	return group
}

func productCodeAndParams(t *testing.T, err error) (string, map[string]any) {
	t.Helper()
	if err == nil {
		return "", nil
	}
	var product *messages.ProductError
	if !errors.As(err, &product) {
		t.Fatalf("err = %v, want a product error", err)
	}
	return product.Code(), product.Params()
}

func TestCheckGroupNetwork(t *testing.T) {
	ascend := []store.Node{{ID: 1, UUID: "a", Name: "huawei31", GPUVendor: "ascend"}, {ID: 2, UUID: "b", Name: "huawei32", GPUVendor: "Ascend"}}
	nvidia := []store.Node{{ID: 1, UUID: "a", Name: "gpu-a", GPUVendor: "nvidia"}, {ID: 2, UUID: "b", Name: "gpu-b", GPUVendor: "nvidia"}}
	bothCards := map[uint][]string{1: {"npu3"}, 2: {"npu3", "npu4"}}
	for name, tc := range map[string]struct {
		nodes  []store.Node
		group  netplan.Group
		code   string
		params map[string]any
	}{
		"ascend on cards":            {ascend, networkGroup(netplan.TypeAcceleratorRDMA, bothCards), "", nil},
		"ascend on the management":   {ascend, networkGroup(netplan.TypeHostEthernet, map[uint][]string{1: nil, 2: nil}), messages.ErrorComputeNetworkAcceleratorRequired, map[string]any{"node": "huawei31", "network": "management"}},
		"ascend on host RDMA":        {ascend, networkGroup(netplan.TypeHostRDMA, map[uint][]string{1: {"rocep61s0f0:1"}, 2: {"rocep61s0f0:1"}}), messages.ErrorComputeNetworkAcceleratorRequired, map[string]any{"node": "huawei31", "network": "shared"}},
		"a node without cards":       {ascend, networkGroup(netplan.TypeAcceleratorRDMA, map[uint][]string{1: {"npu3"}, 2: nil}), messages.ErrorComputeNetworkNoCards, map[string]any{"node": "huawei32", "network": "shared"}},
		"nvidia on host RDMA":        {nvidia, networkGroup(netplan.TypeHostRDMA, map[uint][]string{1: {"mlx5_0:1"}, 2: {"mlx5_0:1"}}), "", nil},
		"nvidia on the management":   {nvidia, networkGroup(netplan.TypeHostEthernet, map[uint][]string{1: nil, 2: nil}), "", nil},
		"nvidia on an accelerator":   {nvidia, networkGroup(netplan.TypeAcceleratorRDMA, map[uint][]string{1: nil, 2: nil}), messages.ErrorComputeNetworkNoCards, map[string]any{"node": "gpu-a", "network": "shared"}},
		"one ascend node, any":       {ascend[:1], networkGroup(netplan.TypeHostEthernet, map[uint][]string{1: nil}), "", nil},
		"mixed vendors, host":        {[]store.Node{nvidia[0], ascend[1]}, networkGroup(netplan.TypeHostRDMA, bothCards), messages.ErrorComputeNetworkAcceleratorRequired, map[string]any{"node": "huawei32", "network": "shared"}},
		"no nodes":                   {nil, netplan.Group{}, "", nil},
		"udocker on host RDMA":       {[]store.Node{nvidia[0], {ID: 2, UUID: "b", Name: "gpu-b", GPUVendor: "nvidia", RuntimeDriver: "udocker"}}, networkGroup(netplan.TypeHostRDMA, bothCards), messages.ErrorComputeNetworkRuntime, map[string]any{"node": "gpu-b", "network": "shared", "runtime": "udocker"}},
		"udocker on host Ethernet":   {[]store.Node{nvidia[0], {ID: 2, UUID: "b", Name: "gpu-b", GPUVendor: "nvidia", RuntimeDriver: "udocker"}}, networkGroup(netplan.TypeHostEthernet, map[uint][]string{1: nil, 2: nil}), "", nil},
		"unknown vendor is not held": {[]store.Node{{ID: 1, Name: "x"}, {ID: 2, Name: "y"}}, networkGroup(netplan.TypeHostEthernet, map[uint][]string{1: nil, 2: nil}), "", nil},
	} {
		code, params := productCodeAndParams(t, CheckGroupNetwork(tc.nodes, tc.group))
		if code != tc.code || !reflect.DeepEqual(params, tc.params) {
			t.Errorf("%s: %s %v, want %s %v", name, code, params, tc.code, tc.params)
		}
	}
}

func TestCheckPDNetwork(t *testing.T) {
	hccl, ok := pdmode.Lookup("vllm-ascend-mooncake")
	if !ok || hccl.Transport != pdmode.TransportHCCL {
		t.Fatalf("vllm-ascend-mooncake = %+v %v", hccl, ok)
	}
	ucx, ok := pdmode.Lookup("vllm-nixl")
	if !ok || ucx.Transport != pdmode.TransportUCX {
		t.Fatalf("vllm-nixl = %+v %v", ucx, ok)
	}
	rdma, ok := pdmode.Lookup("vllm-ppu-mooncake")
	if !ok || rdma.Transport != pdmode.TransportMooncakeRDMA {
		t.Fatalf("vllm-ppu-mooncake = %+v %v", rdma, ok)
	}
	mooncake, ok := pdmode.Lookup("vllm-mooncake")
	if !ok || mooncake.Transport != pdmode.TransportMooncake {
		t.Fatalf("vllm-mooncake = %+v %v", mooncake, ok)
	}
	two := []store.Node{{ID: 1, Name: "n1"}, {ID: 2, Name: "n2"}}
	one := two[:1]
	cards := map[uint][]string{1: {"npu3"}, 2: {"npu3"}}
	none := map[uint][]string{1: nil, 2: nil}
	for name, tc := range map[string]struct {
		mode   pdmode.Mode
		nodes  []store.Node
		group  netplan.Group
		code   string
		params map[string]any
	}{
		"HCCL across hosts on cards":          {hccl, two, networkGroup(netplan.TypeAcceleratorRDMA, cards), "", nil},
		"HCCL across hosts on the management": {hccl, two, networkGroup(netplan.TypeHostEthernet, none), messages.ErrorPDNetworkAcceleratorRequired, map[string]any{"mode": "vllm-ascend-mooncake-hccl", "network": "management"}},
		"HCCL across hosts on host RDMA":      {hccl, two, networkGroup(netplan.TypeHostRDMA, none), messages.ErrorPDNetworkAcceleratorRequired, map[string]any{"mode": "vllm-ascend-mooncake-hccl", "network": "shared"}},
		// On one host the KV never leaves it, whatever network it is on, or
		// none (PDGroup's loopback group).
		"HCCL on one host, management":            {hccl, one, networkGroup(netplan.TypeHostEthernet, none), "", nil},
		"HCCL on one host, loopback":              {hccl, one, netplan.Group{Ranks: map[uint]netplan.Resolved{1: {NodeID: 1, IP: "127.0.0.1"}}}, "", nil},
		"HCCL on one host, cards":                 {hccl, one, networkGroup(netplan.TypeAcceleratorRDMA, cards), "", nil},
		"HCCL across hosts, a node without cards": {hccl, two, networkGroup(netplan.TypeAcceleratorRDMA, map[uint][]string{1: {"npu3"}, 2: nil}), messages.ErrorComputeNetworkNoCards, map[string]any{"node": "n2", "network": "shared"}},
		"UCX on host RDMA":                        {ucx, two, networkGroup(netplan.TypeHostRDMA, none), "", nil},
		"UCX on the management":                   {ucx, two, networkGroup(netplan.TypeHostEthernet, none), "", nil},
		"UCX on cards":                            {ucx, two, networkGroup(netplan.TypeAcceleratorRDMA, cards), messages.ErrorPDNetworkHostRequired, map[string]any{"mode": "vllm-nixl-ucx", "network": "shared"}},
		"UCX on cards, one host":                  {ucx, one, networkGroup(netplan.TypeAcceleratorRDMA, cards), messages.ErrorPDNetworkHostRequired, map[string]any{"mode": "vllm-nixl-ucx", "network": "shared"}},
		// A sleepable deployment cannot register its KV cache with an RDMA
		// NIC, on one host or across hosts; over Ethernet, on one host's
		// loopback, or with HCCL on the cards it sleeps.
		"sleepable UCX on host RDMA":           {ucx, two, networkGroup(netplan.TypeHostRDMA, none), messages.ErrorPDSleepRDMAUnsupported, map[string]any{"mode": "vllm-nixl-ucx", "network": "shared"}},
		"sleepable UCX on host RDMA, one host": {ucx, one, networkGroup(netplan.TypeHostRDMA, none), messages.ErrorPDSleepRDMAUnsupported, map[string]any{"mode": "vllm-nixl-ucx", "network": "shared"}},
		"sleepable UCX on the management":      {ucx, two, networkGroup(netplan.TypeHostEthernet, none), "", nil},
		"sleepable UCX on one host, loopback":  {ucx, one, netplan.Group{Ranks: map[uint]netplan.Resolved{1: {NodeID: 1, IP: "127.0.0.1"}}}, "", nil},
		"sleepable HCCL across hosts on cards": {hccl, two, networkGroup(netplan.TypeAcceleratorRDMA, cards), "", nil},
		// Hygon's Mooncake follows the host network it is given (RDMA or
		// TCP), refuses the accelerator fabric, and registers the KV cache
		// with an RDMA NIC like NIXL, so a sleepable one stays off RDMA.
		"Mooncake on host RDMA":           {mooncake, two, networkGroup(netplan.TypeHostRDMA, none), "", nil},
		"Mooncake on the management":      {mooncake, two, networkGroup(netplan.TypeHostEthernet, none), "", nil},
		"Mooncake on cards":               {mooncake, two, networkGroup(netplan.TypeAcceleratorRDMA, cards), messages.ErrorPDNetworkHostRequired, map[string]any{"mode": "vllm-mooncake", "network": "shared"}},
		"sleepable Mooncake on host RDMA": {mooncake, two, networkGroup(netplan.TypeHostRDMA, none), messages.ErrorPDSleepRDMAUnsupported, map[string]any{"mode": "vllm-mooncake", "network": "shared"}},
		"sleepable Mooncake on one host":  {mooncake, one, netplan.Group{Ranks: map[uint]netplan.Resolved{1: {NodeID: 1, IP: "127.0.0.1"}}}, "", nil},
		// Mooncake over RDMA gets its devices only from a host RDMA network,
		// so even one host needs one.
		"Mooncake RDMA on host RDMA":           {rdma, two, networkGroup(netplan.TypeHostRDMA, map[uint][]string{1: {"mlx5_0:1"}, 2: {"mlx5_1:1"}}), "", nil},
		"Mooncake RDMA on host RDMA, one host": {rdma, one, networkGroup(netplan.TypeHostRDMA, map[uint][]string{1: {"mlx5_0:1"}}), "", nil},
		"Mooncake RDMA without a rail":         {rdma, one, networkGroup(netplan.TypeHostRDMA, none), messages.ErrorPDRDMAEndpoint, map[string]any{"node": "n1", "network": "shared"}},
		"Mooncake RDMA on the management":      {rdma, two, networkGroup(netplan.TypeHostEthernet, none), messages.ErrorPDNetworkRDMARequired, map[string]any{"mode": "vllm-ppu-mooncake-rdma", "network": "management"}},
		"Mooncake RDMA on one host, loopback":  {rdma, one, netplan.Group{Ranks: map[uint]netplan.Resolved{1: {NodeID: 1, IP: "127.0.0.1"}}}, messages.ErrorPDNetworkRDMARequired, map[string]any{"mode": "vllm-ppu-mooncake-rdma", "network": ""}},
		"Mooncake RDMA on cards":               {rdma, two, networkGroup(netplan.TypeAcceleratorRDMA, cards), messages.ErrorPDNetworkRDMARequired, map[string]any{"mode": "vllm-ppu-mooncake-rdma", "network": "shared"}},
		"sleepable Mooncake RDMA on host RDMA": {rdma, two, networkGroup(netplan.TypeHostRDMA, none), messages.ErrorPDSleepRDMAUnsupported, map[string]any{"mode": "vllm-ppu-mooncake-rdma", "network": "shared"}},
	} {
		sleepable := strings.HasPrefix(name, "sleepable ")
		code, params := productCodeAndParams(t, CheckPDNetwork(tc.mode, tc.nodes, tc.group, sleepable, nil))
		if code != tc.code || !reflect.DeepEqual(params, tc.params) {
			t.Errorf("%s: %s %v, want %s %v", name, code, params, tc.code, tc.params)
		}
	}
}

func inventoryNode(t *testing.T, id uint, name, raw string) store.Node {
	t.Helper()
	var inv proto.NetInventory
	if err := json.Unmarshal([]byte(raw), &inv); err != nil {
		t.Fatalf("decode inventory for %s: %v", name, err)
	}
	encoded, err := json.Marshal(inv)
	if err != nil {
		t.Fatal(err)
	}
	return store.Node{ID: id, UUID: name + "-uuid", Name: name, NetworkInventory: string(encoded)}
}

func TestCheckPDNetworkValidatesAcceleratorBootstrapInventory(t *testing.T) {
	mode, ok := pdmode.Lookup("vllm-ascend-mooncake")
	if !ok {
		t.Fatal("vllm-ascend-mooncake is missing")
	}
	accelerator := netplan.Group{
		Network: netplan.Network{ID: 7, Name: "npu-net", Type: netplan.TypeAcceleratorRDMA},
		Ranks: map[uint]netplan.Resolved{
			1: {NodeID: 1, Interface: "br0", IP: "198.51.100.31", HCAs: []string{"npu3"}},
			2: {NodeID: 2, Interface: "br0", IP: "198.51.100.32", HCAs: []string{"npu3"}},
		},
	}
	matching := inventoryNode(t, 1, "npu-a", `{"interfaces":[
		{"name":"br0","addrs":["198.51.100.31/16"]},
		{"name":"enp61s0f0","addrs":["100.64.29.209/30"]}
	],"management":{"interface":"br0","ip":"198.51.100.31"},"accelerator_ports":[
		{"name":"npu3","index":3,"ip":"203.0.113.59","netmask":"255.255.0.0","state":"UP"}
	]}`)
	// The card's RoCE address is deliberately different from the host's
	// bootstrap address; that distinction is valid and must not be refused.
	secondMatching := inventoryNode(t, 2, "npu-b", `{"interfaces":[
		{"name":"br0","addrs":["198.51.100.32/16"]}
	],"management":{"interface":"br0","ip":"198.51.100.32"},"accelerator_ports":[
		{"name":"npu3","index":3,"ip":"203.0.113.82","netmask":"255.255.0.0","state":"UP"}
	]}`)
	wrongIPOnInterface := inventoryNode(t, 1, "npu-a", `{"interfaces":[
		{"name":"br0","addrs":["198.51.100.99/16"]},
		{"name":"enp61s0f0","addrs":["100.64.29.209/30"]}
	],"management":{"interface":"br0","ip":"198.51.100.99"},"accelerator_ports":[
		{"name":"npu3","index":3,"ip":"203.0.113.59","netmask":"255.255.0.0","state":"UP"}
	]}`)
	foreignIPOnInterface := inventoryNode(t, 1, "npu-a", `{"interfaces":[
		{"name":"br0","addrs":["198.51.100.99/16"]},
		{"name":"enp61s0f0","addrs":["198.51.100.31/16"]}
	],"management":{"interface":"br0","ip":"198.51.100.31"}}`)
	missingInterface := inventoryNode(t, 1, "npu-a", `{"interfaces":[
		{"name":"enp61s0f0","addrs":["198.51.100.31/16"]}
	],"management":{"interface":"enp61s0f0","ip":"198.51.100.31"}}`)
	missingAddress := inventoryNode(t, 1, "npu-a", `{"interfaces":[
		{"name":"br0"}
	],"management":{"interface":"br0","ip":"198.51.100.31"}}`)
	legacy := store.Node{ID: 1, UUID: "legacy-uuid", Name: "npu-legacy"}

	for name, tc := range map[string]struct {
		nodes  []store.Node
		group  netplan.Group
		code   string
		params map[string]any
	}{
		"matching management bootstrap and distinct card RoCE addresses": {
			[]store.Node{matching, secondMatching}, accelerator, "", nil,
		},
		"matching single-node accelerator bootstrap": {
			[]store.Node{matching}, netplan.Group{Network: accelerator.Network, Ranks: map[uint]netplan.Resolved{1: {NodeID: 1, Interface: "br0", IP: "198.51.100.31"}}}, "", nil,
		},
		"two hosts pinned to loopback bootstrap": {
			[]store.Node{matching, secondMatching}, netplan.Group{Network: accelerator.Network, Ranks: map[uint]netplan.Resolved{
				1: {NodeID: 1, Interface: "br0", IP: "127.0.0.1", HCAs: []string{"npu3"}},
				2: {NodeID: 2, Interface: "br0", IP: "198.51.100.32", HCAs: []string{"npu3"}},
			}}, messages.ErrorPDNetworkBootstrapMismatch,
			map[string]any{"mode": "vllm-ascend-mooncake-hccl", "network": "npu-net", "node": "npu-a", "interface": "br0", "ip": "127.0.0.1"},
		},
		"two hosts pinned to the same reachable address": {
			[]store.Node{matching, secondMatching}, netplan.Group{Network: accelerator.Network, Ranks: map[uint]netplan.Resolved{
				1: {NodeID: 1, Interface: "br0", IP: "198.51.100.31", HCAs: []string{"npu3"}},
				2: {NodeID: 2, Interface: "br0", IP: "198.51.100.31", HCAs: []string{"npu3"}},
			}}, messages.ErrorPDNetworkBootstrapMismatch,
			map[string]any{"mode": "vllm-ascend-mooncake-hccl", "network": "npu-net", "node": "npu-b", "interface": "br0", "ip": "198.51.100.31"},
		},
		"interface exists but bootstrap IP belongs to another interface": {
			[]store.Node{wrongIPOnInterface}, accelerator, messages.ErrorPDNetworkBootstrapMismatch,
			map[string]any{"mode": "vllm-ascend-mooncake-hccl", "network": "npu-net", "node": "npu-a", "interface": "br0", "ip": "198.51.100.31"},
		},
		"foreign address on the resolved interface": {
			[]store.Node{foreignIPOnInterface}, accelerator, messages.ErrorPDNetworkBootstrapMismatch,
			map[string]any{"mode": "vllm-ascend-mooncake-hccl", "network": "npu-net", "node": "npu-a", "interface": "br0", "ip": "198.51.100.31"},
		},
		"resolved interface missing from reported inventory": {
			[]store.Node{missingInterface}, accelerator, messages.ErrorPDNetworkBootstrapMismatch,
			map[string]any{"mode": "vllm-ascend-mooncake-hccl", "network": "npu-net", "node": "npu-a", "interface": "br0", "ip": "198.51.100.31"},
		},
		"resolved interface has no reported address": {
			[]store.Node{missingAddress}, accelerator, messages.ErrorPDNetworkBootstrapMismatch,
			map[string]any{"mode": "vllm-ascend-mooncake-hccl", "network": "npu-net", "node": "npu-a", "interface": "br0", "ip": "198.51.100.31"},
		},
		"multi-node group names the inconsistent rank": {
			[]store.Node{secondMatching, {ID: 1, UUID: "bad-uuid", Name: "bad-rank", NetworkInventory: wrongIPOnInterface.NetworkInventory}},
			accelerator, messages.ErrorPDNetworkBootstrapMismatch,
			map[string]any{"mode": "vllm-ascend-mooncake-hccl", "network": "npu-net", "node": "bad-rank", "interface": "br0", "ip": "198.51.100.31"},
		},
		"legacy node without inventory remains accepted": {
			[]store.Node{legacy}, accelerator, "", nil,
		},
		"single-host loopback remains accepted": {
			[]store.Node{matching}, netplan.Group{Ranks: map[uint]netplan.Resolved{1: {NodeID: 1, IP: "127.0.0.1"}}}, "", nil,
		},
	} {
		code, params := productCodeAndParams(t, CheckPDNetwork(mode, tc.nodes, tc.group, false, nil))
		if code != tc.code || !reflect.DeepEqual(params, tc.params) {
			t.Errorf("%s: %s %v, want %s %v", name, code, params, tc.code, tc.params)
		}
	}

	ipc, ok := pdmode.Lookup("sglang-ppu-ipc")
	if !ok || ipc.Transport != pdmode.TransportIPC {
		t.Fatalf("sglang-ppu-ipc = %+v %v", ipc, ok)
	}
	ppu := inventoryNode(t, 1, "ppu-a", `{"interfaces":[
		{"name":"br0","addrs":["10.9.0.1/16"]}
	],"management":{"interface":"br0","ip":"10.9.0.1"}}`)
	// The compute network's CIDR selects no host bootstrap pair, which is
	// what a PPU IPC placement looks like when the host address is outside
	// the accelerator CIDR. IPC copies card to card and must not be refused.
	ipcGroup := netplan.Group{
		Network: netplan.Network{ID: 7, Name: "ppu-net", Type: netplan.TypeAcceleratorRDMA},
		Ranks: map[uint]netplan.Resolved{
			1: {NodeID: 1, HCAs: []string{"ppu0"}},
		},
	}
	if err := CheckPDNetwork(ipc, []store.Node{ppu}, ipcGroup, false, nil); err != nil {
		t.Fatalf("local PPU IPC on an accelerator network = %v, want accepted", err)
	}
	// The equivalent HCCL placement still needs a reported bootstrap pair:
	// an accelerator network whose CIDR matched no host interface leaves it
	// empty, which HCCL cannot use for its handshake.
	code, params := productCodeAndParams(t, CheckPDNetwork(mode, []store.Node{ppu}, ipcGroup, false, nil))
	if code != messages.ErrorPDNetworkBootstrapMismatch || params["ip"] != "" || params["network"] != "ppu-net" {
		t.Fatalf("HCCL with no resolved bootstrap pair = %s %v, want %s", code, params, messages.ErrorPDNetworkBootstrapMismatch)
	}
}

func TestKunlunTransportReportsTheAffectedRank(t *testing.T) {
	nodes := []store.Node{{ID: 1, Name: "leader", GPUVendor: "kunlunxin"}, {ID: 2, Name: "worker", GPUVendor: "kunlunxin"}}
	group := networkGroup(netplan.TypeHostRDMA, map[uint][]string{1: {"mlx5_0:1"}, 2: {"mlx5_1:1"}})
	for id, rank := range group.Ranks {
		rank.Interface = "rdma0"
		group.Ranks[id] = rank
	}
	for _, tc := range []struct{ inventory, resource string }{
		{"{}", ""}, {`{"cross_host_devices":{"/dev/xdrdrv":true}}`, ""}, {`{"cross_host_devices":{"/dev/xdrdrv":false}}`, "/dev/xdrdrv"},
	} {
		nodes[1].NetworkInventory = tc.inventory
		err := CheckGroupNetwork(nodes, group)
		if tc.resource == "" {
			if err != nil {
				t.Fatal(err)
			}
			continue
		}
		code, params := productCodeAndParams(t, err)
		if code != messages.ErrorRankTransportDevice || params["node"] != "worker" || params["device"] != tc.resource {
			t.Fatalf("wrong refusal: %v", err)
		}
	}
	rank := group.Ranks[2]
	rank.HCAs = nil
	group.Ranks[2] = rank
	code, params := productCodeAndParams(t, CheckGroupNetwork(nodes, group))
	if code != messages.ErrorRankHostRDMA || params["node"] != "worker" {
		t.Fatalf("missing rail: %v %v", code, params)
	}
	rank.HCAs = []string{"mlx5_1:1"}
	for _, iface := range []string{"", "lo"} {
		rank.Interface = iface
		group.Ranks[2] = rank
		code, params = productCodeAndParams(t, CheckGroupNetwork(nodes, group))
		if code != messages.ErrorRankComputeInterface || params["node"] != "worker" {
			t.Fatalf("interface %q: %v %v", iface, code, params)
		}
	}
	rank.Interface = "rdma0"
	group.Ranks[2] = rank
	if err := CheckGroupNetwork(nodes[1:], group); err != nil {
		t.Fatalf("single-node PP2: %v", err)
	}
}
