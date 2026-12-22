package hub

import (
	"io"
	"log/slog"
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
	"gpuworks.ai/gpuworks/pkg/topoparse"
)

// The store parses no vendor output of its own: the hub, which receives the
// reports, gives it the parser. Without it a node would silently lose its
// interconnect matrix.
func TestNewHubGivesTheStoreItsTopologyParser(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "hub_topology_parser"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	New(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	node, err := st.RegisterNode("n1", store.HashToken("t"), "n1")
	if err != nil {
		t.Fatal(err)
	}
	ok := true
	raw := "\tNPU0\tNPU1\tCPU Affinity\tNUMA Affinity\nNPU0\t X \tHCCS\t0-31\t0\nNPU1\tHCCS\t X \t0-31\t0\n"
	cards := []proto.GPUInfo{{Index: 0, Vendor: "ascend", NUMANode: 1}, {Index: 1, Vendor: "ascend", NUMANode: -1}}
	if err := st.UpdateNodeStatus("n1", proto.NodeStatus{GPUProbeOK: &ok, GPUs: cards, TopoRaw: raw}); err != nil {
		t.Fatal(err)
	}
	topo := topoparse.ParseJSON(st.NodeTopologyJSON(node.ID))
	if topo == nil || len(topo.Matrix) != 2 || !reflect.DeepEqual(topo.FastCliques, [][]int{{0, 1}}) {
		t.Fatalf("stored topology: %+v", topo)
	}
	// The reported NUMA node wins where it is known; an unknown one leaves
	// what the vendor table says.
	if want := map[int][]int{1: {0}, 0: {1}}; !reflect.DeepEqual(topo.NUMAGroups, want) {
		t.Fatalf("NUMA groups %v, want %v", topo.NUMAGroups, want)
	}
}
