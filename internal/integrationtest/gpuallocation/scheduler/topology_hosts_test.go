package scheduler_test

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/pkg/topoparse"
)

// hostTopology parses a matrix of a real host. The nvidia-smi-topo-* files are
// `nvidia-smi topo -m` as printed; the *-topo-* files of the other hosts are
// that layout rebuilt from the links, CPU affinity and NUMA nodes their agents
// reported (2026-12-24).
func hostTopology(t *testing.T, name string) *topoparse.Topology {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "pkg", "topoparse", "testdata", name+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	topo, err := topoparse.ParseAuto(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	return topo
}

func hostNode(topo *topoparse.Topology) scheduler.NodeSnapshot {
	node := scheduler.NodeSnapshot{UUID: "host", Vendor: "nvidia", DtypeSupported: true, DiskAvailBytes: 1 << 50, Topology: topo}
	for _, g := range topo.GPUs {
		node.GPUs = append(node.GPUs, scheduler.GPU{Index: g.Index, MemoryTotal: 48 * gib, NUMANode: g.NUMANode, Schedulable: true,
			PartitionBackends: []string{accelerator.BackendNVIDIALogical}})
	}
	return node
}

func wholeCards(tp int) scheduler.Request {
	return scheduler.Request{WeightBytes: 2 * gib, HeadCount: 24, GPUMemUtil: 0.9, AllowedTPs: []int{tp}}
}

func slice(limit int64) scheduler.Request {
	return scheduler.Request{WeightBytes: 2 * gib, HeadCount: 24, GPUMemUtil: 0.8, AllowedTPs: []int{1}, PerGPULimitBytes: limit, PartitionBackend: accelerator.BackendNVIDIALogical}
}

func requireCards(t *testing.T, res scheduler.Result, want []int, reason string) {
	t.Helper()
	if !res.OK || !reflect.DeepEqual(res.Plan.GPUIndexes, want) {
		t.Fatalf("ok=%v plan=%+v message=%+v, want cards %v", res.OK, res.Plan, res.Message, want)
	}
	if !slices.ContainsFunc(res.Plan.Reasons, func(r scheduler.Reason) bool { return r.Code == reason }) {
		t.Fatalf("reasons=%+v, want %s", res.Plan.Reasons, reason)
	}
}

// The group each real host gives a request while idle and with cards taken.
func TestCardGroupsOnRealHosts(t *testing.T) {
	const (
		single, nvlink  = scheduler.ReasonTopologySingle, scheduler.ReasonTopologyNVLink
		sameNUMA, cross = scheduler.ReasonTopologyNUMA, scheduler.ReasonTopologyCross
	)
	all := []int{0, 1, 2, 3, 4, 5, 6, 7}
	for _, tc := range []struct {
		host   string
		taken  []int
		tp     int
		want   []int
		reason string
	}{
		// Two CPUs, four cards each: a switch pair (PIX) twice, joined by NODE
		// on the L20 host and by PHB on the RTX 3060 host.
		{"nvidia-smi-topo-l20-8", nil, 2, []int{0, 1}, sameNUMA},
		{"nvidia-smi-topo-l20-8", nil, 4, []int{0, 1, 2, 3}, sameNUMA},
		{"nvidia-smi-topo-l20-8", nil, 8, all, cross},
		{"nvidia-smi-topo-l20-8", []int{0}, 2, []int{2, 3}, sameNUMA},
		{"nvidia-smi-topo-l20-8", []int{0}, 4, []int{4, 5, 6, 7}, sameNUMA},
		{"nvidia-smi-topo-rtx3060-8", []int{0}, 2, []int{2, 3}, sameNUMA},
		{"nvidia-smi-topo-rtx3060-8", []int{0}, 4, []int{4, 5, 6, 7}, sameNUMA},
		{"nvidia-smi-topo-rtx3060-8", nil, 8, all, cross},

		// NVLink bridges join 0-1, 2-3 and 6-7; 4 and 5 have none, so a single
		// card comes from there and leaves every bridge whole.
		{"nvidia-topo-rtx3090-nvlink-pairs-8", nil, 1, []int{4}, single},
		{"nvidia-topo-rtx3090-nvlink-pairs-8", nil, 2, []int{0, 1}, nvlink},
		{"nvidia-topo-rtx3090-nvlink-pairs-8", nil, 4, []int{0, 1, 2, 3}, sameNUMA},
		{"nvidia-topo-rtx3090-nvlink-pairs-8", nil, 6, []int{0, 1, 2, 3, 6, 7}, cross},
		{"nvidia-topo-rtx3090-nvlink-pairs-8", []int{0}, 6, []int{2, 3, 4, 5, 6, 7}, cross},

		// One CPU, two switch trees of four: PIX inside 0-1 and 4-5, PXB in the
		// rest of a tree, NODE between the trees.
		{"nvidia-topo-rtx3090-pxb-8", []int{0}, 2, []int{4, 5}, sameNUMA},
		{"nvidia-topo-rtx3090-pxb-8", []int{0}, 4, []int{4, 5, 6, 7}, sameNUMA},
		{"nvidia-topo-rtx3090-pxb-8", nil, 8, all, sameNUMA},

		// One of eight cards is missing: switch groups of four and three.
		{"nvidia-topo-rtx3090-7", nil, 4, []int{0, 1, 2, 3}, sameNUMA},

		// NVSwitch across two CPUs: every group is fast, one CPU still wins.
		{"nvidia-topo-h20-8", []int{0}, 4, []int{4, 5, 6, 7}, nvlink},
		{"nvidia-topo-h20-8", nil, 8, all, nvlink},

		// Four NUMA nodes of two cards, SYS between them: a pair never splits.
		{"ascend-topo-910b4-8", []int{0}, 2, []int{2, 3}, sameNUMA},
		{"ascend-topo-910b4-8", []int{0}, 4, []int{2, 3, 4, 5}, cross},
	} {
		name := tc.host + "/tp" + string(rune('0'+tc.tp))
		if tc.taken != nil {
			name += "/card0-taken"
		}
		t.Run(name, func(t *testing.T) {
			node := hostNode(hostTopology(t, tc.host))
			for _, index := range tc.taken {
				node.GPUs[index].AllocatedBytes = node.GPUs[index].MemoryTotal
				node.GPUs[index].WholeGPUAllocated = true
			}
			requireCards(t, scheduler.Schedule(wholeCards(tc.tp), node), tc.want, tc.reason)
		})
	}
}

// The deployments run in this order on the L20 host: slices gather on one card
// while it has room, so the whole-card groups after them still find a switch
// pair and then a whole CPU.
func TestSlicesAndGroupsFillARealHost(t *testing.T) {
	node := hostNode(hostTopology(t, "nvidia-smi-topo-l20-8"))
	for _, step := range []struct {
		name   string
		req    scheduler.Request
		want   []int
		reason string
	}{
		{"first 8 GiB slice", slice(8 * gib), []int{0}, scheduler.ReasonTopologySingle},
		{"second 8 GiB slice", slice(8 * gib), []int{0}, scheduler.ReasonTopologySingle},
		{"two whole cards", wholeCards(2), []int{2, 3}, scheduler.ReasonTopologyNUMA},
		{"four whole cards", wholeCards(4), []int{4, 5, 6, 7}, scheduler.ReasonTopologyNUMA},
		{"40 GiB slice does not fit beside the others", slice(40 * gib), []int{1}, scheduler.ReasonTopologySingle},
		{"third 8 GiB slice", slice(8 * gib), []int{0}, scheduler.ReasonTopologySingle},
	} {
		t.Run(step.name, func(t *testing.T) {
			requireCards(t, scheduler.Schedule(step.req, node), step.want, step.reason)
		})
		for _, index := range step.want {
			claim := step.req.PerGPULimitBytes
			if claim == 0 {
				claim = node.GPUs[index].MemoryTotal
				node.GPUs[index].WholeGPUAllocated = true
			}
			node.GPUs[index].AllocatedBytes += claim
		}
	}
	if res := scheduler.Schedule(wholeCards(1), node); res.OK {
		t.Fatalf("a whole card was planned on a full host: %+v", res.Plan)
	}
}

// A slice joins the card that already carries one, wherever that card is, and
// leaves the empty cards to whole-card requests.
func TestSliceJoinsTheSharedCardOnRealHosts(t *testing.T) {
	for _, host := range []string{"nvidia-smi-topo-l20-8", "nvidia-smi-topo-rtx3060-8", "nvidia-topo-rtx3090-nvlink-pairs-8",
		"nvidia-topo-rtx3090-pxb-8", "nvidia-topo-rtx3090-7", "nvidia-topo-h20-8"} {
		t.Run(host, func(t *testing.T) {
			node := hostNode(hostTopology(t, host))
			last := len(node.GPUs) - 1
			node.GPUs[last].AllocatedBytes = 8 * gib
			requireCards(t, scheduler.Schedule(slice(8*gib), node), []int{node.GPUs[last].Index}, scheduler.ReasonTopologySingle)
		})
	}
}
