package planning

import (
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// overlapLookMaxAge is how long an OverlapLook keeps an instance row whose
// version has not moved before reading it again all the same
// (store.KeptInstances): a write that set no updated_at is seen this late at
// most. No write the store makes to an instance is one.
const overlapLookMaxAge = 5 * time.Minute

// overlapLookReads are the store reads of an OverlapLook: the sharing
// deployments' instances, kept between looks, and the wake orders.
type overlapLookReads interface {
	wakeOrderReads
	SharingInstancesKept(kept *store.KeptInstances, ids []uint) (rows []store.Instance, readAgain []uint, changed bool, err error)
}

// OverlapLook is Overcommitted for the residency arbiter's tick, which asks
// about every instance of the deployments that share cards every ten
// seconds: at the platform's scale target thousands of rows, of which a few
// changed since the last tick. It keeps, from one look to the next, the
// instances (the store reads again only the rows written since), which of
// them is charged awake (decoded once per row read, AwakeMemo) and the cards
// two or more deployments are awake on, which depends on those rows alone
// and is worked out again only when one of them changed. So a look that
// finds nothing written reads no row and decodes nothing.
//
// The value is its caller's: one per leadership term, used from the one
// loop that looks, with no lock of its own. The zero value has looked at
// nothing.
type OverlapLook struct {
	kept     *store.KeptInstances
	awake    AwakeMemo
	together map[Card][]store.Instance
	looked   bool
}

// Overcommitted is Overcommitted over every instance of the sharing
// deployments ids (deps, by id), on every card. A card's ledger and a wake
// in flight are read every time, as they change without an instance row of
// these deployments changing.
func (l *OverlapLook) Overcommitted(st overlapLookReads, sightings WakeSightings, deps map[uint]*store.Deployment, ids []uint, ledger func(nodeID uint) (map[int]GPUAllocation, error), now time.Time) ([]CardOverlap, error) {
	if l.kept == nil {
		l.kept = store.NewKeptInstances(overlapLookMaxAge)
	}
	insts, readAgain, changed, err := st.SharingInstancesKept(l.kept, ids)
	if err != nil {
		return nil, err
	}
	if changed || !l.looked {
		l.together, l.looked = l.awake.Together(insts, readAgain), true
	}
	if len(l.together) == 0 {
		return nil, nil
	}
	return OvercommittedAmong(st, sightings, deps, insts, l.together, ledger, nil, now)
}
