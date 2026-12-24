package topoparse

import (
	"sort"
	"strings"
)

// Tier is how a link between two cards performs for traffic between them,
// coarser than LinkClass and named for what a person can do about it.
type Tier string

const (
	// TierFast is a dedicated accelerator interconnect (NVLink, HCCS, xGMI…).
	TierFast Tier = "fast"
	// TierSwitch is PCIe through one or more switches, never the host
	// bridge (PIX, PXB): the cards reach each other without the CPU.
	TierSwitch Tier = "switch"
	// TierHost is PCIe through a host bridge of the same CPU (PHB, NODE).
	TierHost Tier = "host"
	// TierCrossCPU is PCIe plus the link between CPU sockets or NUMA nodes
	// (SYS): the slowest way two cards of one host can talk.
	TierCrossCPU Tier = "cross_cpu"
	// TierSelf is a card's own cell on the matrix diagonal.
	TierSelf Tier = "self"
	// TierUnknown is a link the probe did not describe.
	TierUnknown Tier = "unknown"
)

// TierOf is a link class's tier.
func TierOf(class LinkClass) Tier {
	switch class {
	case LinkSelf:
		return TierSelf
	case LinkNVLink:
		return TierFast
	case LinkPIX, LinkPXB:
		return TierSwitch
	case LinkNODE, LinkPHB:
		return TierHost
	case LinkSYS:
		return TierCrossCPU
	}
	return TierUnknown
}

// NUMAGroup is the cards of one NUMA node.
type NUMAGroup struct {
	NUMA int
	GPUs []int
}

// Spread is how a set of cards sits on the host: the NUMA nodes they are
// attached to and the pairs among them whose link crosses CPUs.
type Spread struct {
	// NUMA lists the NUMA nodes the cards are attached to, in order, with
	// the cards of each; cards whose node is unknown are left out.
	NUMA []NUMAGroup
	// CrossCPUPairs are the pairs (lower index first, in order) whose link
	// crosses CPUs (Topology.TierOfLink).
	CrossCPUPairs [][2]int
}

// CrossesCPU reports whether some pair of the cards talks across CPUs.
func (s Spread) CrossesCPU() bool { return len(s.CrossCPUPairs) > 0 }

// SpreadOf is how the given cards sit on the host; nil cards means every card
// the topology lists. Cards the topology does not know are ignored.
func (t *Topology) SpreadOf(cards []int) Spread {
	var s Spread
	if t == nil {
		return s
	}
	known := map[int]GPU{}
	for _, g := range t.GPUs {
		known[g.Index] = g
	}
	if cards == nil {
		for _, g := range t.GPUs {
			cards = append(cards, g.Index)
		}
	}
	chosen := make([]int, 0, len(cards))
	seen := map[int]bool{}
	for _, c := range cards {
		if _, ok := known[c]; ok && !seen[c] {
			seen[c] = true
			chosen = append(chosen, c)
		}
	}
	sort.Ints(chosen)
	byNUMA := map[int][]int{}
	for _, c := range chosen {
		if numa := known[c].NUMANode; numa >= 0 {
			byNUMA[numa] = append(byNUMA[numa], c)
		}
	}
	for numa, gpus := range byNUMA {
		s.NUMA = append(s.NUMA, NUMAGroup{NUMA: numa, GPUs: gpus})
	}
	sort.Slice(s.NUMA, func(i, j int) bool { return s.NUMA[i].NUMA < s.NUMA[j].NUMA })
	cpus := t.CPUGroups()
	for i, a := range chosen {
		for _, b := range chosen[i+1:] {
			if cpus.TierOfLink(a, b, t.LinkBetween(a, b).Class) == TierCrossCPU {
				s.CrossCPUPairs = append(s.CrossCPUPairs, [2]int{a, b})
			}
		}
	}
	return s
}

// CPUGroups says which cards share a CPU: card index to a group number, by
// the CPU affinity the vendor tool printed. It is nil when the affinities say
// nothing: none is printed, or every card has the same one and it may be all
// the CPUs of the host, which a tool prints when it knows no card's place.
type CPUGroups map[int]int

// CPUGroups groups the topology's cards by CPU affinity.
func (t *Topology) CPUGroups() CPUGroups {
	if t == nil {
		return nil
	}
	groups := CPUGroups{}
	byAffinity := map[string]int{}
	for _, g := range t.GPUs {
		if g.CPUAffinity == "" || g.CPUAffinity == "N/A" {
			continue
		}
		id, ok := byAffinity[g.CPUAffinity]
		if !ok {
			id = len(byAffinity)
			byAffinity[g.CPUAffinity] = id
		}
		groups[g.Index] = id
	}
	if len(byAffinity) == 0 {
		return nil
	}
	if len(byAffinity) == 1 {
		for affinity := range byAffinity {
			if mayBeEveryCPU(affinity) {
				return nil
			}
		}
	}
	return groups
}

// mayBeEveryCPU is whether an affinity could be all CPUs of the host: one run
// from CPU 0. "48-95" and "0-47,96-143" leave CPUs out, so they name a place.
func mayBeEveryCPU(affinity string) bool {
	return !strings.Contains(affinity, ",") && (affinity == "0" || strings.HasPrefix(affinity, "0-"))
}

// TierOfLink is the tier of the link between cards a and b. A tool may print
// SYS for every pair without a direct fast link, even under one CPU (ppu-smi
// on a PPU-ZW810E host); cards known to share a CPU do not cross CPUs, so
// such a link is TierHost.
func (c CPUGroups) TierOfLink(a, b int, class LinkClass) Tier {
	tier := TierOf(class)
	if tier != TierCrossCPU {
		return tier
	}
	ga, aok := c[a]
	gb, bok := c[b]
	if aok && bok && ga == gb {
		return TierHost
	}
	return tier
}

// LinkBetween is the link between cards a and b as the matrix states it, in
// either direction; the zero Link when neither direction is known.
func (t *Topology) LinkBetween(a, b int) Link {
	if t == nil {
		return Link{}
	}
	if a >= 0 && a < len(t.Matrix) && b >= 0 && b < len(t.Matrix[a]) && t.Matrix[a][b].Raw != "" {
		return t.Matrix[a][b]
	}
	if b >= 0 && b < len(t.Matrix) && a >= 0 && a < len(t.Matrix[b]) {
		return t.Matrix[b][a]
	}
	return Link{}
}
