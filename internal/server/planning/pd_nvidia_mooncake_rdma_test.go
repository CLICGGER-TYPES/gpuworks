package planning

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestNVIDIAMooncakeRDMAEndpoints(t *testing.T) {
	mode, _ := pdmode.Lookup("sglang-nvidia-mooncake-rdma")
	nodes := []store.Node{{ID: 1, GPUVendor: "nvidia", RuntimeDriver: "docker"}, {ID: 2, GPUVendor: "nvidia", RuntimeDriver: "docker"}}
	group := netplan.Group{Network: netplan.Network{Type: netplan.TypeHostRDMA}, Ranks: map[uint]netplan.Resolved{
		1: {IP: "192.0.2.1", HCAs: []string{"mlx5_2:1"}}, 2: {IP: "192.0.2.2", HCAs: []string{"mlx5_3:1"}},
	}}
	if err := CheckPDNetwork(mode, nodes, group, false, nil); err != nil {
		t.Fatal(err)
	}
	for _, driver := range []string{accelerator.RuntimeKube, accelerator.RuntimeUdocker} {
		nodes[1].RuntimeDriver = driver
		if code := productCode(CheckPDNetwork(mode, nodes, group, false, nil)); code != messages.ErrorPDMooncakeRuntime {
			t.Fatal(code)
		}
	}
	nodes[1].RuntimeDriver = accelerator.RuntimeNerdctl
	if err := CheckPDNetwork(mode, nodes, group, false, nil); err != nil {
		t.Fatal(err)
	}
	for _, rank := range []netplan.Resolved{{IP: "192.0.2.2"}, {IP: "127.0.0.1", HCAs: []string{"mlx5_2:1"}}} {
		group.Ranks[2] = rank
		if code := productCode(CheckPDNetwork(mode, nodes, group, false, nil)); code != messages.ErrorPDRDMAEndpoint {
			t.Fatal(code)
		}
	}
}
