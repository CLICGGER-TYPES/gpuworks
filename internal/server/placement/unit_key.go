package placement

import (
	"slices"
	"strconv"
	"strings"
)

// ShapeKey is the unit's shape as one comparable string: each rank's node
// and its GPUs, in rank order, the GPUs sorted as the controller places
// them, so two units that differ only in the order their GPUs are listed
// have the same key. A unit moved to another node or other GPUs has another.
func (u Unit) ShapeKey() string {
	var b strings.Builder
	for i, rank := range u.Ranks() {
		if i > 0 {
			b.WriteByte(';')
		}
		b.WriteString(rank.NodeUUID)
		b.WriteByte('/')
		gpus := slices.Clone(rank.GPUIndexes)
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
