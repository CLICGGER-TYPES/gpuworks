package planning

import (
	"sort"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ChargedAwake says the ledger charges the instance's claim in full and no
// sleep is ordered for it: running or still starting with no sleep intent,
// awake or with its wake in flight (WakeInFlight). One whose sleep is
// ordered is on its way down and is not counted, landed or not; one that
// failed holds its claim but serves nothing a sleep would end.
func ChargedAwake(in *store.Instance) bool {
	return (in.State == proto.InstRunning || InstanceStarting(in)) && InstanceSleepIntent(in) == 0
}

// AwakeTogether are the cards on which instances of two or more deployments
// are ChargedAwake, with those instances, from rows the caller read (the
// instances of the deployments that share cards by yield policy). Whether
// such a card is charged more than it holds is its node's ledger's to say
// (GPUAllocation.Overcommitted): deployments that fit together may all be
// awake. So only these cards' nodes need the ledger read.
func AwakeTogether(insts []store.Instance) map[Card][]store.Instance {
	return awakeTogether(insts, func(i int) bool { return ChargedAwake(&insts[i]) })
}

// awakeTogether is AwakeTogether with charged answering ChargedAwake for
// insts[i].
func awakeTogether(insts []store.Instance, charged func(i int) bool) map[Card][]store.Instance {
	onCard := map[Card][]store.Instance{}
	for i := range insts {
		if !charged(i) {
			continue
		}
		in := insts[i]
		for _, gpu := range parseInts(in.GPUIndexes) {
			card := Card{NodeID: in.NodeID, Index: gpu}
			onCard[card] = append(onCard[card], in)
		}
	}
	for card, there := range onCard {
		first := there[0].DeploymentID
		shared := false
		for _, in := range there[1:] {
			if in.DeploymentID != first {
				shared = true
				break
			}
		}
		if !shared {
			delete(onCard, card)
		}
	}
	return onCard
}

// AwakeMemo is AwakeTogether for a caller that asks about the same instances
// round after round and knows which rows it read again since the last one
// (the residency arbiter's tick, store.SharingInstancesKept): whether an
// instance is ChargedAwake is in its desired state, a JSON document decoded
// to find out, and is worked out again only for a row read again or not
// seen before. The value is its caller's, who serializes its use; the zero
// value knows nothing.
type AwakeMemo struct {
	charged map[uint]bool
}

// Together is AwakeTogether(insts), given the ids of the rows among insts
// that were read again since the last call.
func (m *AwakeMemo) Together(insts []store.Instance, readAgain []uint) map[Card][]store.Instance {
	again := make(map[uint]bool, len(readAgain))
	for _, id := range readAgain {
		again[id] = true
	}
	// A new map each call: what is no longer among insts is forgotten.
	next := make(map[uint]bool, len(insts))
	together := awakeTogether(insts, func(i int) bool {
		in := &insts[i]
		charged, known := m.charged[in.ID]
		if !known || again[in.ID] {
			charged = ChargedAwake(in)
		}
		next[in.ID] = charged
		return charged
	})
	m.charged = next
	return together
}

// OverlapMember is one deployment's instances charged awake on a card
// charged more than it holds.
type OverlapMember struct {
	Deployment *store.Deployment
	Instances  []string
	// Starting says one of them is still starting; Waking that one's wake
	// has not landed, within WakeLandingLimit (WakeHeldBack). Neither
	// serves yet.
	Starting, Waking bool
}

// CardOverlap is a card charged more than it holds with instances of two or
// more deployments awake on it, one member per deployment, by deployment id.
type CardOverlap struct {
	Card    Card
	Members []OverlapMember
}

// Overcommitted are the cards of AwakeTogether(insts) that their node's
// ledger (read by ledger, once per node) says are charged more than they
// hold, by node then card index; only, when not nil, limits the cards looked
// at. deps are the deployments of insts, by id, and insts all their
// instances (a member's wake is read against its deployment's). It reads a
// ledger only for a node with such a card, and the timeline only for an
// instance whose wake is in flight; sightings is the server's
// (lifecycle.Orders.Sightings).
func Overcommitted(st wakeOrderReads, sightings WakeSightings, deps map[uint]*store.Deployment, insts []store.Instance, ledger func(nodeID uint) (map[int]GPUAllocation, error), only map[Card]bool, now time.Time) ([]CardOverlap, error) {
	return OvercommittedAmong(st, sightings, deps, insts, AwakeTogether(insts), ledger, only, now)
}

// OvercommittedAmong is Overcommitted with together, AwakeTogether(insts),
// given: a caller that looks every round keeps it while no instance row
// changes (it depends on nothing else), and so decodes no instance on a
// round in which none did. together is only read.
func OvercommittedAmong(st wakeOrderReads, sightings WakeSightings, deps map[uint]*store.Deployment, insts []store.Instance, together map[Card][]store.Instance, ledger func(nodeID uint) (map[int]GPUAllocation, error), only map[Card]bool, now time.Time) ([]CardOverlap, error) {
	cards := make([]Card, 0, len(together))
	for card := range together {
		if only == nil || only[card] {
			cards = append(cards, card)
		}
	}
	if len(cards) == 0 {
		return nil, nil
	}
	sort.Slice(cards, func(i, j int) bool {
		if cards[i].NodeID != cards[j].NodeID {
			return cards[i].NodeID < cards[j].NodeID
		}
		return cards[i].Index < cards[j].Index
	})
	byDeployment := map[uint][]store.Instance{}
	for _, in := range insts {
		byDeployment[in.DeploymentID] = append(byDeployment[in.DeploymentID], in)
	}
	ledgers := map[uint]map[int]GPUAllocation{}
	var out []CardOverlap
	for _, card := range cards {
		alloc, ok := ledgers[card.NodeID]
		if !ok {
			var err error
			if alloc, err = ledger(card.NodeID); err != nil {
				return nil, err
			}
			ledgers[card.NodeID] = alloc
		}
		if !alloc[card.Index].Overcommitted {
			continue
		}
		overlap := CardOverlap{Card: card}
		at := map[uint]int{}
		for i := range together[card] {
			in := &together[card][i]
			dep, ok := deps[in.DeploymentID]
			if !ok {
				continue
			}
			index, seen := at[dep.ID]
			if !seen {
				at[dep.ID] = len(overlap.Members)
				overlap.Members = append(overlap.Members, OverlapMember{Deployment: dep})
				index = len(overlap.Members) - 1
			}
			m := &overlap.Members[index]
			m.Instances = append(m.Instances, in.UUID)
			m.Starting = m.Starting || InstanceStarting(in)
			if !m.Waking {
				waking, err := WakeHeldBack(st, sightings, dep.ID, byDeployment[dep.ID], in, now)
				if err != nil {
					return nil, err
				}
				m.Waking = waking
			}
		}
		sort.Slice(overlap.Members, func(i, j int) bool { return overlap.Members[i].Deployment.ID < overlap.Members[j].Deployment.ID })
		out = append(out, overlap)
	}
	return out, nil
}
