package planning

import (
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// RankMismatch names the first rank of a multi-node replica that differs
// from the rest in vendor or architecture: its index, its node, what it has
// (Got) and what the replica's first known rank has (Want).
type RankMismatch struct {
	Rank      int
	Node      *store.Node
	Got, Want string
}

// ReplicaVendorMismatch is the first rank whose GPU vendor differs from the
// replica's, nil when they agree (ADR 0057, 2026-12-02 revision). Ranks run
// one collective group, and vendors bring different collective libraries,
// so such a replica never starts. The vendor is the one automatic placement
// groups by (nodeVendor); a node whose vendor is unknown differs from
// nothing.
func ReplicaVendorMismatch(nodes []*store.Node) *RankMismatch {
	return firstMismatch(nodes, nodeVendor)
}

// ReplicaArchMismatch is the first rank whose GPU architecture differs from
// the replica's, nil when they agree. The architecture is the key automatic
// placement groups by (nodeArch), read without its vendor; a node with no
// card that takes work has none. Call it on a replica of one vendor: across
// vendors the vendor is the difference that matters.
func ReplicaArchMismatch(nodes []*store.Node) *RankMismatch {
	return firstMismatch(nodes, func(node *store.Node) string {
		if !hasWorkingCard(node) {
			return ""
		}
		_, arch, _ := strings.Cut(nodeArch(node), "/")
		return arch
	})
}

func firstMismatch(nodes []*store.Node, key func(*store.Node) string) *RankMismatch {
	want := ""
	for rank, node := range nodes {
		got := key(node)
		switch {
		case got == "":
		case want == "":
			want = got
		case got != want:
			return &RankMismatch{Rank: rank, Node: node, Got: got, Want: want}
		}
	}
	return nil
}

// nodeVendor is the canonical GPU vendor of a node, the vendor half of
// nodeArch; empty when the node names none the accelerator registry knows.
func nodeVendor(node *store.Node) string {
	return accelerator.NormalizeVendor(node.GPUVendor)
}

func hasWorkingCard(node *store.Node) bool {
	for _, gpu := range node.OwnedGPUs() {
		if node.CardTakesWork(gpu) {
			return true
		}
	}
	return false
}
