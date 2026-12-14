package planning

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/placement"
)

// A PD update adds a unit when it names one, by role and whole shape, that
// the placement does not have: more units, or a unit moved to another node
// or role. Fewer of the same units, or the same units in another order, add
// none (ADR 0100 decision 5, judged only for a disabled tenant).
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestPDUnitsAdded' ./internal/server/planning/
func TestPDUnitsAdded(t *testing.T) {
	pd := func(prefill, decode []string) *PDPlacement {
		roles := map[string]placement.Role{}
		for role, nodes := range map[string][]string{"prefill": prefill, "decode": decode} {
			var units []placement.Unit
			for _, n := range nodes {
				units = append(units, placement.Unit{NodeUUID: n})
			}
			roles[role] = placement.Role{Units: units}
		}
		return &PDPlacement{Mode: "nixl", Roles: roles}
	}
	current := pd([]string{"a", "b"}, []string{"c"})
	gpus := func(list []int) *PDPlacement {
		next := pd([]string{"a", "b"}, []string{"c"})
		next.Roles["prefill"].Units[0].GPUIndexes = list
		return next
	}
	for name, c := range map[string]struct {
		next *PDPlacement
		want bool
	}{
		"the same":        {pd([]string{"a", "b"}, []string{"c"}), false},
		"reordered":       {pd([]string{"b", "a"}, []string{"c"}), false},
		"fewer":           {pd([]string{"a"}, []string{"c"}), false},
		"one more":        {pd([]string{"a", "b", "d"}, []string{"c"}), true},
		"an unplaced one": {pd([]string{"a", "b", ""}, []string{"c"}), true},
		"moved":           {pd([]string{"a", "d"}, []string{"c"}), true},
		"moved to a role": {pd([]string{"a", "b"}, []string{"a"}), true},
		"none":            {nil, false},
	} {
		if got := pdUnitsAdded(current, c.next); got != c.want {
			t.Errorf("%s = %v, want %v", name, got, c.want)
		}
	}
	// GPUs compare as the controller places them, sorted.
	pinned := gpus([]int{0, 1})
	if pdUnitsAdded(pinned, gpus([]int{1, 0})) {
		t.Error("GPUs reordered counted as an added unit")
	}
	if !pdUnitsAdded(pinned, gpus([]int{0, 2})) {
		t.Error("other GPUs did not count as an added unit")
	}
}
