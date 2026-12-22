package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/pkg/topoparse"
)

func parseTopoJSONForTest(raw string, reported ...[]proto.GPUInfo) string {
	var numa map[int]int
	if len(reported) > 0 {
		numa = make(map[int]int, len(reported[0]))
		for _, g := range reported[0] {
			numa[g.Index] = g.NUMANode
		}
	}
	return topoparse.ParseToJSON(raw, numa)
}

func TestParseTopoJSONAcceptsAscendHCCS(t *testing.T) {
	raw := "\tNPU2\tNPU4\tCPU Affinity\tNUMA Affinity\n" +
		"NPU2\t X \tHCCS\t0-31\t0\n" +
		"NPU4\tHCCS\t X \t0-31\t0\n"
	js := parseTopoJSONForTest(raw)
	if js == "" {
		t.Fatal("parseTopoJSON returned empty")
	}
	var topo topoparse.Topology
	if err := json.Unmarshal([]byte(js), &topo); err != nil {
		t.Fatal(err)
	}
	if len(topo.GPUs) != 2 || topo.GPUs[0].Index != 2 || topo.GPUs[1].Index != 4 {
		t.Fatalf("GPUs = %+v", topo.GPUs)
	}
	if len(topo.FastCliques) != 1 || len(topo.FastCliques[0]) != 2 {
		t.Fatalf("FastCliques = %+v", topo.FastCliques)
	}
}

func storedTopology(t *testing.T, s *Store, uuid string) *topoparse.Topology {
	t.Helper()
	n, err := s.NodeByUUID(uuid)
	if err != nil {
		t.Fatal(err)
	}
	return topoparse.ParseJSON(s.NodeTopologyJSON(n.ID))
}

// A vendor whose topology output does not parse (AMD's PCI/NUMA table) still
// gets its cards' NUMA groups; a matrix stored earlier is never replaced by
// them, and a matrix that parses replaces them.
func TestTopologyFallsBackToReportedNUMAWithoutErasingAMatrix(t *testing.T) {
	s := newTestStore(t)
	s.SetTopologyParser(func(raw string, reported []proto.GPUInfo) string {
		return parseTopoJSONForTest(raw, reported)
	})
	if _, err := s.RegisterNode("uuid-topo", HashToken("t"), "topo-host"); err != nil {
		t.Fatal(err)
	}
	ok := true
	cards := []proto.GPUInfo{
		{Index: 1, UUID: "amd-1", Vendor: "amd", NUMANode: 1, Healthy: true},
		{Index: 0, UUID: "amd-0", Vendor: "amd", NUMANode: 0, Healthy: true},
		{Index: -1, Vendor: "amd", PCIeBDF: "0000:1a:00.0", Ownership: accelerator.CardWithoutDriver},
	}
	report := func(raw string) {
		t.Helper()
		if err := s.UpdateNodeStatus("uuid-topo", proto.NodeStatus{GPUProbeOK: &ok, GPUs: cards, TopoRaw: raw}); err != nil {
			t.Fatal(err)
		}
	}

	report("DRM\tBDF\tNUMA\n0\t0000:43:00.0\t0\n1\t0000:c3:00.0\t1\n")
	topo := storedTopology(t, s, "uuid-topo")
	if topo == nil || len(topo.Matrix) != 0 || len(topo.GPUs) != 2 || topo.GPUs[0].Index != 0 {
		t.Fatalf("NUMA-only topology = %+v", topo)
	}
	if !reflect.DeepEqual(topo.NUMAGroups, map[int][]int{0: {0}, 1: {1}}) {
		t.Fatalf("NUMAGroups = %v", topo.NUMAGroups)
	}

	report("\tGPU0\tGPU1\tCPU Affinity\tNUMA Affinity\nGPU0\t X \tXGMI\t0-15\t0\nGPU1\tXGMI\t X \t16-31\t1\n")
	topo = storedTopology(t, s, "uuid-topo")
	if topo == nil || len(topo.Matrix) != 2 || !reflect.DeepEqual(topo.FastCliques, [][]int{{0, 1}}) {
		t.Fatalf("parsed topology = %+v", topo)
	}

	report("garbled")
	report("")
	if again := storedTopology(t, s, "uuid-topo"); again == nil || len(again.Matrix) != 2 {
		t.Fatalf("an unparsable report replaced the matrix: %+v", again)
	}
}

func TestTopologyWithoutKnownNUMAStaysEmpty(t *testing.T) {
	if got := numaOnlyTopoJSON([]proto.GPUInfo{{Index: 0, NUMANode: -1}}); got != "" {
		t.Fatalf("numaOnlyTopoJSON = %s", got)
	}
	if topoJSONHasMatrix("") || topoJSONHasMatrix("not json") || topoJSONHasMatrix(`{"GPUs":[{"Index":0}]}`) {
		t.Fatal("a topology without a matrix counted as one")
	}
}

func TestParseTopoJSONDoesNotEraseParsedNUMAWithUnknownReportedNUMA(t *testing.T) {
	raw := "\tNPU0\tNPU1\tCPU Affinity\tNUMA Affinity\n" +
		"NPU0\t X \tUB\t0-31\t0\n" +
		"NPU1\tUB\t X \t32-63\t1\n"
	js := parseTopoJSONForTest(raw, []proto.GPUInfo{
		{Index: 0, NUMANode: -1},
		{Index: 1, NUMANode: -1},
	})
	if js == "" {
		t.Fatal("parseTopoJSON returned empty")
	}
	var topo topoparse.Topology
	if err := json.Unmarshal([]byte(js), &topo); err != nil {
		t.Fatal(err)
	}
	if topo.GPUs[0].NUMANode != 0 || topo.GPUs[1].NUMANode != 1 {
		t.Fatalf("GPUs = %+v, want NUMA 0 and 1 preserved", topo.GPUs)
	}
	if len(topo.NUMAGroups[0]) != 1 || len(topo.NUMAGroups[1]) != 1 {
		t.Fatalf("NUMAGroups = %+v", topo.NUMAGroups)
	}
	if len(topo.FastCliques) != 1 || len(topo.FastCliques[0]) != 2 {
		t.Fatalf("FastCliques = %+v, want [0 1]", topo.FastCliques)
	}
}

func TestParseTopoJSON950DTWithReportedNUMAProducesTwoGroupsAndNoCrossCPUWarning(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "pkg", "topoparse", "testdata", "npu-smi-topo-950dt.txt"))
	if err != nil {
		t.Fatal(err)
	}
	reported := []proto.GPUInfo{
		{Index: 0, NUMANode: 3},
		{Index: 1, NUMANode: 3},
		{Index: 2, NUMANode: 3},
		{Index: 3, NUMANode: 3},
		{Index: 4, NUMANode: 1},
		{Index: 5, NUMANode: 1},
		{Index: 6, NUMANode: 1},
		{Index: 7, NUMANode: 1},
	}
	js := parseTopoJSONForTest(string(raw), reported)
	if js == "" {
		t.Fatal("parseTopoJSON returned empty")
	}
	var topo topoparse.Topology
	if err := json.Unmarshal([]byte(js), &topo); err != nil {
		t.Fatal(err)
	}
	wantGroups := map[int][]int{
		1: {4, 5, 6, 7},
		3: {0, 1, 2, 3},
	}
	if !reflect.DeepEqual(topo.NUMAGroups, wantGroups) {
		t.Fatalf("NUMAGroups = %+v, want %+v", topo.NUMAGroups, wantGroups)
	}
	spread := topo.SpreadOf(nil)
	if len(spread.CrossCPUPairs) != 0 {
		t.Fatalf("UB fast mesh across two NUMA nodes must not flag CrossCPUPairs: %+v", spread.CrossCPUPairs)
	}
}
