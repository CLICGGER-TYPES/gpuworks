package automation

import (
	"sort"
	"time"

	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// The arbiter does not assume what placement and wake admission keep true:
// that a card is charged no more than it holds. A wake whose report raced a
// yield, a report lost, an order in flight across a leader change can leave
// two sharing deployments awake on a card that cannot hold both, with no one
// waiting for it, which no waiter's look would ever see. So every tick and
// due look also looks at such cards and corrects them by the yield rule
// (ADR 0059, 2026-12-09 amendment).

// overlapLookback is how far back the instance events are read for when a
// replica on an overlapping card began serving: longer stretches read as
// this long, and the tie goes to the smaller deployment id.
const overlapLookback = time.Hour

// overlapPair is two deployments found awake together on a card, the smaller
// id first: recorded once while they stay so.
type overlapPair struct{ a, b uint }

func pairOf(a, b uint) overlapPair {
	if b < a {
		a, b = b, a
	}
	return overlapPair{a, b}
}

// settleOverlaps looks at the cards charged more than they hold and makes
// the holder of each give way once its yield policy says so. It runs after a
// look at the waiters (residency), which marks what that look judged
// (residencyState.looked): those cards are the waiters' flow's. A tick looks
// at every card (all); a look in between - a yield or a holder falling due,
// every startingPoll while a member starts - only at the cards the last look
// found, and at none when it found none: a card that comes to overlap in
// between waits for the next tick. A read that fails is tried again
// startingPoll later, not at once: the look stays due, and the loop does not
// spin on a database that is failing (logged once per such wait).
func (e *Evaluator) settleOverlaps(now time.Time, all bool) {
	r := e.res
	if r == nil || r.looked == nil {
		return
	}
	on := []Overlap(nil)
	if !all {
		if len(r.overlaps) == 0 {
			r.overlapDue = time.Time{}
			return
		}
		on = r.overlaps
	}
	overlaps, err := r.source.Overlaps(on)
	if err != nil {
		if r.overlapWarned.IsZero() || !now.Before(r.overlapWarned.Add(startingPoll)) {
			e.log.Warn("automation: read the cards charged more than they hold", "err", err, "retry_in", startingPoll)
			r.overlapWarned = now
		}
		r.overlapDue = now.Add(startingPoll)
		return
	}
	r.overlapWarned = time.Time{}
	r.overlapDue = time.Time{}
	seen := map[overlapPair]bool{}
	for _, o := range overlaps {
		e.settleOverlap(now, o, seen)
	}
	r.overlapping = seen
	r.overlaps = overlaps
}

// settleOverlap corrects one card: the replica whose turn of serving began
// first is its holder, the others its waiters, and the holder sleeps once
// its policy gives way to one of them (yieldpolicy.Yields), with mode=wait
// so nothing in flight is cut off.
func (e *Evaluator) settleOverlap(now time.Time, o Overlap, seen map[overlapPair]bool) {
	r := e.res
	if len(o.Holders) < 2 {
		return
	}
	for _, h := range o.Holders {
		// The waiters' flow has it: a waiter wants its cards, it drains, or
		// it gave its cards to someone and that one has not settled.
		if _, draining := r.draining[h.DeploymentID]; draining || r.looked[h.DeploymentID] {
			return
		}
		if y, ok := r.yieldedFor[h.DeploymentID]; ok && now.Sub(y.at) < yieldGuard {
			return
		}
	}
	for _, h := range o.Holders {
		// Not serving yet: it holds the card whole and has served nothing.
		// Look again once it serves; its turn counts from then, as its
		// instance events say (serveStart).
		if h.Starting || h.Waking {
			r.overlapDueAt(now.Add(startingPoll))
			return
		}
	}
	type member struct {
		Holder
		start time.Time
	}
	members := make([]member, len(o.Holders))
	for i, h := range o.Holders {
		members[i] = member{Holder: h, start: e.serveStart(now, h)}
	}
	sort.SliceStable(members, func(a, b int) bool {
		if !members[a].start.Equal(members[b].start) {
			return members[a].start.Before(members[b].start)
		}
		return members[a].DeploymentID < members[b].DeploymentID
	})
	holder := members[0].Holder
	pair := pairOf(holder.DeploymentID, members[1].DeploymentID)
	if !r.overlapping[pair] {
		e.actions.Record(holder.DeploymentID, EventResidencyOverlap, map[string]any{
			"for_deployment": members[1].DeploymentID, "node_id": o.NodeID, "gpu": o.GPU, "instances": holder.Instances,
		})
	}
	seen[pair] = true
	state := e.holderState(now, holder)
	for _, other := range members[1:] {
		waiter := yieldpolicy.Waiter{Policy: other.Policy}
		reason, ok := yieldpolicy.Yields(state, waiter)
		if !ok {
			if after, due := e.dueAfter(state, waiter); due {
				r.overlapDueAt(now.Add(after))
			}
			continue
		}
		if reason == yieldpolicy.ReasonTurn {
			if until, waiting := e.inTermIdleWindow(now, holder.Policy.IdleRelease()); waiting {
				r.overlapDueAt(until)
				continue
			}
		}
		r.looked[holder.DeploymentID] = true
		e.sleepHolder(holder.DeploymentID, holder.Instances, false, map[string]any{
			"trigger": TriggerPreempt, "reason": string(reason), "for_deployment": other.DeploymentID,
			"instances": holder.Instances, "overlap": true,
		})
		return
	}
}

// serveStart is when the replica's turn of serving began: as its instance
// events say (looking back overlapLookback), a later wake the arbiter saw
// itself taking precedence, and the arbiter's start when neither says.
func (e *Evaluator) serveStart(now time.Time, h Holder) time.Time {
	r := e.res
	start := e.started
	if at, ok := r.source.AwakeSince(h.DeploymentID, h.Instances, overlapLookback); ok && !at.After(now) {
		start = at
	}
	if at, ok := r.awakeAt[h.DeploymentID]; ok && at.After(start) {
		start = at
	}
	return start
}

// overlapDueAt moves the next overlap look up to at. It is kept apart from
// the waiters' due time (residencyState.next), which every look at the
// waiters starts afresh.
func (r *residencyState) overlapDueAt(at time.Time) {
	if r.overlapDue.IsZero() || at.Before(r.overlapDue) {
		r.overlapDue = at
	}
}
