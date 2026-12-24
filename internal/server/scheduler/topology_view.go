package scheduler

import (
	"math/bits"
	"slices"
	"sort"

	"gpuworks.ai/gpuworks/pkg/topoparse"
)

const (
	// exactEnumBitLimit caps bitmask exact search to 16 cards (max C(16,8)=12870).
	// Interchangeable cards are enumerated once (twinPredecessors), so the regular
	// fabrics real hosts have need far fewer groups than that. Nodes with more
	// eligible cards fall back to multi-start greedy.
	exactEnumBitLimit = 16
	maxExactComb      = 13000
)

type topoView struct {
	cards         []GPU
	n             int
	numaOf        []int
	cpuGroupOf    []int // topoparse.CPUGroups, -1 when unknown
	linkRank      [][]int
	linkBonds     [][]int
	crossAdj      [][]bool
	fastAdj       [][]bool
	noSYSCompSize []int
	fastCompSize  []int
	numaSize      []int
	hasCPUGroup   bool
}

type groupScore struct {
	crossCPUPairs int
	allFast       bool
	fastConnected bool
	minRank       int // linkRank of the weakest pair; 0 when a link is unknown
	fastEdges     int
	cpuGroups     int // lower is better; 0 when no card's CPU is known
	numaCount     int // lower is better
	sumFastBonds  int
	sumLinkRank   int
	fitNoSYS      int // lower is better (best-fit, preserves intact larger domains)
	fitFast       int
	fitNUMA       int
	pos           []int // ascending positions in topoView.cards, deterministic final tie-breaker
}

// linkRank orders link classes for placement, higher is better: PHB stays
// within one PCIe host bridge while NODE also crosses between two, so PHB
// ranks above NODE whatever topoparse numbers them. 0 is an unknown link.
func linkRank(class topoparse.LinkClass) int {
	switch class {
	case topoparse.LinkSYS:
		return 1
	case topoparse.LinkNODE:
		return 2
	case topoparse.LinkPHB:
		return 3
	case topoparse.LinkPXB:
		return 4
	case topoparse.LinkPIX:
		return 5
	case topoparse.LinkNVLink:
		return 6
	}
	return 0
}

func buildTopoView(eligible []GPU, topo *topoparse.Topology) *topoView {
	cards := make([]GPU, len(eligible))
	copy(cards, eligible)
	sort.Slice(cards, func(i, j int) bool { return cards[i].Index < cards[j].Index })
	n := len(cards)

	topoGPUByIdx := make(map[int]topoparse.GPU)
	if topo != nil {
		for _, g := range topo.GPUs {
			topoGPUByIdx[g.Index] = g
		}
	}

	numaOf := make([]int, n)
	cpuGroupOf := make([]int, n)
	cpus := topo.CPUGroups()
	hasCPUGroup := false
	for i, g := range cards {
		numa := g.NUMANode
		if numa < 0 {
			if tg, ok := topoGPUByIdx[g.Index]; ok && tg.NUMANode >= 0 {
				numa = tg.NUMANode
			}
		}
		numaOf[i] = numa

		cpuGroupOf[i] = -1
		if id, ok := cpus[g.Index]; ok {
			cpuGroupOf[i] = id
			hasCPUGroup = true
		}
	}

	posByIdx := make(map[int]int, n)
	for i, g := range cards {
		posByIdx[g.Index] = i
	}

	cliquePair := make([][]bool, n)
	ranks := make([][]int, n)
	linkBonds := make([][]int, n)
	crossAdj := make([][]bool, n)
	fastAdj := make([][]bool, n)
	for i := range n {
		cliquePair[i] = make([]bool, n)
		ranks[i] = make([]int, n)
		linkBonds[i] = make([]int, n)
		crossAdj[i] = make([]bool, n)
		fastAdj[i] = make([]bool, n)
	}

	for _, clique := range fastCliques(topo) {
		var inPos []int
		for _, idx := range clique {
			if p, ok := posByIdx[idx]; ok {
				inPos = append(inPos, p)
			}
		}
		for a := 0; a < len(inPos); a++ {
			for b := a + 1; b < len(inPos); b++ {
				u, v := inPos[a], inPos[b]
				cliquePair[u][v] = true
				cliquePair[v][u] = true
			}
		}
	}

	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			lk := lookupLink(topo, cards[i].Index, cards[j].Index)
			if lk.Class == topoparse.LinkUnknown && cliquePair[i][j] {
				lk.Class = topoparse.LinkNVLink
			}
			if lk.Class == topoparse.LinkUnknown && numaOf[i] >= 0 && numaOf[j] >= 0 {
				if numaOf[i] == numaOf[j] {
					lk.Class = topoparse.LinkNODE
				} else {
					lk.Class = topoparse.LinkSYS
				}
			}
			tier := cpus.TierOfLink(cards[i].Index, cards[j].Index, lk.Class)
			if lk.Class == topoparse.LinkSYS && tier == topoparse.TierHost {
				lk.Class = topoparse.LinkNODE
			}
			ranks[i][j] = linkRank(lk.Class)
			ranks[j][i] = ranks[i][j]
			linkBonds[i][j] = lk.NVLinkBonds
			linkBonds[j][i] = lk.NVLinkBonds
			if tier == topoparse.TierCrossCPU {
				crossAdj[i][j] = true
				crossAdj[j][i] = true
			}
			if lk.Class == topoparse.LinkNVLink {
				fastAdj[i][j] = true
				fastAdj[j][i] = true
			}
		}
	}

	tv := &topoView{
		cards:       cards,
		n:           n,
		numaOf:      numaOf,
		cpuGroupOf:  cpuGroupOf,
		linkRank:    ranks,
		linkBonds:   linkBonds,
		crossAdj:    crossAdj,
		fastAdj:     fastAdj,
		hasCPUGroup: hasCPUGroup,
	}
	tv.noSYSCompSize = componentSizes(n, func(i, j int) bool { return !crossAdj[i][j] })
	tv.fastCompSize = componentSizes(n, func(i, j int) bool { return fastAdj[i][j] })
	tv.numaSize = make([]int, n)
	numaCounts := make(map[int]int)
	for _, numa := range numaOf {
		if numa >= 0 {
			numaCounts[numa]++
		}
	}
	for i, numa := range numaOf {
		if numa >= 0 {
			tv.numaSize[i] = numaCounts[numa]
		} else {
			tv.numaSize[i] = n
		}
	}
	return tv
}

func lookupLink(topo *topoparse.Topology, a, b int) topoparse.Link {
	if topo == nil {
		return topoparse.Link{}
	}
	lk := topo.LinkBetween(a, b)
	if lk.Class != topoparse.LinkUnknown {
		return lk
	}
	if a >= 0 && a < len(topo.Matrix) && b >= 0 && b < len(topo.Matrix[a]) && topo.Matrix[a][b].Class != topoparse.LinkUnknown {
		return topo.Matrix[a][b]
	}
	if b >= 0 && b < len(topo.Matrix) && a >= 0 && a < len(topo.Matrix[b]) && topo.Matrix[b][a].Class != topoparse.LinkUnknown {
		return topo.Matrix[b][a]
	}
	return lk
}

func componentSizes(n int, connected func(i, j int) bool) []int {
	sizes := make([]int, n)
	visited := make([]bool, n)
	queue := make([]int, 0, n)
	for start := 0; start < n; start++ {
		if visited[start] {
			continue
		}
		visited[start] = true
		queue = append(queue[:0], start)
		for head := 0; head < len(queue); head++ {
			u := queue[head]
			for v := 0; v < n; v++ {
				if !visited[v] && v != u && connected(u, v) {
					visited[v] = true
					queue = append(queue, v)
				}
			}
		}
		sz := len(queue)
		for _, u := range queue {
			sizes[u] = sz
		}
	}
	return sizes
}

// pickSingleGPU puts a request that shares its card on one already shared, so
// empty cards stay free for whole-card work, then uses best-fit packing to
// avoid fracturing intact multi-GPU fast-interconnect or NUMA domains when
// smaller partial domains exist.
func pickSingleGPU(tv *topoView) int {
	best := 0
	for i := 1; i < tv.n; i++ {
		if a, b := partlyClaimed(tv.cards[i]), partlyClaimed(tv.cards[best]); a != b {
			if a {
				best = i
			}
			continue
		}
		if tv.noSYSCompSize[i] != tv.noSYSCompSize[best] {
			if tv.noSYSCompSize[i] < tv.noSYSCompSize[best] {
				best = i
			}
			continue
		}
		if tv.fastCompSize[i] != tv.fastCompSize[best] {
			if tv.fastCompSize[i] < tv.fastCompSize[best] {
				best = i
			}
			continue
		}
		if tv.numaSize[i] != tv.numaSize[best] {
			if tv.numaSize[i] < tv.numaSize[best] {
				best = i
			}
			continue
		}
	}
	return best
}

// partlyClaimed is whether the card carries platform work and has memory left.
// Only a request that shares its card is ever offered one.
func partlyClaimed(g GPU) bool { return g.AllocatedBytes > 0 && g.unclaimed() > 0 }

// scorePositions scores the cards at pos, which is ascending. The score keeps
// pos itself: a caller that reuses the slice clones it.
func (tv *topoView) scorePositions(pos []int) groupScore {
	k := len(pos)
	crossPairs, fastEdges, sumFastBonds, sumLinkRank := 0, 0, 0, 0
	minRank := linkRank(topoparse.LinkNVLink)
	for i := 0; i < k; i++ {
		u := pos[i]
		for j := i + 1; j < k; j++ {
			v := pos[j]
			if tv.crossAdj[u][v] {
				crossPairs++
			}
			if tv.fastAdj[u][v] {
				fastEdges++
				sumFastBonds += tv.linkBonds[u][v]
			}
			rank := tv.linkRank[u][v]
			sumLinkRank += rank
			minRank = min(minRank, rank)
		}
	}
	if k < 2 {
		minRank = 0
	}
	totalPairs := k * (k - 1) / 2
	allFast := k >= 2 && fastEdges == totalPairs
	fastConn := allFast || (k >= 2 && fastEdges >= k-1 && tv.isFastConnected(pos))

	cpuGroups := 0
	if tv.hasCPUGroup {
		cpuGroups = countDistinctNonNeg(pos, tv.cpuGroupOf)
	}
	knownNUMA, unknownNUMA := countDistinctAndUnknown(pos, tv.numaOf)
	numaCount := 0
	if knownNUMA > 0 {
		numaCount = knownNUMA + unknownNUMA
	}

	fitNoSYS, fitFast, fitNUMA := 0, 0, 0
	for _, p := range pos {
		fitNoSYS = max(fitNoSYS, tv.noSYSCompSize[p])
		fitFast = max(fitFast, tv.fastCompSize[p])
		fitNUMA = max(fitNUMA, tv.numaSize[p])
	}

	return groupScore{
		crossCPUPairs: crossPairs,
		allFast:       allFast,
		fastConnected: fastConn,
		minRank:       minRank,
		fastEdges:     fastEdges,
		cpuGroups:     cpuGroups,
		numaCount:     numaCount,
		sumFastBonds:  sumFastBonds,
		sumLinkRank:   sumLinkRank,
		fitNoSYS:      fitNoSYS,
		fitFast:       fitFast,
		fitNUMA:       fitNUMA,
		pos:           pos,
	}
}

func countDistinctNonNeg(pos []int, vals []int) int {
	known, _ := countDistinctAndUnknown(pos, vals)
	return known
}

func countDistinctAndUnknown(pos []int, vals []int) (known int, unknown int) {
	var seen [32]int
	for _, p := range pos {
		v := vals[p]
		if v < 0 {
			unknown++
			continue
		}
		found := false
		for i := 0; i < known && i < len(seen); i++ {
			if seen[i] == v {
				found = true
				break
			}
		}
		if !found {
			if known < len(seen) {
				seen[known] = v
			}
			known++
		}
	}
	return known, unknown
}

func (tv *topoView) isFastConnected(pos []int) bool {
	k := len(pos)
	if k <= 1 {
		return true
	}
	if k <= 32 {
		visited, queue, count := uint32(1), uint32(1), 1
		for queue != 0 {
			i := bits.TrailingZeros32(queue)
			queue &^= 1 << i
			u := pos[i]
			for j := 0; j < k; j++ {
				if (visited&(1<<j)) == 0 && tv.fastAdj[u][pos[j]] {
					visited |= 1 << j
					queue |= 1 << j
					count++
				}
			}
		}
		return count == k
	}
	visited := make([]bool, k)
	visited[0] = true
	q := []int{0}
	for head := 0; head < len(q); head++ {
		u := pos[q[head]]
		for j := 0; j < k; j++ {
			if !visited[j] && tv.fastAdj[u][pos[j]] {
				visited[j] = true
				q = append(q, j)
			}
		}
	}
	return len(q) == k
}

func (a groupScore) betterThan(b groupScore) bool {
	if a.crossCPUPairs != b.crossCPUPairs {
		return a.crossCPUPairs < b.crossCPUPairs
	}
	if a.allFast != b.allFast {
		return a.allFast
	}
	if a.fastConnected != b.fastConnected {
		return a.fastConnected
	}
	if a.minRank != b.minRank {
		return a.minRank > b.minRank
	}
	if a.fastEdges != b.fastEdges {
		return a.fastEdges > b.fastEdges
	}
	if a.cpuGroups != b.cpuGroups {
		return a.cpuGroups < b.cpuGroups
	}
	if a.numaCount != b.numaCount {
		return a.numaCount < b.numaCount
	}
	if a.sumFastBonds != b.sumFastBonds {
		return a.sumFastBonds > b.sumFastBonds
	}
	if a.sumLinkRank != b.sumLinkRank {
		return a.sumLinkRank > b.sumLinkRank
	}
	if a.fitNoSYS != b.fitNoSYS {
		return a.fitNoSYS < b.fitNoSYS
	}
	if a.fitFast != b.fitFast {
		return a.fitFast < b.fitFast
	}
	if a.fitNUMA != b.fitNUMA {
		return a.fitNUMA < b.fitNUMA
	}
	return slices.Compare(a.pos, b.pos) < 0
}

func (tv *topoView) classify(sc groupScore) (string, int) {
	if len(sc.pos) <= 1 {
		return "single", 0
	}
	if sc.allFast {
		return "nvlink", 30
	}
	if sc.crossCPUPairs == 0 {
		if sc.numaCount == 1 {
			return "numa", 10
		}
		if sc.fastConnected {
			return "same_cpu", 20
		}
		// A pair with no known link may well cross CPUs, so the group is
		// called same-CPU only when every link is known.
		if sc.minRank > 0 {
			return "same_cpu", 5
		}
	}
	return "cross", -10
}
