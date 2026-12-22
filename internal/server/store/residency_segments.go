package store

import (
	"sort"
	"time"

	"gpuworks.ai/gpuworks/internal/server/schedactivity/activitymodel"
)

// ResidencyState is what an instance was doing with its cards during a
// stretch of the residency timeline.
type ResidencyState = activitymodel.ResidencyState

const (
	ResidencyAwake     = activitymodel.ResidencyAwake
	ResidencyAsleep    = activitymodel.ResidencyAsleep
	ResidencySwitching = activitymodel.ResidencySwitching
	ResidencyStarting  = activitymodel.ResidencyStarting
)

// ResidencyInstance is one instance that held cards in the window: a live row,
// or one removed during it (known from its INSTANCE_REMOVED event).
type ResidencyInstance struct {
	UUID         string
	DeploymentID uint
	NodeID       uint
	GPUs         []int
	// Live says the row still exists; Start is then its creation time.
	Live  bool
	Start time.Time
	// EventsFrom is the instance whose state and sleep events say what this
	// one did: a headless follower sleeps and wakes with its leader's engine
	// and reports none of its own. Empty means its own events.
	EventsFrom string
	// State, Phase and SleepLevel are the live row's own values, used only
	// when no event says anything about the instance.
	State, Phase string
	SleepLevel   int
}

// ResidencyEvent is one state or sleep event, decoded.
type ResidencyEvent = activitymodel.ResidencyEvent

// ResidencySegment is one stretch of an instance holding a card in one state.
type ResidencySegment struct {
	DeploymentID uint
	Instance     string
	State        ResidencyState
	// Level is the sleep level while asleep.
	Level    int
	From, To time.Time
}

// DeriveResidency is the instance's segments inside [from, to], clipped to the
// window. events are the instance's state and sleep events in id order: the
// latest ones before the window (their times are read as the window's start,
// they only say where it began) followed by those inside it. Adjacent
// stretches in the same state are one segment.
func DeriveResidency(inst ResidencyInstance, events []ResidencyEvent, from, to time.Time) []ResidencySegment {
	if !to.After(from) {
		return nil
	}
	var m ResidencyMachine
	if len(events) == 0 {
		// Nothing was ever recorded (its events aged out): the row is all
		// there is, and it says what the instance is now.
		if !inst.Live {
			return nil
		}
		m.InitFromRow(inst.State, inst.Phase, inst.SleepLevel)
	}
	var out []ResidencySegment
	eff := normalizeResidencyTimes(events)
	start := from
	if inst.Live && inst.Start.After(from) {
		// A live instance holds nothing before its row exists, unless a
		// forward clock jump stamped its creation ahead of a subsequent
		// event's normalized time.
		start = inst.Start
		if len(eff) > 0 && eff[0].Before(start) {
			start = eff[0]
			if start.Before(from) {
				start = from
			}
		}
	}
	emit := func(until time.Time) {
		if !until.After(start) {
			return
		}
		state, level, ok := m.LabelDetail()
		if !ok {
			return
		}
		if n := len(out); n > 0 && out[n-1].State == state && out[n-1].Level == level && out[n-1].To.Equal(start) {
			out[n-1].To = until
			return
		}
		out = append(out, ResidencySegment{DeploymentID: inst.DeploymentID, Instance: inst.UUID, State: state, Level: level, From: start, To: until})
	}
	for i, ev := range events {
		at := eff[i]
		if at.Before(from) {
			at = from
		}
		if at.After(to) {
			break
		}
		emit(at)
		if at.After(start) {
			start = at
		}
		m.Apply(ev)
	}
	emit(to)
	return out
}

// normalizeResidencyTimes clamps each event's timestamp to be no later than
// any causally subsequent event (higher id), via a suffix-minimum pass. When
// wall clocks are monotonic every timestamp is unchanged; after a forward
// clock jump and rollback, fast-clock events cannot sort past later real-time
// events or abort DeriveResidency early.
func normalizeResidencyTimes(events []ResidencyEvent) []time.Time {
	if len(events) == 0 {
		return nil
	}
	eff := make([]time.Time, len(events))
	minAt := events[len(events)-1].At
	eff[len(events)-1] = minAt
	for i := len(events) - 2; i >= 0; i-- {
		if events[i].At.Before(minAt) {
			minAt = events[i].At
		}
		eff[i] = minAt
	}
	return eff
}

// NormalizeResidencyEvents makes every instance's event timestamps monotonic
// in id order via a per-instance suffix-minimum pass, and when ceiling is
// non-zero (the end of the queried window), clamps any fast-clock event whose
// timestamp lies after ceiling down to the earliest causally subsequent
// timestamp at or before ceiling (or ceiling itself). Past timestamps
// (<= ceiling) on independent instances are never clamped against each other.
func NormalizeResidencyEvents(events map[string][]ResidencyEvent, ceiling time.Time) {
	// Step 1: per-instance suffix-minimum in id order.
	hasFuture := false
	for uuid, list := range events {
		if len(list) == 0 {
			continue
		}
		minAt := list[len(list)-1].At
		for i := len(list) - 2; i >= 0; i-- {
			if list[i].At.Before(minAt) {
				minAt = list[i].At
			} else if list[i].At.After(minAt) {
				list[i].At = minAt
			}
		}
		if !ceiling.IsZero() && list[len(list)-1].At.After(ceiling) {
			hasFuture = true
		}
		events[uuid] = list
	}
	if ceiling.IsZero() || !hasFuture {
		return
	}
	// Step 2: only for events still stamped after ceiling (e.g. a trailing
	// fast-clock event on an instance that has not yet written a post-rollback
	// event), clamp to the earliest timestamp among causally later ids across
	// all instances, capped at ceiling.
	type ref struct {
		uuid string
		idx  int
		id   uint
	}
	total := 0
	for _, list := range events {
		total += len(list)
	}
	order := make([]ref, 0, total)
	for uuid, list := range events {
		for i := range list {
			order = append(order, ref{uuid: uuid, idx: i, id: list[i].ID})
		}
	}
	sort.Slice(order, func(i, j int) bool {
		if order[i].id != order[j].id {
			return order[i].id < order[j].id
		}
		if order[i].uuid != order[j].uuid {
			return order[i].uuid < order[j].uuid
		}
		return order[i].idx < order[j].idx
	})
	minAt := ceiling
	for i := len(order) - 1; i >= 0; i-- {
		r := order[i]
		at := events[r.uuid][r.idx].At
		if at.After(ceiling) {
			events[r.uuid][r.idx].At = minAt
		} else if at.Before(minAt) {
			minAt = at
		}
	}
}

// SortResidencyEvents puts events in id order, the order they happened in.
func SortResidencyEvents(events []ResidencyEvent) {
	sort.Slice(events, func(i, j int) bool { return events[i].ID < events[j].ID })
}

// ResidencyMachine is an instance's state as its events leave it.
type ResidencyMachine = activitymodel.ResidencyMachine

// SegmentCoverage is how much of the time some segments cover - a
// deployment's instances on some nodes, as DeriveResidency gives them -
// with overlapping instances counted once: awakeMS where at least one was
// awake, presentMS where at least one held cards in any state. It is the
// node-local counterpart of the scheduling activity's awake and held time,
// by the same rule (an instance awake while it holds cards and is awake).
func SegmentCoverage(segs []ResidencySegment) (awakeMS, presentMS int64) {
	var awake, present [][2]int64
	for _, seg := range segs {
		span := [2]int64{seg.From.UnixMilli(), seg.To.UnixMilli()}
		if span[1] <= span[0] {
			continue
		}
		present = append(present, span)
		if seg.State == ResidencyAwake {
			awake = append(awake, span)
		}
	}
	return mergedLength(awake), mergedLength(present)
}

// mergedLength is the length of the union of some spans.
func mergedLength(spans [][2]int64) int64 {
	sort.Slice(spans, func(i, j int) bool { return spans[i][0] < spans[j][0] })
	var total, end int64
	started := false
	for _, s := range spans {
		switch {
		case !started || s[0] >= end:
			total += s[1] - s[0]
			end, started = s[1], true
		case s[1] > end:
			total += s[1] - end
			end = s[1]
		}
	}
	return total
}
