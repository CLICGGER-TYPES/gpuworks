package planning

import (
	"errors"
	"slices"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A sleep ordered while the instance's wake has not landed would read as
// landed at once: the engine still reports the level it is waking from, and
// the ledger charges a sleeper whose report says it sleeps only its residue
// (chargesResidue). The cards it is taking back would read as free, and
// another deployment would be woken onto them (GWKS-979). So no sleep is
// ordered for an instance whose wake is in flight (WakeInFlight): that
// instance is held back with SLEEP_WAKE_IN_FLIGHT and the order goes on for
// the others; its sender tries again once the wake lands - the residency
// arbiter on its next look, a schedule on its next tick, an operator when
// the console says so (ADR 0059, 2026-12-09 amendment).
//
// A wake has WakeLandingLimit to land, from its order. Past that it has
// failed: the agent gave the order up, or never got it. It holds nothing
// back from then on, and the first sleep that goes ahead over it records
// WAKE_NOT_LANDED; should the wake land after all, the arbiter's look at
// cards charged more than they hold corrects what that leaves. The server
// remembers the order once it has read it (WakeSightings), so an order that
// has since grown older than the timeline is looked back on still counts. A
// wake whose order it has never read is not taken as past the limit: it is
// counted from the first time this server saw it in flight. Either is kept
// until the wake is seen landed, a sleep is written over it once it failed
// (OrderSleep), or the instance is gone, however seldom a sleep asks: a wake
// that never lands holds a sleep back for one limit, and for at most one more
// from when the timeline stops placing an order it placed (below).
//
// A remembered order is trusted only while the timeline could still be
// placing it. An order it remembers within wakeOrderLookback that the
// timeline no longer places may be an earlier wake's: the wake may have
// landed unseen here (a sleep written by another server, say) and another
// begun whose own entry the timeline does not place (pushed out of the page
// it reads). That is missing evidence, so the count starts again from now
// rather than read the new wake as past its limit.
//
// Past the lookback that rule cannot tell: the timeline would not place the
// remembered order either. A wake slept over by another server is then
// dropped from this server's memory only because another server writes
// business only while this one does not lead, and the controller resets the
// sightings when a term ends and again when the next begins (beginTerm).
// Known gap (GWKS-1097): nothing orders a regained leader's API after that
// reset. The reset at the end covers what the earlier term remembered;
// what the API sights while serving after the term ended and before the
// next begins is not covered.
//
// The guard stands in for what the agent's report does not say: which order
// it answers. Once a report carries the generation of the order it answers
// (GWKS-999), a report from before the wake no longer reads as landed and
// this guard can narrow to what that leaves.

// WakeLandingLimit is how long a wake has to land: as long as the agent
// gives one wake order (proto.SleepOrderTimeout).
const WakeLandingLimit = proto.SleepOrderTimeout

// EventWakeNotLanded is the timeline code of a wake that did not land within
// WakeLandingLimit, recorded on the deployment when a sleep goes ahead over
// it. Params: instances, waited_sec (absent when neither the timeline nor
// the server's memory says when the wake was ordered), limit_sec.
const EventWakeNotLanded = "WAKE_NOT_LANDED"

// WakeSightings is where the guard counts each instance's wake in flight
// from (lifecycle.WakeSightings): Sighted notes it seen in flight at now and
// returns the order last read for it (ordered true), else the first time it
// was seen so; Ordered notes the order the timeline places; Landed forgets
// an instance seen with no wake in flight or slept over once its wake
// failed, and Retain those gone from the deployment.
type WakeSightings interface {
	Sighted(depID uint, uuid string, now time.Time) (start time.Time, ordered bool)
	Ordered(depID uint, uuid string, at time.Time)
	Landed(depID uint, uuid string)
	Retain(depID uint, alive func(uuid string) bool)
}

// WakingInstance is an instance whose wake is in flight, and how long ago the
// wake was ordered when the timeline or the server's memory of it says
// (Known).
type WakingInstance struct {
	Instance store.Instance
	Waited   time.Duration
	Known    bool
}

// wakeOrderReads is what the guard reads: when a wake was ordered
// (store.Store.LatestWakeOrderAt).
type wakeOrderReads interface {
	LatestWakeOrderAt(depID uint, uuids []string, since time.Time) (time.Time, bool, error)
}

// errNoWakeSightings is the guard asked without the server's sightings: it
// could neither hold an instance back for long enough nor let it go.
var errNoWakeSightings = errors.New("planning: a sleep's wake guard needs the server's wake sightings")

// wakeOrderLookback is how far back the guard looks for a wake order.
const wakeOrderLookback = time.Hour

// WakesHeldBack splits the instances of named whose wake is in flight
// (WakeInFlight, read against all the deployment's instances insts) into
// those the guard holds back and those whose wake has failed: not landed
// within WakeLandingLimit of its order. The order is read from the timeline,
// looking back wakeOrderLookback, and noted in seen, which then answers for
// it once it is older than that (and only then: one within the lookback the
// timeline no longer places starts the count again); an order neither places
// counts from the instance's first sighting in seen. It reads the timeline only for an
// instance whose wake is in flight, forgets in seen the named instances it
// finds with none, and those no longer among insts.
func WakesHeldBack(st wakeOrderReads, seen WakeSightings, depID uint, insts, named []store.Instance, now time.Time) (held, failed []WakingInstance, err error) {
	if seen == nil {
		return nil, nil, errNoWakeSightings
	}
	seen.Retain(depID, func(uuid string) bool {
		return slices.ContainsFunc(insts, func(in store.Instance) bool { return in.UUID == uuid })
	})
	for i := range named {
		if !WakeInFlight(insts, &named[i]) {
			seen.Landed(depID, named[i].UUID)
			continue
		}
		uuid := named[i].UUID
		start, ordered := seen.Sighted(depID, uuid, now)
		at, ok, err := st.LatestWakeOrderAt(depID, []string{uuid}, now.Add(-wakeOrderLookback))
		if err != nil {
			return nil, nil, err
		}
		switch {
		case ok:
			start, ordered = at, true
			seen.Ordered(depID, uuid, at)
		case ordered && now.Sub(start) <= wakeOrderLookback:
			// The timeline should still place the order remembered; it
			// does not, so it may be an earlier wake's: count afresh.
			seen.Landed(depID, uuid)
			start, ordered = seen.Sighted(depID, uuid, now)
		}
		w := WakingInstance{Instance: named[i], Known: ordered}
		if ordered {
			w.Waited = max(now.Sub(start), 0)
		}
		if now.Sub(start) <= WakeLandingLimit {
			held = append(held, w)
		} else {
			failed = append(failed, w)
		}
	}
	return held, failed, nil
}

// WakeHeldBack says the instance's wake is in flight and a sleep ordered now
// would hold it back (WakesHeldBack).
func WakeHeldBack(st wakeOrderReads, seen WakeSightings, depID uint, insts []store.Instance, in *store.Instance, now time.Time) (bool, error) {
	held, _, err := WakesHeldBack(st, seen, depID, insts, []store.Instance{*in}, now)
	return len(held) > 0, err
}

// WakeInFlightRefusal is the refusal of a sleep of the waking instances held
// back: SLEEP_WAKE_IN_FLIGHT with their uuids, limit_sec (WakeLandingLimit)
// and, when it is known when their wake was ordered (Known), waited_sec - the
// longest among them.
func WakeInFlightRefusal(waking []WakingInstance) *SleepRefusal {
	uuids := make([]string, 0, len(waking))
	params := map[string]any{"limit_sec": int(WakeLandingLimit / time.Second)}
	for _, w := range waking {
		uuids = append(uuids, w.Instance.UUID)
		if !w.Known {
			continue
		}
		if have, seen := params["waited_sec"].(int); !seen || int(w.Waited/time.Second) > have {
			params["waited_sec"] = int(w.Waited / time.Second)
		}
	}
	params["instances"] = uuids
	return &SleepRefusal{Code: messages.ErrorSleepWakeInFlight, Params: params}
}

// HeldBackInstance is one instance a sleep order held back, and why: the
// refusal a sleep of it alone would get.
type HeldBackInstance struct {
	Instance string
	Refusal  *SleepRefusal
}

// heldBackOf is each held instance with its own refusal.
func heldBackOf(held []WakingInstance) []HeldBackInstance {
	out := make([]HeldBackInstance, 0, len(held))
	for _, w := range held {
		out = append(out, HeldBackInstance{Instance: w.Instance.UUID, Refusal: WakeInFlightRefusal([]WakingInstance{w})})
	}
	return out
}

// eventWrites is what recordWakesNotLanded writes: a deployment's timeline
// entry (store.Store.AddDeploymentEventCode).
type eventWrites interface {
	AddDeploymentEventCode(tenant store.TenantID, deploymentID uint, kind, code string, params map[string]any)
}

// recordWakesNotLanded records the failed wakes a sleep went ahead over.
func recordWakesNotLanded(st eventWrites, dep *store.Deployment, failed []WakingInstance) {
	if len(failed) == 0 {
		return
	}
	uuids := make([]string, 0, len(failed))
	params := map[string]any{"limit_sec": int(WakeLandingLimit / time.Second)}
	for _, w := range failed {
		uuids = append(uuids, w.Instance.UUID)
		if w.Known {
			if have, seen := params["waited_sec"].(int); !seen || int(w.Waited/time.Second) > have {
				params["waited_sec"] = int(w.Waited / time.Second)
			}
		}
	}
	params["instances"] = uuids
	st.AddDeploymentEventCode(dep.TenantID, dep.ID, store.EventKindAutomation, EventWakeNotLanded, params)
}
