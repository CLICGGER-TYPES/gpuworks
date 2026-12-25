package automation

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"time"
)

// Timeline event codes the automation records on a deployment. Their params
// always carry "trigger": "schedule" (with "schedule_id"), "wake_waiting", or
// one of the residency arbiter's (TriggerRequest and the others).
const (
	EventAutoSleep            = "AUTO_SLEEP"
	EventAutoWake             = "AUTO_WAKE"
	EventAutoScale            = "AUTO_SCALE"
	EventWakeWaiting          = "WAKE_WAITING"
	EventWakeWaitTimeout      = "WAKE_WAIT_TIMEOUT"
	EventScheduleActionFailed = "SCHEDULE_ACTION_FAILED"
	// EventYieldedForWake is on the deployment an operator's yielding wake
	// put to sleep: params name the deployment woken and the level.
	EventYieldedForWake = "YIELDED_FOR_WAKE"
	// EventResidencyOverlap is on the holder of a card found charged more
	// than it holds with another sharing deployment awake on it: params name
	// the other (for_deployment), the node (node_id), the card (gpu) and
	// the holder's instances there.
	EventResidencyOverlap = "RESIDENCY_OVERLAP"
)

// Triggers say why the automation acted; TriggerOperator is a wait an
// operator asked for.
const (
	TriggerOperator    = "operator"
	TriggerSchedule    = "schedule"
	TriggerWakeWaiting = "wake_waiting"
)

// LevelAuto is the sleep level of an order that leaves the choice of L1 or L2
// to the platform: L1, and L2 where the host cannot hold the weights.
const LevelAuto = 0

// WaitingWake is a deployment's instances whose wake waits for room.
type WaitingWake struct {
	DeploymentID uint
	Instances    []string
	Since        time.Time
}

// WakeResult is what a wake order did: the instances it woke and those whose
// GPUs could not take them back, which now wait for room.
type WakeResult struct {
	Woken   []string
	Waiting []string
}

// Source is what the automation reads.
type Source interface {
	Schedules() ([]Schedule, error)
	WaitingWakes() ([]WaitingWake, error)
	// PendingScheduledSleeps reads back claimed sleep occurrences within
	// catchUp that left waking replicas unslept in an earlier term, derived
	// from the deployments' AUTO_SLEEP / schedule events and current
	// instances (GWKS-1041).
	PendingScheduledSleeps(schedules []Schedule, now time.Time, catchUp time.Duration) ([]PendingScheduledSleep, error)
}

// Actions is how the automation acts: the same orders an operator gives,
// each taking the lifecycle order lock.
type Actions interface {
	// Sleep puts the deployment's awake instances to sleep at level
	// (LevelAuto: the platform's choice), or the named ones when instances
	// is not nil. A held sleep (a schedule's) is not woken by a request; one
	// the platform chose is. The order is written with its AUTO_SLEEP entry
	// (record, plus the instances slept when named or partial) in one
	// transaction. An instance whose wake has not landed is held back and the
	// others sleep (SleepResult); with every one held back it is refused with
	// ErrWakeLanding.
	Sleep(deploymentID uint, level int, held bool, instances []string, record map[string]any) (SleepResult, error)
	// Wake wakes the deployment's sleepers that fit and leaves the rest
	// waiting for room. A held wake (a schedule's) wakes every sleeper and
	// lifts their holds; one a request or a resume drives wakes only the
	// sleepers a request wakes (store.Deployment.WakesOnRequest), and an
	// operator's or a schedule's sleepers stay asleep. The order is written
	// with its AUTO_WAKE entry, record and the instances woken, in one
	// transaction: a sleep's guard reads when the wake was ordered from it.
	Wake(deploymentID uint, held bool, record map[string]any) (WakeResult, error)
	// WakeWaiting wakes the named waiting instances that fit now, written
	// with their AUTO_WAKE entry as Wake is.
	WakeWaiting(deploymentID uint, instances []string, record map[string]any) ([]string, error)
	// EndWaiting gives up the named instances' wait.
	EndWaiting(deploymentID uint, instances []string) error
	// ScaleReplicas sets the deployment's replica count; of a PD deployment,
	// the count of one role (role is empty for any other).
	ScaleReplicas(deploymentID uint, role string, replicas int) error
	// ClaimOccurrence records that a schedule's occurrence at at is being
	// handled, before it is carried out, and reports whether this call made
	// the claim. A claim never moves back: an occurrence one evaluator
	// claimed (another member's, after a leader change mid-action, or a late
	// evaluation) is not claimed again, so it is carried out at most once.
	ClaimOccurrence(scheduleID uint, at time.Time) (bool, error)
	// Record adds an event to the deployment's timeline.
	Record(deploymentID uint, code string, params map[string]any)
}

// Defaults for the evaluator.
const (
	DefaultInterval = 10 * time.Second
	// DefaultCatchUp is how old an occurrence missed while the server was
	// down may be and still run when it starts.
	DefaultCatchUp = 12 * time.Hour
	// DefaultWakeWaitLimit is how long a wake waits for room before it gives
	// up.
	DefaultWakeWaitLimit = 30 * time.Minute
	// DefaultNudgeSettle gathers the nudges of a burst of changes - a fleet
	// redeploying sends one per instance write - into one look at the
	// waiting wakes.
	DefaultNudgeSettle = 2 * time.Second
)

// Evaluator carries out schedules and waiting wakes on a tick, and the
// residency arbiter's yields when they fall due.
type Evaluator struct {
	source   Source
	actions  Actions
	log      *slog.Logger
	now      func() time.Time
	interval time.Duration
	catchUp  time.Duration
	waitMax  time.Duration
	settle   time.Duration
	// started is when the evaluator began watching: a deployment is not idle
	// before it has been watched for its whole idle period, since the
	// gateway's request clock starts with the server.
	started time.Time
	// termIdleGrace guards a cluster member's new leadership term against
	// treating instances as idle before the term has observed a full idle
	// window of its own (ADR 0096, ADR 0109 decision 2).
	termIdleGrace bool
	wake          chan struct{}
	// res is the residency arbiter, nil when off (WithResidency).
	res *residencyState
	// limits is the server's limit, nil when nothing limits it
	// (WithLimits).
	limits Limits
	// sleepsAwaiting are the schedules' sleeps carried out but for the
	// instances whose wake had not landed (sleepsLanding), by schedule.
	// sleepsRestored says the term has already reconstructed any pending
	// scheduled sleeps left by an earlier term from the event log.
	sleepsAwaiting map[uint]awaitingSleep
	sleepsRestored bool
}

// New returns an evaluator. log may be nil.
func New(source Source, actions Actions, log *slog.Logger) *Evaluator {
	if log == nil {
		log = slog.Default()
	}
	return &Evaluator{
		source: source, actions: actions, log: log, now: time.Now,
		interval: DefaultInterval, catchUp: DefaultCatchUp, waitMax: DefaultWakeWaitLimit,
		settle: DefaultNudgeSettle, wake: make(chan struct{}, 1),
	}
}

// Nudge asks for a look at the waiting wakes soon, since one may fit once
// another instance sleeps or goes. Schedules keep to the tick: a change
// elsewhere does not make one due.
func (e *Evaluator) Nudge() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// Run evaluates on every tick, and looks at the waiting wakes once per
// settle period while nudges arrive, until ctx ends. What the term set on
// this member's gateway and no one else can undo ends with it (endTerm).
func (e *Evaluator) Run(ctx context.Context) {
	defer e.endTerm()
	e.started = e.now()
	ticker := time.NewTicker(e.interval)
	defer ticker.Stop()
	var settled, demanded <-chan time.Time
	// due fires when the residency arbiter's next yield falls due (an idle
	// time or a turn ending, a drain running out): one timer, re-armed after
	// every look.
	due := time.NewTimer(time.Hour)
	defer due.Stop()
	rearm := func() {
		if !due.Stop() {
			select {
			case <-due.C:
			default:
			}
		}
		if after, ok := e.residencyDue(); ok {
			due.Reset(after)
		}
	}
	e.Tick()
	rearm()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.Tick()
			rearm()
		case <-due.C:
			e.due(e.now())
			rearm()
		case <-e.wake:
			if settled == nil {
				settled = time.After(e.settle)
			}
		case <-e.demandChan():
			if demanded == nil {
				demanded = time.After(DefaultDemandSettle)
			}
		case <-demanded:
			demanded = nil
			e.residency(e.now())
			rearm()
		case <-settled:
			settled = nil
			now := e.now()
			e.waitingWakes(now)
			e.residency(now)
			rearm()
		}
	}
}

// Tick runs one evaluation: waiting wakes first (they free nothing and only
// take room that is there), then the residency arbiter, then schedules.
func (e *Evaluator) Tick() {
	now := e.now()
	if e.started.IsZero() {
		e.started = now
	}
	e.waitingWakes(now)
	e.residency(now)
	e.settleOverlaps(now, true)
	e.schedules(now)
}

func (e *Evaluator) waitingWakes(now time.Time) { e.waitingWakesOf(now, nil) }

// waitingWakesOf looks at the waiting wakes of the deployments only names,
// or at every one when only is nil.
func (e *Evaluator) waitingWakesOf(now time.Time, only map[uint]bool) {
	waits, err := e.source.WaitingWakes()
	if err != nil {
		e.log.Warn("automation: read waiting wakes", "err", err)
		return
	}
	for _, w := range waits {
		if only != nil && !only[w.DeploymentID] {
			continue
		}
		if now.Sub(w.Since) >= e.waitMax {
			if err := e.actions.EndWaiting(w.DeploymentID, w.Instances); err != nil {
				e.log.Warn("automation: end a wake's wait", "deployment", w.DeploymentID, "err", err)
				continue
			}
			e.actions.Record(w.DeploymentID, EventWakeWaitTimeout, map[string]any{
				"trigger": TriggerWakeWaiting, "instances": w.Instances, "waited_sec": int(now.Sub(w.Since).Seconds()),
			})
			continue
		}
		trigger := TriggerWakeWaiting
		if e.res != nil {
			if why, ok := e.res.wakeTrigger[w.DeploymentID]; ok {
				trigger = why
			}
		}
		woken, err := e.actions.WakeWaiting(w.DeploymentID, w.Instances, map[string]any{"trigger": trigger})
		if err != nil {
			e.log.Warn("automation: wake waiting instances", "deployment", w.DeploymentID, "err", err)
			continue
		}
		if len(woken) > 0 && e.res != nil {
			delete(e.res.wakeTrigger, w.DeploymentID)
			e.res.awakeAt[w.DeploymentID] = now
			delete(e.res.preempted, w.DeploymentID)
		}
	}
}

func (e *Evaluator) schedules(now time.Time) {
	schedules, err := e.source.Schedules()
	if err != nil {
		e.log.Warn("automation: read schedules", "err", err)
		return
	}
	type due struct {
		schedule Schedule
		at       time.Time
	}
	var run []due
	e.restorePendingScheduledSleeps(now, schedules)
	e.sleepsLanding(now, schedules)
	for _, s := range schedules {
		at, ok, stale := s.due(now, e.catchUp)
		if !ok {
			continue
		}
		if stale {
			if _, err := e.actions.ClaimOccurrence(s.ID, at); err != nil {
				e.log.Warn("automation: mark a stale occurrence", "schedule", s.ID, "err", err)
			}
			continue
		}
		run = append(run, due{s, at})
	}
	// Oldest first: when two orders of one deployment are both due (a server
	// that was down across both), the newer one is applied last and stands.
	sort.SliceStable(run, func(a, b int) bool { return run[a].at.Before(run[b].at) })
	for _, d := range run {
		e.fire(d.schedule, d.at)
	}
}

// fire claims one occurrence and, when the claim is this evaluator's, carries
// it out. The claim comes first and stands whatever the outcome: a failed
// order is recorded and not retried, so an order that cannot be carried out
// (say, a deployment that cannot sleep) does not repeat every tick, and an
// occurrence whose order was cut short (the leader stopped mid-action) is not
// carried out a second time by the next leader. An occurrence whose claim
// cannot be written is not carried out; the next tick tries again.
func (e *Evaluator) fire(s Schedule, at time.Time) {
	claimed, err := e.actions.ClaimOccurrence(s.ID, at)
	if err != nil {
		e.log.Warn("automation: claim an occurrence", "schedule", s.ID, "err", err)
		return
	}
	if !claimed {
		return
	}
	e.carry(s, at)
}

// carry carries out a claimed occurrence and records what it did.
func (e *Evaluator) carry(s Schedule, at time.Time) {
	var err error
	params := map[string]any{"trigger": TriggerSchedule, "schedule_id": s.ID, "scheduled_at": at.UTC().Format(time.RFC3339)}
	if e.skip(s, params) {
		return
	}
	switch s.Action {
	case "sleep":
		params["level"] = s.SleepLevel
		err = e.sleepScheduled(s, at, nil, params)
	case "wake":
		var result WakeResult
		if result, err = e.actions.Wake(s.DeploymentID, true, copyParams(params)); err == nil {
			if len(result.Waiting) > 0 {
				waiting := copyParams(params)
				waiting["instances"] = result.Waiting
				e.actions.Record(s.DeploymentID, EventWakeWaiting, waiting)
			}
		}
	case "replicas":
		err = e.actions.ScaleReplicas(s.DeploymentID, s.Role, s.Replicas)
		if errors.Is(err, ErrOrderOvertaken) {
			// Judged again as the other write left the deployment, once: an
			// order that lowered the count may raise it now.
			if e.skip(s, params) {
				return
			}
			err = e.actions.ScaleReplicas(s.DeploymentID, s.Role, s.Replicas)
		}
		params["replicas"] = s.Replicas
		if s.Role != "" {
			params["role"] = s.Role
		}
		if err == nil {
			e.actions.Record(s.DeploymentID, EventAutoScale, params)
		}
	default:
		return
	}
	e.carried(s, params, err)
}

// skip records schedule s's order as skipped when the server's limit refuses
// it now, and reports whether it did. params are those of its occurrence.
func (e *Evaluator) skip(s Schedule, params map[string]any) bool {
	code, refused := e.skipped(s)
	if !refused {
		return false
	}
	skipped := copyParams(params)
	skipped["action"] = s.Action
	skipped["reason_code"] = code
	e.actions.Record(s.DeploymentID, EventScheduleActionSkipped, skipped)
	return true
}

// carried records a scheduled order that failed; one cut short by a new
// leadership term is only logged.
func (e *Evaluator) carried(s Schedule, params map[string]any, err error) {
	if errors.Is(err, ErrOrderCut) {
		e.log.Warn("automation: scheduled order cut short by a new leadership term", "schedule", s.ID, "deployment", s.DeploymentID, "action", s.Action, "err", err)
		return
	}
	if err != nil {
		failed := copyParams(params)
		failed["action"] = s.Action
		failed["reason"] = err.Error()
		if code, ok := codeOf(err); ok {
			failed["reason_code"] = code
		}
		e.actions.Record(s.DeploymentID, EventScheduleActionFailed, failed)
		e.log.Warn("automation: scheduled order failed", "schedule", s.ID, "deployment", s.DeploymentID, "action", s.Action, "err", err)
	}
}

func copyParams(in map[string]any) map[string]any {
	out := make(map[string]any, len(in)+2)
	for k, v := range in {
		out[k] = v
	}
	return out
}

// ErrOrderOvertaken is the error of a replica order whose deployment another
// write changed between the order's read and its write: nothing of the order
// was written.
var ErrOrderOvertaken = errors.New("the deployment changed while the order was carried out")

// ErrOrderCut is the error of an order the leadership term could no longer
// carry out because another member's term has begun (the scheduling
// generation it began with is no longer current). Like an order cut short
// when the leader stops, it is neither recorded as failed nor carried out
// again: the occurrence was claimed, and the member that leads now places
// what the deployment then asks for.
var ErrOrderCut = errors.New("the order was cut short: another member's leadership term has begun")

// ErrWakeLanding is the error of a sleep refused because a wake ordered for
// the instances has not landed (SLEEP_WAKE_IN_FLIGHT): not a failure, the
// sender tries again once the wake lands.
var ErrWakeLanding = errors.New("a wake ordered for the instances has not landed")

// coded is an error with a stable product code (messages.ProductError).
type coded interface{ Code() string }

// codeOf is the first product code in err's tree, also one an order's own
// sentinel is wrapped beside (ErrOrderOvertaken).
func codeOf(err error) (string, bool) {
	var c coded
	if !errors.As(err, &c) || c.Code() == "" {
		return "", false
	}
	return c.Code(), true
}
