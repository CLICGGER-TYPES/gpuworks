// Package activitymodel holds the pure scheduling-activity and residency
// value types, state machine, and narrow persistence interface shared between
// internal/server/schedactivity and internal/server/store.
package activitymodel

import (
	"context"
	"fmt"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// Retention is the subset of data-retention settings schedactivity uses.
type Retention struct {
	StatsHourlyDays int
	StatsDailyDays  int
	TimeZone        string
}

// Location resolves Retention.TimeZone into a time.Location.
func (r Retention) Location() (*time.Location, error) {
	if r.TimeZone == "" {
		return nil, fmt.Errorf("no time zone")
	}
	return time.LoadLocation(r.TimeZone)
}

// StatsRange is a span of hour or day rows: [From, To) of hour_ms or YYYYMMDD.
type StatsRange struct {
	Daily    bool
	From, To int64
}

// RollupState is the scheduling-related state read from stats_rollup_state.
type RollupState struct {
	SchedMergedBeforeMS int64
	SchedRecomputeDone  bool
}

// ActivityReason is why the scheduling activity counts an event.
type ActivityReason string

const (
	// ActivityIdleYield: the residency arbiter put an idle holder to sleep
	// for a waiter (AUTO_SLEEP, trigger preempt, reason idle).
	ActivityIdleYield ActivityReason = "idle_yield"
	// ActivityRankPreemption: a waiter of a higher rank took a preemptible
	// holder's cards (reason rank, or a preemption that names no reason).
	ActivityRankPreemption ActivityReason = "rank_preemption"
	// ActivityTimesliceTurn: equals took turns and the holder had served its
	// time (reason turn).
	ActivityTimesliceTurn ActivityReason = "timeslice_turn"
	// ActivityOperatorYield: an operator's yielding wake put the holder to
	// sleep (YIELDED_FOR_WAKE).
	ActivityOperatorYield ActivityReason = "operator_yield"
	// ActivityScheduled: a schedule slept, woke or scaled a deployment.
	ActivityScheduled ActivityReason = "scheduled"
	// ActivityPlacement: the platform placed a new replica on a node
	// (UNIT_PLACED) or moved one off a node an operator drains
	// (NODE_DRAIN_MOVED). A replica moved off a lost node is a failure.
	ActivityPlacement ActivityReason = "placement"
	// ActivityFailure: a replica rebuilt, a node replaced, a unit out of
	// retries, a rolling update stalled, a wake that timed out waiting, an
	// automatic order that failed.
	ActivityFailure ActivityReason = "failure"
	// ActivityQueued: a deployment could not be placed, or a wake waits for
	// room.
	ActivityQueued ActivityReason = "queued"
)

// activityReasons is the order the reasons are listed and stacked in.
var activityReasons = []ActivityReason{
	ActivityIdleYield, ActivityRankPreemption, ActivityTimesliceTurn, ActivityOperatorYield,
	ActivityScheduled, ActivityPlacement, ActivityFailure, ActivityQueued,
}

// ActivityReasons lists every reason, in the order they are shown.
func ActivityReasons() []ActivityReason { return append([]ActivityReason(nil), activityReasons...) }

// ActivityReasonIndex is the reason's position in ActivityReasons, -1 for none.
func ActivityReasonIndex(r ActivityReason) int {
	for i, have := range activityReasons {
		if have == r {
			return i
		}
	}
	return -1
}

// EventCard is one GPU an event concerns: its node's UUID and its index.
type EventCard struct {
	NodeUUID string
	GPU      int
}

// ResidencyState is what an instance was doing with its cards during a stretch
// of the residency timeline.
type ResidencyState string

const (
	// ResidencyAwake: running, serving.
	ResidencyAwake ResidencyState = "awake"
	// ResidencyAsleep: its engine slept; it keeps only the residue (Level 1
	// or 2 says how deep).
	ResidencyAsleep ResidencyState = "asleep"
	// ResidencySwitching: between a sleep or wake order and its result.
	ResidencySwitching ResidencyState = "switching"
	// ResidencyStarting: pulled, created or loading, not yet serving.
	ResidencyStarting ResidencyState = "starting"
)

// Instance event codes consumed by ResidencyMachine.
const (
	EventInstanceCreated       = "INSTANCE_CREATED"
	EventInstanceStateChanged  = "INSTANCE_STATE_CHANGED"
	EventInstanceStatusUpdated = "INSTANCE_STATUS_UPDATED"
	EventInstanceSleepResult   = "INSTANCE_SLEEP_RESULT"
	EventInstanceRemoved       = "INSTANCE_REMOVED"
)

// ResidencyEvent is one state, sleep, or removal event, decoded.
type ResidencyEvent struct {
	ID     uint
	Code   string
	At     time.Time
	State  string
	Phase  string
	Level  int
	Result string
	NodeID uint
	GPUs   []int
}

// ResidencyMachine tracks an instance's card-holding residency state as its
// events arrive.
type ResidencyMachine struct {
	alive        bool
	state, phase string
	level        int
}

// InitFromRow seeds the machine from a live instance's row when no events exist.
func (m *ResidencyMachine) InitFromRow(state, phase string, level int) {
	*m = ResidencyMachine{alive: true, state: state, phase: phase, level: level}
}

// Apply moves the machine by one event.
func (m *ResidencyMachine) Apply(ev ResidencyEvent) {
	switch ev.Code {
	case EventInstanceCreated:
		*m = ResidencyMachine{alive: true, state: ev.State}
	case EventInstanceStatusUpdated, EventInstanceStateChanged:
		m.alive, m.state, m.phase = true, ev.State, ev.Phase
	case EventInstanceSleepResult:
		// A rolled-back order leaves the level where it was.
		if ev.Result == "applied" {
			m.level = ev.Level
		}
	case EventInstanceRemoved:
		m.alive = false
	}
}

// LabelDetail returns what the instance is doing, its sleep level, and whether
// it currently holds cards.
func (m *ResidencyMachine) LabelDetail() (ResidencyState, int, bool) {
	if !m.alive {
		return "", 0, false
	}
	switch m.state {
	case proto.InstPending, proto.InstPulling, proto.InstStarting, proto.InstOptimizing:
		return ResidencyStarting, 0, true
	case proto.InstRunning, proto.InstDraining:
		if m.phase == proto.PhaseSleep {
			return ResidencySwitching, 0, true
		}
		if m.level > 0 {
			return ResidencyAsleep, m.level, true
		}
		return ResidencyAwake, 0, true
	case proto.InstFailed:
		// A failed sleep keeps its full claim until the agent confirms the
		// engine is gone.
		if m.phase == proto.PhaseSleep {
			return ResidencySwitching, 0, true
		}
	}
	return "", 0, false
}

// Label is what the instance is doing, ok false while it holds no card.
func (m *ResidencyMachine) Label() (ResidencyState, bool) {
	state, _, ok := m.LabelDetail()
	return state, ok
}

// ObservedEvent is an event the scheduling activity counts, handed over once
// written or replayed from the event log.
type ObservedEvent struct {
	ID           uint
	At           time.Time
	DeploymentID uint
	InstanceUUID string
	// Reason and Counted: the reason the activity counts it under.
	Reason  ActivityReason
	Counted bool
	// Yield: a deployment gave its cards up (IsYield), for ForDeployment
	// when that names one; Wake: the platform woke it (IsAutoWake).
	Yield, Wake   bool
	ForDeployment uint
	// Cards are the cards it concerns (eventCards).
	Cards []EventCard
	// Residency is a state, sleep or removal event of an instance, decoded:
	// what says whether the instance is awake and holds cards.
	Residency *ResidencyEvent
}

// ActivityReplay describes a replay of historical scheduling and residency events.
type ActivityReplay struct {
	Since     time.Time
	Until     time.Time // optional upper bound for residency queries; zero means now
	ThroughID uint
	// Scheduling takes a page of scheduling events, in id order.
	Scheduling func([]ObservedEvent)
	// Residency takes the state, sleep and removal events of a group of
	// deployments' instances, in the order they happened: the newest before
	// Since (dated Since) and those after it. An instance no event describes
	// is given its row's state, dated when it began to count.
	Residency func([]ObservedEvent)
}

// ResidencySwitches counts how often a deployment changed places on its cards.
type ResidencySwitches struct {
	// Yielded: it was put to sleep to make room for another deployment
	// (IsYield).
	Yielded int
	// YieldedTo: another deployment was put to sleep for it.
	YieldedTo int
	// Wakes: the platform woke it (a request, a resume, a schedule).
	Wakes int
}

// TookPartInYields says the deployment gave its cards up or was given another's.
func (c ResidencySwitches) TookPartInYields() bool { return c.Yielded > 0 || c.YieldedTo > 0 }

// ResidencyDeployment is what the timeline and sharing stats name a deployment by.
type ResidencyDeployment struct {
	ID   uint
	Name string
	// Yield is its yield policy; empty for a deleted deployment, whose policy
	// is not kept.
	Yield string
	// Deleted: it no longer exists, and Name is the one it left behind.
	Deleted bool
	// Since is when it was created (zero for a deleted one, whose creation is
	// not kept); Until is when it was deleted (zero while it exists, and for a
	// deployment deleted before deletions were recorded).
	Since, Until time.Time
}

// DeploymentActivity is a deployment's figures over a window.
type DeploymentActivity struct {
	ResidencySwitches
	// AwakeMS is how long at least one of its instances was awake.
	AwakeMS int64
	// HeldFrom and HeldTo span the time its instances held cards in the
	// window, in any state; zero when they held none.
	HeldFrom, HeldTo time.Time
}

// SharingFigures is what a row of the stats of the deployments that share
// cards counts for one, over the fleet or on some nodes: its switches, how
// long at least one of its instances was awake and how long it was present.
type SharingFigures struct {
	ResidencySwitches
	AwakeMS, PresentMS int64
}

// LiveCards is the GPUs one live instance of a deployment holds on its node.
type LiveCards struct {
	DeploymentID uint
	NodeID       uint
	GPUs         []int
}

// NodeRef names a node: its UUID and display name.
type NodeRef struct {
	UUID string
	Name string
}

// ListedInSharing says a deployment has a row in the stats of the
// deployments that share cards: one that exists and yields at all (any
// policy but never), or a deleted one that gave its cards up or was given
// another's over the window (its policy is not kept, so what it did is what
// says it shared).
func ListedInSharing(info ResidencyDeployment, c ResidencySwitches) bool {
	if info.Deleted {
		return c.TookPartInYields()
	}
	return info.Yield != yieldpolicy.Never
}

// Presence is the part of [from, now] a deployment existed in: from its
// creation, or from when its instances first held cards (seenFrom) when that
// is earlier (a deleted deployment's creation is not kept), to its deletion,
// or to when its instances last held cards (seenTo) when that is not known,
// and to now while it exists. It is the one definition the sharing stats and
// the activity's hour rows use.
func Presence(info ResidencyDeployment, seenFrom, seenTo, from, now time.Time) (start, end time.Time) {
	start, end = seenFrom, now
	if !info.Since.IsZero() && info.Since.Before(start) {
		start = info.Since
	}
	if start.Before(from) {
		start = from
	}
	if info.Deleted {
		end = seenTo
		if !info.Until.IsZero() && info.Until.Before(now) {
			end = info.Until
		}
	}
	return start, end
}

// SchedulingHour is one hour of scheduling activity, written whole.
type SchedulingHour struct {
	HourMS      int64
	Reasons     map[string]int64
	Cards       []SchedulingCard
	Deployments []SchedulingDeployment
}

// SchedulingCard is a card's switches over a bucket or range.
type SchedulingCard struct {
	NodeUUID string
	GPU      int
	Switches int64
}

// SchedulingDeployment is a deployment's scheduling figures over a bucket or range.
type SchedulingDeployment struct {
	DeploymentID   uint
	AwakeSeconds   int64
	PresentSeconds int64
	Yielded        int64
	YieldedTo      int64
	Wakes          int64
}

// SchedulingReasonRow is one bucket's events of one reason.
type SchedulingReasonRow struct {
	Bucket int64
	Reason string
	Events int64
}

// SharingReads is what the stats of the deployments that share cards read:
// which deployments share now, what names them, and where the listed ones'
// instances are.
type SharingReads interface {
	SharedDeploymentIDs() ([]uint, error)
	ResidencyDeployments(ids []uint) (map[uint]ResidencyDeployment, error)
	LiveCardsOf(deploymentIDs []uint) ([]LiveCards, error)
	NodeRefsByID(ids []uint) (map[uint]NodeRef, error)
}

// Store is the persistence surface schedactivity needs for reads, replay,
// hourly flush, and historical recomputation.
type Store interface {
	SharingReads

	StatsRollupState(ctx context.Context) (RollupState, error)
	SchedulingReasons(ctx context.Context, r StatsRange) ([]SchedulingReasonRow, error)
	SchedulingCards(ctx context.Context, r StatsRange) ([]SchedulingCard, error)
	NodeDisplayNames(uuids []string) (map[string]string, error)

	LastEventID() (uint, error)
	LastEventIDBefore(until time.Time) (uint, error)
	OldestEventTime() (time.Time, bool, error)
	EventRetentionCutoffHour(ctx context.Context, now time.Time) (time.Time, error)
	ReplaySchedulingActivity(r ActivityReplay, now time.Time) error
	ReplaceSchedulingHours(ctx context.Context, hours []SchedulingHour) error
	InstanceUUIDs() (map[string]bool, error)
	MarkSchedRecomputeDone(ctx context.Context) error
	RollupSchedulingDay(ctx context.Context, day rollup.Day, loc *time.Location) error
}
