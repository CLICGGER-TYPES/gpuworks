package scheduler

import (
	"math/bits"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/pkg/topoparse"
)

// real16CardPPUZW810ETopo returns the parsed topology of a dual-socket 16-card
// T-Head PPU-ZW810E server (4 NUMA nodes, 2 CPU sockets × 8-card ICN hypercubes,
// plus cross-socket Rear Groups).
func real16CardPPUZW810ETopo(t *testing.T) (*topoparse.Topology, []GPU) {
	t.Helper()
	raw := `
         PPU0    PPU1    PPU2    PPU3    PPU4    PPU5    PPU6    PPU7    PPU8    PPU9    PPU10   PPU11   PPU12   PPU13   PPU14   PPU15   CPU Affinity    NUMA Affinity
 PPU0    X       ICN1    ICN1    SYS     ICN1    SYS     SYS     SYS     SYS     SYS     SYS     SYS     ICN2    SYS     ICN2    SYS     48-95,144-191   2-3
 PPU1    ICN1    X       SYS     SYS     SYS     SYS     ICN1    SYS     SYS     SYS     SYS     SYS     ICN2    SYS     ICN1    ICN2    48-95,144-191   2-3
 PPU2    ICN1    SYS     X       ICN2    SYS     SYS     SYS     SYS     ICN1    SYS     SYS     SYS     SYS     ICN2    SYS     ICN1    0-47,96-143     0-1
 PPU3    SYS     SYS     ICN2    X       SYS     SYS     SYS     SYS     SYS     SYS     SYS     ICN1    SYS     ICN1    ICN2    ICN1    0-47,96-143     0-1
 PPU4    ICN1    SYS     SYS     SYS     X       ICN2    ICN1    ICN2    ICN1    SYS     SYS     SYS     SYS     SYS     SYS     SYS     48-95,144-191   2-3
 PPU5    SYS     SYS     SYS     SYS     ICN2    X       ICN2    ICN1    SYS     ICN1    SYS     SYS     ICN1    SYS     SYS     SYS     48-95,144-191   2-3
 PPU6    SYS     ICN1    SYS     SYS     ICN1    ICN2    X       ICN1    SYS     SYS     ICN2    SYS     SYS     SYS     SYS     SYS     48-95,144-191   2-3
 PPU7    SYS     SYS     SYS     SYS     ICN2    ICN1    ICN1    X       SYS     SYS     SYS     ICN2    SYS     SYS     ICN1    SYS     48-95,144-191   2-3
 PPU8    SYS     SYS     ICN1    SYS     ICN1    SYS     SYS     SYS     X       ICN2    ICN1    ICN2    SYS     SYS     SYS     SYS     0-47,96-143     0-1
 PPU9    SYS     SYS     SYS     SYS     SYS     ICN1    SYS     SYS     ICN2    X       ICN2    ICN1    SYS     ICN1    SYS     SYS     0-47,96-143     0-1
 PPU10   SYS     SYS     SYS     SYS     SYS     SYS     ICN2    SYS     ICN1    ICN2    X       ICN1    SYS     SYS     SYS     ICN1    0-47,96-143     0-1
 PPU11   SYS     SYS     SYS     ICN1    SYS     SYS     SYS     ICN2    ICN2    ICN1    ICN1    X       SYS     SYS     SYS     SYS     0-47,96-143     0-1
 PPU12   ICN2    ICN2    SYS     SYS     SYS     ICN1    SYS     SYS     SYS     SYS     SYS     SYS     X       ICN1    ICN1    SYS     48-95,144-191   2-3
 PPU13   SYS     SYS     ICN2    ICN1    SYS     SYS     SYS     SYS     SYS     ICN1    SYS     SYS     ICN1    X       SYS     ICN2    0-47,96-143     0-1
 PPU14   ICN2    ICN1    SYS     ICN2    SYS     SYS     SYS     ICN1    SYS     SYS     SYS     SYS     ICN1    SYS     X       SYS     48-95,144-191   2-3
 PPU15   SYS     ICN2    ICN1    ICN1    SYS     SYS     SYS     SYS     SYS     SYS     ICN1    SYS     SYS     ICN2    SYS     X       0-47,96-143     0-1
`
	topo, err := topoparse.ParseMatrix(raw)
	if err != nil {
		t.Fatalf("ParseMatrix: %v", err)
	}
	// Exact PCIe sysfs NUMA mapping reported by agent.
	numaByIdx := []int{3, 2, 0, 1, 3, 3, 2, 2, 0, 0, 1, 1, 3, 0, 2, 1}
	gpus := make([]GPU, 16)
	for i := range gpus {
		topo.GPUs[i].NUMANode = numaByIdx[i]
		gpus[i] = gpu(i, 96, true, numaByIdx[i])
	}
	return topo, gpus
}

func makeMatrixTopo(n int, numa []int, linkFn func(i, j int) topoparse.Link) *topoparse.Topology {
	topo := &topoparse.Topology{
		GPUs:   make([]topoparse.GPU, n),
		Matrix: make([][]topoparse.Link, n),
	}
	for i := range n {
		topo.GPUs[i] = topoparse.GPU{Index: i, NUMANode: numa[i]}
		topo.Matrix[i] = make([]topoparse.Link, n)
		for j := range n {
			if i == j {
				topo.Matrix[i][j] = topoparse.Link{Raw: "X", Class: topoparse.LinkSelf}
			} else {
				topo.Matrix[i][j] = linkFn(i, j)
			}
		}
	}
	return topo
}

func TestSelectGroup16CardPPUZW810E(t *testing.T) {
	topo, gpus := real16CardPPUZW810ETopo(t)

	socket1 := []int{0, 1, 4, 5, 6, 7, 12, 14}
	socket0 := []int{2, 3, 8, 9, 10, 11, 13, 15}

	// (1) Full idle 16-card PPU picking TP=8 must pick a single-socket 8-card ICN
	// hypercube instead of naive [0..7] or cross-socket rear groups.
	got8, conn8, score8 := selectGroup(gpus, 8, topo)
	if !reflect.DeepEqual(got8, socket1) {
		t.Fatalf("TP=8 full idle: got %v (conn=%s score=%d), want single-socket %v", got8, conn8, score8, socket1)
	}
	if conn8 != "same_cpu" || score8 != 20 {
		t.Fatalf("TP=8 full idle classification: conn=%s score=%d, want same_cpu/20", conn8, score8)
	}

	// (2) If one card in socket1 (GPU 0) is busy, TP=8 must switch cleanly to intact socket0.
	busySocket1 := slices.Clone(gpus[1:])
	got8Alt, conn8Alt, _ := selectGroup(busySocket1, 8, topo)
	if !reflect.DeepEqual(got8Alt, socket0) {
		t.Fatalf("TP=8 with GPU0 busy: got %v (conn=%s), want intact socket0 %v", got8Alt, conn8Alt, socket0)
	}

	// (3) TP=4 picks a full 4-card ICN clique with maximum ICN bonds (both
	// {0,1,12,14} and {4,5,6,7} have 3×ICN2 + 3×ICN1 = 9 bonds; lowest index wins).
	got4, conn4, score4 := selectGroup(gpus, 4, topo)
	want4 := []int{0, 1, 12, 14}
	if !reflect.DeepEqual(got4, want4) || conn4 != "nvlink" || score4 != 30 {
		t.Fatalf("TP=4: got %v (conn=%s score=%d), want %v (nvlink/30)", got4, conn4, score4, want4)
	}

	// (4) TP=2 picks a same-NUMA ICN2 pair (e.g. {0,12} on NUMA 3).
	got2, conn2, score2 := selectGroup(gpus, 2, topo)
	if len(got2) != 2 || conn2 != "nvlink" || score2 != 30 {
		t.Fatalf("TP=2: got %v (conn=%s score=%d), want 2-card nvlink/30", got2, conn2, score2)
	}
	lk := topo.LinkBetween(got2[0], got2[1])
	if lk.Class != topoparse.LinkNVLink || lk.NVLinkBonds != 2 {
		t.Fatalf("TP=2 link %v: got %+v, want ICN2", got2, lk)
	}
	if gpus[got2[0]].NUMANode != gpus[got2[1]].NUMANode {
		t.Fatalf("TP=2 %v crossed NUMA (%d vs %d)", got2, gpus[got2[0]].NUMANode, gpus[got2[1]].NUMANode)
	}
}

func TestSelectGroup16CardDualSocket4NUMAPCIe(t *testing.T) {
	// Dual-socket 16-card server:
	// CPU 0 (NUMA 0: 0..3, NUMA 1: 4..7) with PIX within NUMA, NODE between NUMA 0 & 1.
	// CPU 1 (NUMA 2: 8..11, NUMA 3: 12..15) with PIX within NUMA, NODE between NUMA 2 & 3.
	// Cross-socket pairs are SYS.
	numa := []int{0, 0, 0, 0, 1, 1, 1, 1, 2, 2, 2, 2, 3, 3, 3, 3}
	topo := makeMatrixTopo(16, numa, func(i, j int) topoparse.Link {
		if numa[i] == numa[j] {
			return topoparse.Link{Raw: "PIX", Class: topoparse.LinkPIX}
		}
		if numa[i]/2 == numa[j]/2 {
			return topoparse.Link{Raw: "NODE", Class: topoparse.LinkNODE}
		}
		return topoparse.Link{Raw: "SYS", Class: topoparse.LinkSYS}
	})
	gpus := make([]GPU, 16)
	for i := range gpus {
		gpus[i] = gpu(i, 48, true, numa[i])
	}

	// GPU 0 is busy -> CPU 0 only has 7 free cards, so TP=8 must pick CPU 1 [8..15] with 0 SYS.
	free := gpus[1:]
	got8, conn8, score8 := selectGroup(free, 8, topo)
	want8 := []int{8, 9, 10, 11, 12, 13, 14, 15}
	if !reflect.DeepEqual(got8, want8) || conn8 != "same_cpu" || score8 != 5 {
		t.Fatalf("PCIe TP=8 with GPU0 busy: got %v (conn=%s score=%d), want %v (same_cpu/5)", got8, conn8, score8, want8)
	}

	// Best-fit: TP=4 when CPU 0 has 7 free (NUMA 0 has 3, NUMA 1 has 4) and CPU 1 has 8 free.
	// Should pick NUMA 1 [4,5,6,7] inside the already-partial CPU 0 socket, preserving intact CPU 1!
	got4, conn4, score4 := selectGroup(free, 4, topo)
	want4 := []int{4, 5, 6, 7}
	if !reflect.DeepEqual(got4, want4) || conn4 != "numa" || score4 != 10 {
		t.Fatalf("PCIe TP=4 best-fit: got %v (conn=%s score=%d), want %v (numa/10)", got4, conn4, score4, want4)
	}

	// Best-fit TP=1: GPU 0 busy leaves NUMA 0 with 3 free cards (smallest domain) -> picks GPU 1.
	got1, conn1, score1 := selectGroup(free, 1, topo)
	want1 := []int{1}
	if !reflect.DeepEqual(got1, want1) || conn1 != "single" || score1 != 0 {
		t.Fatalf("PCIe TP=1 best-fit: got %v (conn=%s score=%d), want %v", got1, conn1, score1, want1)
	}
}

func TestSelectGroup8CardNVLinkPrefersSameNUMAForTP4(t *testing.T) {
	// 8-card full NVLink mesh split across NUMA 0 (0,2,4,6) and NUMA 1 (1,3,5,7).
	numa := []int{0, 1, 0, 1, 0, 1, 0, 1}
	topo := makeMatrixTopo(8, numa, func(i, j int) topoparse.Link {
		return topoparse.Link{Raw: "NV12", Class: topoparse.LinkNVLink, NVLinkBonds: 12}
	})
	topo.FastCliques = [][]int{{0, 1, 2, 3, 4, 5, 6, 7}}
	gpus := make([]GPU, 8)
	for i := range gpus {
		gpus[i] = gpu(i, 80, true, numa[i])
	}

	got4, conn4, score4 := selectGroup(gpus, 4, topo)
	want4 := []int{0, 2, 4, 6}
	if !reflect.DeepEqual(got4, want4) || conn4 != "nvlink" || score4 != 30 {
		t.Fatalf("NVLink TP=4 same-NUMA: got %v (conn=%s score=%d), want %v (nvlink/30)", got4, conn4, score4, want4)
	}
}

func TestSelectGroupAscend910C2Plus6Planes(t *testing.T) {
	// Ascend 910C 8-card dual HCCS planes: {0,1} (2-card) and {2,3,4,5,6,7} (6-card).
	numa := []int{0, 0, 0, 0, 1, 1, 1, 1}
	topo := makeMatrixTopo(8, numa, func(i, j int) topoparse.Link {
		if (i <= 1 && j <= 1) || (i >= 2 && j >= 2) {
			return topoparse.Link{Raw: "HCCS", Class: topoparse.LinkNVLink}
		}
		return topoparse.Link{Raw: "SYS", Class: topoparse.LinkSYS}
	})
	gpus := make([]GPU, 8)
	for i := range gpus {
		gpus[i] = gpu(i, 64, true, numa[i])
	}

	// TP=4 must land inside the 6-card plane {2..7} and prefer the 4-card single-NUMA subset {4,5,6,7}.
	got4, conn4, score4 := selectGroup(gpus, 4, topo)
	want4 := []int{4, 5, 6, 7}
	if !reflect.DeepEqual(got4, want4) || conn4 != "nvlink" || score4 != 30 {
		t.Fatalf("Ascend 2+6 TP=4: got %v (conn=%s score=%d), want %v (nvlink/30)", got4, conn4, score4, want4)
	}

	// TP=2 should best-fit into the 2-card plane {0,1} so the 6-card plane stays intact!
	got2, conn2, score2 := selectGroup(gpus, 2, topo)
	want2 := []int{0, 1}
	if !reflect.DeepEqual(got2, want2) || conn2 != "nvlink" || score2 != 30 {
		t.Fatalf("Ascend 2+6 TP=2 best-fit: got %v (conn=%s score=%d), want %v (nvlink/30)", got2, conn2, score2, want2)
	}
}

func TestSelectGroupEdgeCases(t *testing.T) {
	// (1) Unknown NUMA (-1) must NOT merge into same-NUMA.
	gpusUnknown := []GPU{gpu(0, 24, true, -1), gpu(1, 24, true, -1)}
	got, conn, score := selectGroup(gpusUnknown, 2, nil)
	if !reflect.DeepEqual(got, []int{0, 1}) || conn != "cross" || score != -10 {
		t.Fatalf("unknown NUMA: got %v (conn=%s score=%d), want [0 1] (cross/-10)", got, conn, score)
	}

	// (2) Clique-only legacy topology without Matrix still grants nvlink/30.
	gpusLegacy := []GPU{gpu(0, 48, true, 0), gpu(1, 48, true, 0), gpu(2, 48, true, 1), gpu(3, 48, true, 1)}
	legacyTopo := &topoparse.Topology{NVLinkCliques: [][]int{{2, 3}}}
	gotLegacy, connLegacy, scoreLegacy := selectGroup(gpusLegacy, 2, legacyTopo)
	if !reflect.DeepEqual(gotLegacy, []int{2, 3}) || connLegacy != "nvlink" || scoreLegacy != 30 {
		t.Fatalf("clique-only legacy: got %v (conn=%s score=%d), want [2 3] (nvlink/30)", gotLegacy, connLegacy, scoreLegacy)
	}

	// (3) Deterministic regardless of input slice order.
	shuffled := []GPU{gpu(3, 48, true, 1), gpu(1, 48, true, 0), gpu(2, 48, true, 1), gpu(0, 48, true, 0)}
	gotDet, connDet, _ := selectGroup(shuffled, 2, nil)
	if !reflect.DeepEqual(gotDet, []int{0, 1}) || connDet != "numa" {
		t.Fatalf("deterministic NUMA: got %v (conn=%s), want [0 1] (numa)", gotDet, connDet)
	}

	// (4) Large 32-card full-mesh triggers greedy fallback cleanly and returns exact size.
	numa32 := make([]int, 32)
	gpus32 := make([]GPU, 32)
	for i := range 32 {
		numa32[i] = i / 8
		gpus32[i] = gpu(i, 80, true, numa32[i])
	}
	topo32 := makeMatrixTopo(32, numa32, func(i, j int) topoparse.Link {
		return topoparse.Link{Raw: "NV18", Class: topoparse.LinkNVLink, NVLinkBonds: 18}
	})
	got32, conn32, score32 := selectGroup(gpus32, 8, topo32)
	want32 := []int{0, 1, 2, 3, 4, 5, 6, 7}
	if !reflect.DeepEqual(got32, want32) || conn32 != "nvlink" || score32 != 30 {
		t.Fatalf("32-card greedy TP=8: got %v (conn=%s score=%d), want %v (nvlink/30)", got32, conn32, score32, want32)
	}
}

func BenchmarkSelectGroup16CardPPU(b *testing.B) {
	t := &testing.T{}
	topo, gpus := real16CardPPUZW810ETopo(t)
	b.ResetTimer()
	for range b.N {
		selectGroup(gpus, 8, topo)
	}
}

// uniformTopo is n cards, eight to a NUMA node, every pair joined by link.
func uniformTopo(n int, link topoparse.Link) (*topoparse.Topology, []GPU) {
	numa := make([]int, n)
	gpus := make([]GPU, n)
	for i := range gpus {
		numa[i] = i / 8
		gpus[i] = gpu(i, 64, true, numa[i])
	}
	return makeMatrixTopo(n, numa, func(int, int) topoparse.Link { return link }), gpus
}

// PHB stays under one host bridge, NODE crosses between two.
func TestSelectGroupPrefersPHBOverNODE(t *testing.T) {
	topo := makeMatrixTopo(4, []int{0, 0, 0, 0}, func(i, j int) topoparse.Link {
		if i%2 == j%2 {
			return topoparse.Link{Raw: "PHB", Class: topoparse.LinkPHB}
		}
		return topoparse.Link{Raw: "NODE", Class: topoparse.LinkNODE}
	})
	gpus := []GPU{gpu(0, 48, true, 0), gpu(1, 48, true, 0), gpu(2, 48, true, 0), gpu(3, 48, true, 0)}
	if got, _, _ := selectGroup(gpus, 2, topo); !reflect.DeepEqual(got, []int{0, 2}) {
		t.Fatalf("got %v, want the PHB pair [0 2]", got)
	}
}

func TestSelectGroupPartlyUnknownNUMAIsNotSameCPU(t *testing.T) {
	_, conn, score := selectGroup([]GPU{gpu(0, 48, true, 0), gpu(1, 48, true, -1)}, 2, nil)
	if conn != "cross" || score != -10 {
		t.Fatalf("conn=%s score=%d, want cross/-10", conn, score)
	}
}

// GPU 0 is full, GPU 1 already carries a slice, GPU 4 is the last empty card
// of its NUMA node: a new slice joins GPU 1 and every empty card stays empty.
func TestSchedulePartitionJoinsASharedCard(t *testing.T) {
	topo, gpus := uniformTopo(8, topoparse.Link{Raw: "SYS", Class: topoparse.LinkSYS})
	for i := range gpus {
		gpus[i].NUMANode = i / 4
		topo.GPUs[i].NUMANode = i / 4
		gpus[i].PartitionBackends = []string{"nvidia-dgpu"}
		if i == 0 || i > 4 {
			gpus[i].AllocatedBytes = gpus[i].MemoryTotal
		}
	}
	gpus[1].AllocatedBytes = 12 * giB
	node := NodeSnapshot{UUID: "n1", DtypeSupported: true, DiskAvailBytes: 1 << 50, GPUs: gpus, Topology: topo}
	res := Schedule(Request{WeightBytes: 4 * giB, PerGPULimitBytes: 8 * giB, PartitionBackend: "nvidia-dgpu", GPUMemUtil: 0.9}, node)
	if !res.OK || !reflect.DeepEqual(res.Plan.GPUIndexes, []int{1}) {
		t.Fatalf("got ok=%v plan=%+v, want GPU 1", res.OK, res.Plan)
	}
}

// The exact search skips interchangeable cards and prunes; it must still
// return what scoring every group returns.
func TestExactDomainMatchesExhaustiveSearch(t *testing.T) {
	links := []topoparse.Link{
		{Raw: "SYS", Class: topoparse.LinkSYS}, {Raw: "NODE", Class: topoparse.LinkNODE}, {Raw: "PHB", Class: topoparse.LinkPHB},
		{Raw: "PIX", Class: topoparse.LinkPIX}, {Raw: "NV2", Class: topoparse.LinkNVLink, NVLinkBonds: 2}, {Raw: "NV4", Class: topoparse.LinkNVLink, NVLinkBonds: 4}, {},
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for round := range 400 {
		const n = 8
		// Links between blocks of cards, so that many cards are interchangeable.
		block := make([]int, n)
		numa := make([]int, n)
		gpus := make([]GPU, n)
		for i := range n {
			block[i] = rng.IntN(1 + round%n)
			numa[i] = block[i]%3 - 1
			gpus[i] = gpu(i, 48, true, numa[i])
		}
		var between [n][n]topoparse.Link
		for a := range n {
			for b := a; b < n; b++ {
				between[a][b] = links[rng.IntN(len(links))]
				between[b][a] = between[a][b]
			}
		}
		topo := makeMatrixTopo(n, numa, func(i, j int) topoparse.Link { return between[block[i]][block[j]] })
		for i := range n {
			topo.GPUs[i].CPUAffinity = []string{"", "0-7", "8-15"}[block[i]%3]
		}
		tv := buildTopoView(gpus, topo)
		all := []int{0, 1, 2, 3, 4, 5, 6, 7}
		for k := 2; k < n; k++ {
			var want groupScore
			for mask := uint(0); mask < 1<<n; mask++ {
				if bits.OnesCount(mask) != k {
					continue
				}
				var pos []int
				for i := range n {
					if mask&(1<<i) != 0 {
						pos = append(pos, i)
					}
				}
				if sc := tv.scorePositions(pos); want.pos == nil || sc.betterThan(want) {
					want = sc
				}
			}
			got := tv.exactDomain(all, k, tv.greedyDomain(all, k))
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("round %d k=%d: got %+v, want %+v", round, k, got, want)
			}
		}
	}
}

// Uniform fabrics give branch and bound nothing to prune on; enumerating
// interchangeable cards once is what keeps them cheap: with two kinds of card
// a group is only how many of each it takes.
func TestUniformFabricHasFewDistinctGroups(t *testing.T) {
	topo, gpus := uniformTopo(16, topoparse.Link{Raw: "HCCS", Class: topoparse.LinkNVLink})
	tv := buildTopoView(gpus, topo)
	dom := make([]int, 16)
	for i := range dom {
		dom[i] = i
	}
	classes := 0
	for _, before := range tv.twinPredecessors(dom) {
		if before < 0 {
			classes++
		}
	}
	if classes != 2 {
		t.Fatalf("a uniform two-NUMA host has %d kinds of card, want 2", classes)
	}
}

func BenchmarkSelectGroup16CardUniform(b *testing.B) {
	topo, gpus := uniformTopo(16, topoparse.Link{Raw: "HCCS", Class: topoparse.LinkNVLink})
	b.ReportAllocs()
	for b.Loop() {
		selectGroup(gpus, 8, topo)
	}
}

// Eight PIX pairs under two CPUs: many distinct groups, few of them pruned.
func BenchmarkSelectGroup16CardPIXPairs(b *testing.B) {
	topo, gpus := uniformTopo(16, topoparse.Link{})
	for i := range 16 {
		for j := range 16 {
			if i != j {
				topo.Matrix[i][j] = topoparse.Link{Raw: "NODE", Class: topoparse.LinkNODE}
				if i/2 == j/2 {
					topo.Matrix[i][j] = topoparse.Link{Raw: "PIX", Class: topoparse.LinkPIX}
				}
			}
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		selectGroup(gpus, 8, topo)
	}
}

// All cards of this host sit under one CPU, and ppu-smi prints SYS between
// the two that have no direct link.
func TestSelectGroupOneCPUHostIsSameCPU(t *testing.T) {
	topo := makeMatrixTopo(4, []int{2, 2, 3, 3}, func(i, j int) topoparse.Link {
		if i+j == 3 && i*j == 0 {
			return topoparse.Link{Raw: "SYS", Class: topoparse.LinkSYS}
		}
		return topoparse.Link{Raw: "ICN1", Class: topoparse.LinkNVLink, NVLinkBonds: 1}
	})
	gpus := make([]GPU, 4)
	for i := range gpus {
		topo.GPUs[i].CPUAffinity = "48-95,144-191"
		gpus[i] = gpu(i, 96, true, 2+i/2)
	}
	if _, conn, score := selectGroup(gpus, 4, topo); conn != "same_cpu" || score != 20 {
		t.Fatalf("conn=%s score=%d, want same_cpu/20", conn, score)
	}
}
