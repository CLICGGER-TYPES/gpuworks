//go:build linux && dqlite

package app

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

// inferenceRoleObservation is the last leadership edge the controller saw.
// The proxy reads it when a new inference request starts.
type inferenceRoleObservation struct {
	mu      sync.Mutex
	seen    bool
	leader  bool
	changed bool
}

// leaderSupervisorWake wakes runLeaderController immediately when another
// observer (such as memberForward) sees this member lose leadership.
type leaderSupervisorWake struct {
	once sync.Once
	ch   chan struct{}
}

func (w *leaderSupervisorWake) Wake() <-chan struct{} {
	if w == nil {
		return nil
	}
	w.once.Do(func() { w.ch = make(chan struct{}, 1) })
	return w.ch
}

func (w *leaderSupervisorWake) Signal() {
	if w == nil {
		return
	}
	w.Wake()
	select {
	case w.ch <- struct{}{}:
	default:
	}
}

// Role observation controls lifetime only. Store scheduling transactions still
// constrain commits; observing a leader is neither a quorum grant nor an RPC fence.
//
// The supervisor is the one owner of whether the controller runs: while this
// member leads and grace holds no proof-expiry window
// (closed_business_grace.go); nil grace has none. A member whose own database
// node has lost its leader, as readyz judges it, does not lead
// (nodeLossEndsTerm).
func (a *App) runLeaderController(ctx context.Context, grace *proofGrace, run func(context.Context)) {
	tier := cluster.ProcessStorageTier()
	timing := leaderTermTiming(tier)
	hold := cluster.NodeLeaderHold(tier)
	leads := nodeLossEndsTerm(a.store.DatabaseNodeLeader, hold, time.Now, a.store.LocalSchedulingLeader)
	superviseTerms(ctx, a.inferenceRoleHeld(), grace.leadsUnlessHeld(leads), run, a.log, timing, func(leader bool) error {
		if leader {
			if err := a.store.BeginSchedulingLeadership(ctx); err != nil {
				return err
			}
			a.noteInferenceRole(true)
			return nil
		}
		logNodeLoss(a.log, a.store.DatabaseNodeLeader(), time.Now(), hold)
		a.eventStreams.notifyLost()
		a.noteInferenceRole(false)
		return a.store.NoteSchedulingLeadership(ctx, false)
	}, a.restoredSchedulingOpen, grace.Wake(), a.leaderWake.Wake())
}

// currentInferenceRole returns the process-wide leadership observation shared
// with the closed member runtime when this App is a cluster member or business
// generation, falling back to the App's own field for standalone instances.
func (a *App) currentInferenceRole() *inferenceRoleObservation {
	if rt, ok := a.ha.(*memberRuntime); ok && rt != nil && rt.inferenceRole != nil {
		return rt.inferenceRole
	}
	return &a.inferenceRole
}

func (a *App) noteInferenceRole(leader bool) {
	role := a.currentInferenceRole()
	role.mu.Lock()
	defer role.mu.Unlock()
	if role.seen && role.leader != leader {
		role.changed = true
	}
	role.seen = true
	role.leader = leader
}

// inferenceRoleHeld reports that this process last recorded itself as the
// database leader: an earlier controller ended without losing the role.
func (a *App) inferenceRoleHeld() bool {
	role := a.currentInferenceRole()
	role.mu.Lock()
	defer role.mu.Unlock()
	return role.seen && role.leader
}

func (a *App) inferenceDatabaseRoleChanged(context.Context) bool {
	role := a.currentInferenceRole()
	role.mu.Lock()
	defer role.mu.Unlock()
	changed := role.changed
	role.changed = false
	return changed
}

// leaderFreshness is how long after the start of the last observation that
// named this member an observation that got no answer still leaves the term
// running (ADR 0109 decision 2: the role is lost when it is no longer fresh,
// not on the first failed look). Both are timed from when the observation
// began, as decision 2's ObservedAt is, so one observation that runs to its
// timeout during a storage stall began within the period and keeps the term;
// the next one, begun after it, decides. An answer, whichever member it
// names, is taken at once: (false, nil) ends the term with no tolerance,
// which is how a caller that must stop leading now (a held role) says so.
const leaderFreshness = 3 * time.Second

// termObservation bounds one observation of the role.
const termObservation = 2 * time.Second

// leaderTermTiming is the supervision's timing on tier: the freshness
// period, the observation timeout and the drain limit are the values above
// stretched with the tier's latency (storagetier.Tier.Stretch, as every
// timing of ADR 0109 decision 2 is), so a tier that elects later is given
// proportionally longer; standard and slow-storage keep them as written.
// The observations keep their one-second pace.
func leaderTermTiming(tier storagetier.Tier) termTiming {
	return termTiming{
		interval:    time.Second,
		observation: tier.Stretch(termObservation),
		tolerance:   tier.Stretch(leaderFreshness),
		drainLimit:  termDrainLimitFor(tier),
	}
}

// leaderTermOverlap is how long after a term begins the previous leader's
// term may still act: until it notices the loss (the freshness period) and
// its drain limit passes, both stretched with the tier.
func leaderTermOverlap() time.Duration {
	timing := leaderTermTiming(cluster.ProcessStorageTier())
	return timing.tolerance + timing.drainLimit
}

// termTiming is how a supervisor looks at the role and how long it waits.
// A zero tolerance makes every failed observation a loss; a zero drainLimit
// waits for a lost term however long it takes.
type termTiming struct {
	interval, observation time.Duration
	tolerance             time.Duration
	drainLimit            time.Duration
}

func superviseController(ctx context.Context, observe func(context.Context) (bool, error), run func(context.Context), log *slog.Logger, interval, observationTimeout time.Duration, onRole func(bool) error, schedulingOpen func() bool) {
	superviseControllerFrom(ctx, false, observe, run, log, interval, observationTimeout, onRole, schedulingOpen, nil)
}

// superviseControllerFrom is superviseController for a supervisor that
// replaces an earlier one in the same process. held says the earlier one
// ended while this member still had the role, so no loss was journaled; the
// first start is then journaled as a restart. The restart line contains the
// start line, so a reader that looks for the start line still sees the role.
func superviseControllerFrom(ctx context.Context, held bool, observe func(context.Context) (bool, error), run func(context.Context), log *slog.Logger, interval, observationTimeout time.Duration, onRole func(bool) error, schedulingOpen func() bool, wake <-chan struct{}) {
	superviseTerms(ctx, held, observe, run, log, termTiming{interval: interval, observation: observationTimeout}, onRole, schedulingOpen, wake)
}

// superviseTerms runs one leadership term at a time with run: a term starts
// once an observation names this member and onRole(true) commits, and ends
// on a loss, cancelled and waited for (within the drain limit) before
// onRole(false) records it. A failed observation is a loss only when it
// began later than the tolerance after the start of the last one that named
// this member; an answer that does not name it is a loss at once. No term
// starts while an earlier one is still returning, so one process never runs
// two; Run's end waits for every term however long it takes.
//
// wake, when it fires, makes the supervisor observe again before the interval
// ends; nil waits out the interval.
func superviseTerms(ctx context.Context, held bool, observe func(context.Context) (bool, error), run func(context.Context), log *slog.Logger, timing termTiming, onRole func(bool) error, schedulingOpen func() bool, wakes ...<-chan struct{}) {
	var wake, wakeAlt <-chan struct{}
	if len(wakes) > 0 {
		wake = wakes[0]
	}
	if len(wakes) > 1 {
		wakeAlt = wakes[1]
	}
	var cancel context.CancelFunc
	var done <-chan struct{}
	// lingering is a lost term that outlived the drain limit; waitLogged
	// says the wait for it was logged once.
	var lingering <-chan struct{}
	var waitLogged bool
	// named is when the last observation that named this member began; a
	// role the earlier supervisor held counts as named now.
	var named time.Time
	if held {
		named = time.Now()
	}
	defer func() {
		if cancel != nil {
			// The supervisor ends with its business generation (withdrawn,
			// or the process stopping) while its term runs. The journal
			// says the term ended, so it does not end on a start that no
			// longer holds. It is not the loss line: the role may still be
			// this member's, and the next generation's supervisor decides.
			log.Info("stopping controller with its business generation")
			cancel()
			<-done
		}
		if lingering != nil {
			<-lingering
		}
	}()
	drain := func() {
		cancel()
		if timing.drainLimit <= 0 {
			<-done
		} else {
			limit := time.NewTimer(timing.drainLimit)
			select {
			case <-done:
			case <-limit.C:
				log.Warn("leader-only workers still stopping after the drain limit; the loss is recorded now", "limit", timing.drainLimit)
				lingering = done
			}
			limit.Stop()
		}
		cancel, done = nil, nil
	}
	for ctx.Err() == nil {
		began := time.Now()
		observation, finish := context.WithTimeout(ctx, timing.observation)
		local, err := observe(observation)
		if err == nil {
			err = observation.Err()
		}
		finish()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Debug("observe local scheduling role", "err", err)
		} else if local {
			named = began
		}
		// No answer, from an observation begun within the tolerance, keeps
		// the role as last named.
		tolerated := err != nil && timing.tolerance > 0 && !named.IsZero() && began.Sub(named) < timing.tolerance
		switch {
		case (!local || err != nil) && !tolerated:
			// A role the earlier supervisor still held is lost here too, and
			// is journaled and recorded the same way although no controller
			// of this supervisor is running.
			if cancel != nil || held {
				held = false
				named = time.Time{}
				if err != nil {
					log.Info("stopping controller after local scheduling role lost", "reason", "observation_failed", "err", err)
				} else {
					log.Info("stopping controller after local scheduling role lost", "reason", "not_leader")
				}
				if cancel != nil {
					drain()
				}
				if onRole != nil {
					if err := onRole(false); err != nil {
						// Bounded: the role could not be observed and the
						// advance did not reach the database in time. This
						// member stays fenced; the next leader advances.
						log.Info("record scheduling leadership loss", "err", err)
					}
				}
				// Do not reuse a role observed before the old work finished draining.
				continue
			}
		case err == nil && local && cancel == nil && openScheduling(schedulingOpen):
			if lingering != nil {
				select {
				case <-lingering:
					lingering, waitLogged = nil, false
				default:
					if !waitLogged {
						waitLogged = true
						log.Info("not starting a term while the previous one is still stopping")
					}
				}
			}
			if lingering != nil {
				break
			}
			ready := true
			if onRole != nil {
				if err := onRole(true); err != nil {
					log.Debug("commit scheduling leadership", "err", err)
					ready = false
				}
			}
			if ready {
				child, stop := context.WithCancel(ctx)
				completed := make(chan struct{})
				cancel, done = stop, completed
				go func() { defer close(completed); run(child) }()
				if held {
					held = false
					log.Info("restarting controller on local database leader")
				} else {
					log.Info("starting controller on local database leader")
				}
			}
		}
		timer := time.NewTimer(timing.interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-done:
			if ctx.Err() != nil {
				// The term returned because the supervisor's context ended;
				// the deferred cleanup journals it with its generation.
				timer.Stop()
				return
			}
			// Unexpected controller exit is retried only after a fresh observation.
			cancel()
			cancel, done = nil, nil
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			case <-wake:
			case <-wakeAlt:
			}
		case <-timer.C:
		case <-wake:
		case <-wakeAlt:
		}
		timer.Stop()
	}
}

// openScheduling treats a missing gate as ordinary leadership.
func openScheduling(schedulingOpen func() bool) bool {
	if schedulingOpen == nil {
		return true
	}
	return schedulingOpen()
}

// schedulingAllowed keeps scheduling closed during disaster recovery until the
// old member is isolated. A cluster id change is not isolation. A nil recovery
// is ordinary leadership and is not a restore.
func schedulingAllowed(recovery func() *DisasterRecovery) bool {
	if recovery == nil {
		return true
	}
	state := recovery()
	if state == nil {
		return true
	}
	if !state.Isolated {
		return false
	}
	resumed, err := ResumeRecoveryScheduling(*state)
	if err != nil || !resumed.Scheduling {
		return false
	}
	*state = resumed
	return true
}
