package placement

import (
	"slices"
	"strconv"
	"strings"
)

// ShapeKey encodes the unit's rank nodes and chosen cards for PD. Card
// order within a rank does not change its shape.
func (u Unit) ShapeKey() string {
	return u.shapeKey(false, nil)
}

// ReplicaShapeKey encodes an ordinary replica's rank nodes and pinned cards.
// A rank without its own pins inherits the deployment's top-level pins.
func (u Unit) ReplicaShapeKey(inherited []int) string {
	return u.shapeKey(true, inherited)
}

func (u Unit) shapeKey(ordinaryReplica bool, inherited []int) string {
	var b strings.Builder
	for i, rank := range u.Ranks() {
		if i > 0 {
			b.WriteByte(';')
		}
		b.WriteString(rank.NodeUUID)
		b.WriteByte('/')
		pins := rank.GPUIndexes
		if ordinaryReplica {
			pins, _ = rank.ReplicaPins()
			if len(pins) == 0 {
				pins = inherited
			}
		}
		gpus := slices.Clone(pins)
		slices.Sort(gpus)
		for j, gpu := range gpus {
			if j > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.Itoa(gpu))
		}
	}
	return b.String()
}
