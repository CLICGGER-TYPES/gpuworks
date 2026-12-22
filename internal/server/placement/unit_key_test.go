package placement

import "testing"

// Two units are the same shape when only the order their GPUs are listed in
// differs; another node, other GPUs or another follower make another shape.
//
//	CGO_ENABLED=0 go test -run 'TestUnitShapeKey' ./internal/server/placement/
func TestUnitShapeKey(t *testing.T) {
	base := Unit{NodeUUID: "a", GPUIndexes: []int{0, 1}, Followers: []Rank{{NodeUUID: "b", GPUIndexes: []int{2, 3}}}}
	for name, c := range map[string]struct {
		unit Unit
		same bool
	}{
		"reordered GPUs":             {Unit{NodeUUID: "a", GPUIndexes: []int{1, 0}, Followers: []Rank{{NodeUUID: "b", GPUIndexes: []int{3, 2}}}}, true},
		"another node":               {Unit{NodeUUID: "c", GPUIndexes: []int{0, 1}, Followers: []Rank{{NodeUUID: "b", GPUIndexes: []int{2, 3}}}}, false},
		"other GPUs":                 {Unit{NodeUUID: "a", GPUIndexes: []int{0, 2}, Followers: []Rank{{NodeUUID: "b", GPUIndexes: []int{2, 3}}}}, false},
		"another follower node":      {Unit{NodeUUID: "a", GPUIndexes: []int{0, 1}, Followers: []Rank{{NodeUUID: "c", GPUIndexes: []int{2, 3}}}}, false},
		"no follower":                {Unit{NodeUUID: "a", GPUIndexes: []int{0, 1}}, false},
		"GPUs left to the scheduler": {Unit{NodeUUID: "a", Followers: []Rank{{NodeUUID: "b", GPUIndexes: []int{2, 3}}}}, false},
	} {
		if got := c.unit.ShapeKey() == base.ShapeKey(); got != c.same {
			t.Errorf("%s: same = %v, want %v (%q vs %q)", name, got, c.same, c.unit.ShapeKey(), base.ShapeKey())
		}
	}
	if gpus := base.GPUIndexes; gpus[0] != 0 || gpus[1] != 1 {
		t.Fatal("ShapeKey reordered the unit's own GPUs")
	}
	reordered := Unit{NodeUUID: "a", GPUIndexes: []int{1, 0}}
	_ = reordered.ShapeKey()
	if reordered.GPUIndexes[0] != 1 {
		t.Fatal("ShapeKey sorted the unit's GPUs in place")
	}
}

func TestReplicaShapeKeyIncludesEchoedPins(t *testing.T) {
	plain := Unit{NodeUUID: "a", Followers: []Rank{{NodeUUID: "b"}}}
	echoed := Unit{NodeUUID: "a", Followers: []Rank{{NodeUUID: "b", EchoedGPUIndexes: []int{1, 0}}}}
	chosen := Unit{NodeUUID: "a", Followers: []Rank{{NodeUUID: "b", GPUIndexes: []int{0, 1}}}}
	if plain.ShapeKey() != echoed.ShapeKey() {
		t.Fatal("PD shape includes echoed cards")
	}
	if echoed.ReplicaShapeKey(nil) != chosen.ReplicaShapeKey(nil) || echoed.ReplicaShapeKey(nil) == plain.ReplicaShapeKey(nil) {
		t.Fatal("ordinary replica shape does not identify the same pins in both spellings")
	}

	rank := Rank{GPUIndexes: []int{-1}, EchoedGPUIndexes: []int{2, 2}}
	if pins, operatorChose := rank.ReplicaPins(); operatorChose || len(pins) != 1 || pins[0] != 2 {
		t.Fatalf("ordinary rank pins = %v, operator choice = %t, want the echoed card [2]", pins, operatorChose)
	}
}
