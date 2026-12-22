package scheduling

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/topoparse"
)

func TestAscend950DTAgentNUMADerivationFeedsStoreTopologyAndGPUs(t *testing.T) {
	topoRaw, err := os.ReadFile(filepath.Join("..", "..", "..", "pkg", "topoparse", "testdata", "npu-smi-topo-950dt.txt"))
	if err != nil {
		t.Fatal(err)
	}
	sysfsRoot := t.TempDir()
	for node, cpulist := range map[string]string{
		"node0": "0-95\n",
		"node1": "96-191\n",
		"node2": "192-287\n",
		"node3": "288-383\n",
	} {
		dir := filepath.Join(sysfsRoot, "sys", "devices", "system", "node", node)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cpulist"), []byte(cpulist), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Start with all 8 UB-attached 950DT cards reporting unknown NUMA (-1),
	// just as AscendProber emits when cards have no PCIe BDF.
	gpus := make([]proto.GPUInfo, 8)
	for i := range gpus {
		gpus[i] = proto.GPUInfo{
			Index:    i,
			UUID:     "ascend-950dt-" + string(rune('0'+i)),
			Vendor:   "ascend",
			Name:     "950DT",
			ArchID:   "950DT",
			NUMANode: -1,
			Healthy:  true,
		}
	}

	gpu.FillNUMAFromTopo(gpus, string(topoRaw), sysfsRoot)

	s, err := store.Open(filepath.Join(t.TempDir(), "test.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.SetTopologyParser(hub.ParseTopologyJSON)

	node, err := s.RegisterNode("uuid-950dt", store.HashToken("tok"), "950dt-host")
	if err != nil {
		t.Fatal(err)
	}
	ok := true
	if err := s.UpdateNodeStatus(node.UUID, proto.NodeStatus{
		GPUProbeOK: &ok,
		GPUs:       gpus,
		TopoRaw:    string(topoRaw),
	}); err != nil {
		t.Fatal(err)
	}

	topo := topoparse.ParseJSON(s.NodeTopologyJSON(node.ID))
	if topo == nil {
		t.Fatal("NodeTopologyJSON returned empty/unparsable")
	}
	wantGroups := map[int][]int{
		1: {4, 5, 6, 7},
		3: {0, 1, 2, 3},
	}
	if !reflect.DeepEqual(topo.NUMAGroups, wantGroups) {
		t.Fatalf("stored NUMAGroups = %+v, want %+v", topo.NUMAGroups, wantGroups)
	}
	if spread := topo.SpreadOf(nil); len(spread.CrossCPUPairs) != 0 {
		t.Fatalf("UB fast mesh across derived NUMA groups must not flag CrossCPUPairs: %+v", spread.CrossCPUPairs)
	}

	withGPUs, err := s.NodeWithGPUs(node.UUID)
	if err != nil {
		t.Fatal(err)
	}
	wantNUMA := []int{3, 3, 3, 3, 1, 1, 1, 1}
	if len(withGPUs.GPUs) != len(wantNUMA) {
		t.Fatalf("stored GPU count = %d, want %d", len(withGPUs.GPUs), len(wantNUMA))
	}
	for _, g := range withGPUs.GPUs {
		if g.NUMANode != wantNUMA[g.Index] {
			t.Fatalf("stored GPU %d NUMANode = %d, want %d", g.Index, g.NUMANode, wantNUMA[g.Index])
		}
	}
}
