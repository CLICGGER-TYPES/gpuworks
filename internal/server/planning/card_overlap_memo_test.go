package planning

import (
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// memoInstance is an instance of deployment dep on card 0 of node 1,
// running, ordered asleep at level sleep (0: awake).
func memoInstance(id, dep uint, sleep int) store.Instance {
	return store.Instance{ID: id, UUID: fmt.Sprintf("i-%d", id), DeploymentID: dep, NodeID: 1, State: proto.InstRunning, GPUIndexes: "[0]",
		DesiredStateJSON: fmt.Sprintf(`{"uuid":"i-%d","desired_state":"running","desired_sleep":%d}`, id, sleep)}
}

// uuidsTogether is a together map as card index: instance uuids, sorted.
func uuidsTogether(together map[Card][]store.Instance) map[int][]string {
	out := map[int][]string{}
	for card, there := range together {
		for _, in := range there {
			out[card.Index] = append(out[card.Index], in.UUID)
		}
		slices.Sort(out[card.Index])
	}
	return out
}

// The memo answers what AwakeTogether answers over the same rows, round
// after round, when it is told which rows were read again: a wake, a sleep,
// an instance new and an instance gone. It works a row out again only when
// told to: a row changed behind its back keeps the answer of the row it saw,
// which is why the caller names every row it read again.
func TestAwakeMemoAnswersAsAwakeTogetherWhenToldWhatWasReadAgain(t *testing.T) {
	var memo AwakeMemo
	same := func(insts []store.Instance, readAgain []uint, what string) map[int][]string {
		t.Helper()
		got, want := uuidsTogether(memo.Together(insts, readAgain)), uuidsTogether(AwakeTogether(insts))
		if !maps.EqualFunc(got, want, slices.Equal[[]string]) {
			t.Fatalf("%s: the memo answers %v, AwakeTogether %v", what, got, want)
		}
		return got
	}
	insts := []store.Instance{memoInstance(1, 10, 0), memoInstance(2, 20, 2), memoInstance(3, 30, 2)}
	if got := same(insts, nil, "first seen, none named"); len(got) != 0 {
		t.Fatalf("one deployment awake on the card: %v", got)
	}
	// Deployment 20 is ordered awake: both are on the card.
	insts[1] = memoInstance(2, 20, 0)
	if got := same(insts, []uint{2}, "a wake"); !slices.Equal(got[0], []string{"i-1", "i-2"}) {
		t.Fatalf("after the wake: %v", got)
	}
	same(insts, nil, "nothing read again")
	// Deployment 10 is ordered asleep.
	insts[0] = memoInstance(1, 10, 1)
	if got := same(insts, []uint{1}, "a sleep"); len(got) != 0 {
		t.Fatalf("after the sleep: %v", got)
	}
	// A new instance of a fourth deployment, awake; then instance 2 is gone.
	insts = append(insts, memoInstance(4, 40, 0))
	if got := same(insts, []uint{4}, "an instance added"); !slices.Equal(got[0], []string{"i-2", "i-4"}) {
		t.Fatalf("after the new instance: %v", got)
	}
	insts = slices.Delete(insts, 1, 2)
	if got := same(insts, nil, "an instance gone"); len(got) != 0 {
		t.Fatalf("after instance 2 went: %v", got)
	}
	if _, kept := memo.charged[2]; kept || len(memo.charged) != 3 {
		t.Fatalf("the memo holds %v, want only the three instances asked about", memo.charged)
	}
	// An id seen again after it was forgotten is worked out, not remembered.
	insts = append(insts, memoInstance(2, 20, 0))
	if got := same(insts, nil, "an id back after it was forgotten"); !slices.Equal(got[0], []string{"i-2", "i-4"}) {
		t.Fatalf("after instance 2 came back awake: %v", got)
	}

	// Not named as read again: the memo answers from the row it saw.
	insts[0] = memoInstance(1, 10, 0)
	if got := uuidsTogether(memo.Together(insts, nil)); slices.Contains(got[0], "i-1") {
		t.Fatalf("a row not named as read again was decoded again: %v", got)
	}
	if got := same(insts, []uint{1}, "named"); !slices.Contains(got[0], "i-1") {
		t.Fatalf("named as read again: %v", got)
	}
}

// OvercommittedAmong over AwakeTogether's cards is Overcommitted.
func TestOvercommittedAmongIsOvercommittedOverGivenCards(t *testing.T) {
	r := newTargetsRig(t)
	a := r.deployment(t, "a", 1, true)
	b := r.deployment(t, "b", 1, true)
	r.instance(t, a, "a-1", "[0]", 0)
	r.instance(t, b, "b-1", "[0]", 0)
	insts, err := r.st.InstancesForNode(r.node.ID)
	if err != nil {
		t.Fatal(err)
	}
	deps := map[uint]*store.Deployment{a.ID: a, b.ID: b}
	ledgers := 0
	ledger := func(uint) (map[int]GPUAllocation, error) {
		ledgers++
		return GPUAllocations(r.st, r.node), nil
	}
	want, err := Overcommitted(r.st, newSightings(), deps, insts, ledger, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(want) != 1 || len(want[0].Members) != 2 {
		t.Fatalf("the fixture's card is not charged more than it holds: %+v", want)
	}
	got, err := OvercommittedAmong(r.st, newSightings(), deps, insts, AwakeTogether(insts), ledger, nil, time.Now())
	if err != nil || fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		t.Fatalf("among = %+v (%v), Overcommitted = %+v", got, err, want)
	}
	// No card given, no ledger read.
	ledgers = 0
	if got, err := OvercommittedAmong(r.st, newSightings(), deps, insts, nil, ledger, nil, time.Now()); err != nil || got != nil || ledgers != 0 {
		t.Fatalf("no cards together = %+v (%v), %d ledgers read", got, err, ledgers)
	}
}
