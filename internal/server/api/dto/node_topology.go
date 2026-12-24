package dto

import (
	"encoding/json"

	"gpuworks.ai/gpuworks/pkg/topoparse"
)

// ParseNodeTopology reads a node's stored topology (nodes.topo_json, the
// agent's topoparse.Topology) into its wire form; nil when it does not parse.
func ParseNodeTopology(raw string) *NodeTopology {
	var t topoparse.Topology
	if json.Unmarshal([]byte(raw), &t) != nil {
		return nil
	}
	out := &NodeTopology{
		GPUs:          make([]TopologyGPU, 0, len(t.GPUs)),
		Matrix:        make([][]TopologyLink, 0, len(t.Matrix)),
		FastCliques:   t.FastCliques,
		NVLinkCliques: t.NVLinkCliques,
		NUMAGroups:    t.NUMAGroups,
	}
	for _, g := range t.GPUs {
		out.GPUs = append(out.GPUs, TopologyGPU{Index: g.Index, CPUAffinity: g.CPUAffinity, NUMANode: g.NUMANode})
	}
	cpus := t.CPUGroups()
	for i, row := range t.Matrix {
		links := make([]TopologyLink, 0, len(row))
		for j, l := range row {
			links = append(links, TopologyLink{Raw: l.Raw, Class: int(l.Class), NVLinkBonds: l.NVLinkBonds, Tier: string(cpus.TierOfLink(i, j, l.Class))})
		}
		out.Matrix = append(out.Matrix, links)
	}
	out.Spread = topologySpread(t.SpreadOf(nil))
	return out
}

func topologySpread(s topoparse.Spread) TopologySpread {
	out := TopologySpread{NUMA: make([]TopologyNUMAGroup, 0, len(s.NUMA)), CrossCPUPairs: make([][2]int, 0, len(s.CrossCPUPairs))}
	for _, g := range s.NUMA {
		out.NUMA = append(out.NUMA, TopologyNUMAGroup{NUMA: g.NUMA, GPUs: g.GPUs})
	}
	out.CrossCPUPairs = append(out.CrossCPUPairs, s.CrossCPUPairs...)
	return out
}
