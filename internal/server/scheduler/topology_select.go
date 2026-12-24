package scheduler

import (
	"math/bits"
	"slices"
	"sort"

	"gpuworks.ai/gpuworks/pkg/topoparse"
)

// selectGroupByTopology picks the best-connected subset of tp GPUs from
// eligible using the node's pairwise topology matrix (with fallbacks for
// clique-only and NUMA-only topologies).
func selectGroupByTopology(eligible []GPU, tp int, topo *topoparse.Topology) ([]int, string, int) {
	if len(eligible) == 0 || tp <= 0 {
		return nil, "single", 0
	}
	tv := buildTopoView(eligible, topo)
	if tp == 1 {
		best := pickSingleGPU(tv)
		return []int{tv.cards[best].Index}, "single", 0
	}
	if tp >= tv.n {
		pos := make([]int, tv.n)
		for i := range pos {
			pos[i] = i
		}
		sc := tv.scorePositions(pos)
		conn, score := tv.classify(sc)
		return tv.indexes(sc.pos), conn, score
	}

	domains := tv.searchDomains(tp)
	var bestScore groupScore
	hasBest := false

	for _, dom := range domains {
		cand := tv.searchDomain(dom, tp)
		if !hasBest || cand.betterThan(bestScore) {
			bestScore = cand
			hasBest = true
		}
	}
	conn, score := tv.classify(bestScore)
	return tv.indexes(bestScore.pos), conn, score
}

// indexes are the GPU indexes of the cards at pos, ascending as pos is.
func (tv *topoView) indexes(pos []int) []int {
	out := make([]int, len(pos))
	for i, p := range pos {
		out[i] = tv.cards[p].Index
	}
	return out
}

// searchDomains splits the search into non-cross-CPU connected components when
// at least one component has enough GPUs for k. Otherwise searches all cards.
func (tv *topoView) searchDomains(k int) [][]int {
	visited := make([]bool, tv.n)
	var qualifying [][]int
	for start := 0; start < tv.n; start++ {
		if visited[start] {
			continue
		}
		visited[start] = true
		comp := []int{start}
		for head := 0; head < len(comp); head++ {
			u := comp[head]
			for v := 0; v < tv.n; v++ {
				if !visited[v] && v != u && !tv.crossAdj[u][v] {
					visited[v] = true
					comp = append(comp, v)
				}
			}
		}
		sort.Ints(comp)
		if len(comp) >= k {
			qualifying = append(qualifying, comp)
		}
	}
	if len(qualifying) > 0 {
		return qualifying
	}
	all := make([]int, tv.n)
	for i := range all {
		all[i] = i
	}
	return [][]int{all}
}

func (tv *topoView) searchDomain(dom []int, k int) groupScore {
	if len(dom) == k {
		return tv.scorePositions(dom)
	}
	// Seed with multi-start greedy so branch-and-bound has a tight cross-CPU
	// upper bound immediately, and large domains (>16 cards) still get optimal
	// or near-optimal groups in O(M^2 * k).
	best := tv.greedyDomain(dom, k)
	if len(dom) <= exactEnumBitLimit && combCount(len(dom), k) <= maxExactComb {
		best = tv.exactDomain(dom, k, best)
	}
	return best
}

// exactDomain finds the best group of k cards in dom by branch and bound. Of
// groups that differ only in which interchangeable cards they take, it visits
// the one with the lowest positions, which is the one betterThan prefers.
func (tv *topoView) exactDomain(dom []int, k int, seed groupScore) groupScore {
	m := len(dom)
	best := seed
	chosen := make([]int, k)

	localCross := make([]uint16, m)
	localFast := make([]uint16, m)
	for a := 0; a < m; a++ {
		for b := 0; b < m; b++ {
			if tv.crossAdj[dom[a]][dom[b]] {
				localCross[a] |= 1 << b
			}
			if tv.fastAdj[dom[a]][dom[b]] {
				localFast[a] |= 1 << b
			}
		}
	}
	twinBefore := tv.twinPredecessors(dom)

	var dfs func(start, depth int, mask uint16, curCross int, allFast bool)
	dfs = func(start, depth int, mask uint16, curCross int, allFast bool) {
		if depth == k {
			sc := tv.scorePositions(chosen)
			if sc.betterThan(best) {
				sc.pos = slices.Clone(chosen)
				best = sc
			}
			return
		}
		limit := m - (k - depth)
		for i := start; i <= limit; i++ {
			if t := twinBefore[i]; t >= 0 && mask&(1<<t) == 0 {
				continue
			}
			nextCross := curCross + bits.OnesCount16(mask&localCross[i])
			nextFast := allFast && mask&^localFast[i] == 0
			if nextCross > best.crossCPUPairs || (nextCross == best.crossCPUPairs && best.allFast && !nextFast) {
				continue
			}
			chosen[depth] = dom[i]
			dfs(i+1, depth+1, mask|(1<<i), nextCross, nextFast)
		}
	}
	dfs(0, 0, 0, 0, true)
	return best
}

// twinPredecessors gives, for each card of dom, the nearest earlier card of dom
// it is interchangeable with, or -1. Both are given as offsets into dom.
func (tv *topoView) twinPredecessors(dom []int) []int {
	before := make([]int, len(dom))
	for i := range dom {
		before[i] = -1
		for j := i - 1; j >= 0; j-- {
			if tv.interchangeable(dom[i], dom[j]) {
				before[i] = j
				break
			}
		}
	}
	return before
}

// interchangeable is whether swapping cards u and v changes no group's score:
// they sit in the same place and have the same link to every other card.
func (tv *topoView) interchangeable(u, v int) bool {
	if tv.numaOf[u] != tv.numaOf[v] || tv.cpuGroupOf[u] != tv.cpuGroupOf[v] {
		return false
	}
	for w := 0; w < tv.n; w++ {
		if w == u || w == v {
			continue
		}
		if tv.linkRank[u][w] != tv.linkRank[v][w] || tv.linkBonds[u][w] != tv.linkBonds[v][w] || tv.crossAdj[u][w] != tv.crossAdj[v][w] {
			return false
		}
	}
	return true
}

func (tv *topoView) greedyDomain(dom []int, k int) groupScore {
	inDom := make([]bool, tv.n)
	for _, p := range dom {
		inDom[p] = true
	}

	var seeds [][]int
	for _, p := range dom {
		seeds = append(seeds, []int{p})
	}
	seeds = append(seeds, bucketSeeds(dom, tv.numaOf)...)
	if tv.hasCPUGroup {
		seeds = append(seeds, bucketSeeds(dom, tv.cpuGroupOf)...)
	}

	var best groupScore
	hasBest := false
	for _, seed := range seeds {
		candPos := tv.growOrTrim(dom, inDom, seed, k)
		sc := tv.scorePositions(candPos)
		if !hasBest || sc.betterThan(best) {
			best = sc
			hasBest = true
		}
	}
	return best
}

func bucketSeeds(dom []int, keyOf []int) [][]int {
	buckets := make(map[int][]int)
	var keys []int
	for _, p := range dom {
		if key := keyOf[p]; key >= 0 {
			if _, ok := buckets[key]; !ok {
				keys = append(keys, key)
			}
			buckets[key] = append(buckets[key], p)
		}
	}
	sort.Ints(keys)
	var seeds [][]int
	for _, k := range keys {
		if len(buckets[k]) >= 2 {
			seeds = append(seeds, buckets[k])
		}
	}
	return seeds
}

func (tv *topoView) growOrTrim(dom []int, inDom []bool, seed []int, k int) []int {
	selected := make([]bool, tv.n)
	cur := make([]int, 0, max(len(seed), k))
	for _, p := range seed {
		if inDom[p] && !selected[p] {
			selected[p] = true
			cur = append(cur, p)
		}
	}

	for len(cur) > k {
		dropIdx := 0
		for i := 1; i < len(cur); i++ {
			if tv.memberWeakness(cur, i) > tv.memberWeakness(cur, dropIdx) {
				dropIdx = i
			}
		}
		selected[cur[dropIdx]] = false
		cur = append(cur[:dropIdx], cur[dropIdx+1:]...)
	}

	for len(cur) < k {
		bestCand := -1
		var bestDelta addDelta
		for _, p := range dom {
			if selected[p] {
				continue
			}
			d := tv.evalAdd(cur, p)
			if bestCand < 0 || d.betterThan(bestDelta) {
				bestCand = p
				bestDelta = d
			}
		}
		selected[bestCand] = true
		cur = append(cur, bestCand)
	}
	sort.Ints(cur)
	return cur
}

type addDelta struct {
	addCross   int
	addFast    int
	sameCPU    bool
	sameNUMA   bool
	addBonds   int
	addRankSum int
	pos        int
}

func (a addDelta) betterThan(b addDelta) bool {
	if a.addCross != b.addCross {
		return a.addCross < b.addCross
	}
	if a.addFast != b.addFast {
		return a.addFast > b.addFast
	}
	if a.sameCPU != b.sameCPU {
		return a.sameCPU
	}
	if a.sameNUMA != b.sameNUMA {
		return a.sameNUMA
	}
	if a.addBonds != b.addBonds {
		return a.addBonds > b.addBonds
	}
	if a.addRankSum != b.addRankSum {
		return a.addRankSum > b.addRankSum
	}
	return a.pos < b.pos
}

func (tv *topoView) evalAdd(cur []int, p int) addDelta {
	d := addDelta{pos: p}
	pCPU := tv.cpuGroupOf[p]
	pNUMA := tv.numaOf[p]
	for _, u := range cur {
		if tv.crossAdj[u][p] {
			d.addCross++
		}
		if tv.fastAdj[u][p] {
			d.addFast++
			d.addBonds += tv.linkBonds[u][p]
		}
		d.addRankSum += tv.linkRank[u][p]
		if pCPU >= 0 && tv.cpuGroupOf[u] == pCPU {
			d.sameCPU = true
		}
		if pNUMA >= 0 && tv.numaOf[u] == pNUMA {
			d.sameNUMA = true
		}
	}
	return d
}

func (tv *topoView) memberWeakness(cur []int, idx int) int {
	p := cur[idx]
	score := 0
	for j, u := range cur {
		if j == idx {
			continue
		}
		if tv.crossAdj[p][u] {
			score += 1000
		}
		if tv.fastAdj[p][u] {
			score -= 100 + tv.linkBonds[p][u]
		}
		score -= tv.linkRank[p][u]
	}
	return score
}

func combCount(n, k int) int {
	if k < 0 || k > n {
		return 0
	}
	if k > n-k {
		k = n - k
	}
	res := 1
	for i := 1; i <= k; i++ {
		res = res * (n - k + i) / i
		if res > maxExactComb+1 {
			return maxExactComb + 1
		}
	}
	return res
}
