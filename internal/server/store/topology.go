package store

import (
	"encoding/json"
	"sort"

	"gpuworks.ai/gpuworks/internal/proto"
)

// TopologyParserFunc parses raw vendor topology CLI output and optional
// reported card NUMA info into the persisted topology JSON document (empty on
// failure).
type TopologyParserFunc func(raw string, reported []proto.GPUInfo) string

// SetTopologyParser registers the domain parser that turns raw accelerator
// topology output into persisted topology JSON during node status updates.
func (s *Store) SetTopologyParser(fn TopologyParserFunc) {
	if s == nil {
		return
	}
	if fn == nil {
		s.topologyParser.Store(nil)
		return
	}
	s.topologyParser.Store(&fn)
}

func (s *Store) parseTopoJSON(raw string, reported []proto.GPUInfo) string {
	if s == nil {
		return ""
	}
	fn := s.topologyParser.Load()
	if fn == nil || *fn == nil {
		return ""
	}
	return (*fn)(raw, reported)
}

type storedTopoGPU struct {
	Index       int
	CPUAffinity string
	NUMANode    int
}

type storedTopo struct {
	GPUs          []storedTopoGPU
	Matrix        []json.RawMessage
	FastCliques   [][]int
	NVLinkCliques [][]int
	NUMAGroups    map[int][]int
}

// numaOnlyTopoJSON is the topology the reported cards' NUMA nodes alone give,
// for a node whose topology output does not parse (AMD reports only a PCI
// and NUMA table, older hy-smi has no --showtopo): the cards and their NUMA
// groups, with no matrix. Empty when no card's NUMA node is known.
func numaOnlyTopoJSON(reported []proto.GPUInfo) string {
	topo := storedTopo{NUMAGroups: map[int][]int{}}
	known := false
	for _, g := range reported {
		if g.Index < 0 { // not a card the vendor tool lists
			continue
		}
		topo.GPUs = append(topo.GPUs, storedTopoGPU{Index: g.Index, NUMANode: g.NUMANode})
		if g.NUMANode >= 0 {
			known = true
			topo.NUMAGroups[g.NUMANode] = append(topo.NUMAGroups[g.NUMANode], g.Index)
		}
	}
	if !known {
		return ""
	}
	sort.Slice(topo.GPUs, func(i, j int) bool { return topo.GPUs[i].Index < topo.GPUs[j].Index })
	for k := range topo.NUMAGroups {
		sort.Ints(topo.NUMAGroups[k])
	}
	b, err := json.Marshal(topo)
	if err != nil {
		return ""
	}
	return string(b)
}

// topoJSONHasMatrix reports whether a stored topology carries a link matrix,
// which a NUMA-only fallback must not replace.
func topoJSONHasMatrix(stored string) bool {
	if stored == "" {
		return false
	}
	var t struct {
		Matrix []json.RawMessage
	}
	return json.Unmarshal([]byte(stored), &t) == nil && len(t.Matrix) > 0
}

// NodeTopologyJSON returns the stored topology JSON for a node, or "" if none
// is stored. Callers parse it with topoparse.ParseJSON.
func (s *Store) NodeTopologyJSON(nodeID uint) string {
	var n Node
	if err := s.db.Select("topo_json").First(&n, nodeID).Error; err != nil {
		return ""
	}
	return n.TopoJSON
}
