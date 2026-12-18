package controller

import (
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// DrainProbe reports how much work an instance still holds at the gateway:
// requests it answers and, for a prefill instance, KV it keeps for a decoder
// that has not pulled it yet. The app wires the gateway in
// (SetInstanceViews); without one, draining waits only for the minimum below.
type DrainProbe interface {
	InFlight(instanceUUID string) int
}

// Draining bounds. The gateway stops routing new work to a draining instance
// as soon as its route table rebuilds; drainMin covers that rebuild. drainMax
// bounds the wait for a request that never finishes.
const (
	drainMin  = 3 * time.Second
	drainMax  = 5 * time.Minute
	drainPoll = 2 * time.Second
	// DefaultTermDrainIdleWindow is how long a new leadership term of a
	// cluster member waits from its start (Controller.watchingSince) before
	// treating zero gateway in-flight work as idle for draining instances:
	// streams started on the previous leader may still run on its retired
	// data lane (ADR 0096, ADR 0109 decision 2).
	DefaultTermDrainIdleWindow = 60 * time.Second
)

// WithTermDrainIdleWindow wraps probe so a draining instance is not treated
// as idle until window has elapsed since the controller's leadership term
// began. A nil probe or non-positive window returns probe unchanged.
func WithTermDrainIdleWindow(probe DrainProbe, window time.Duration) DrainProbe {
	if probe == nil || window <= 0 {
		return probe
	}
	return termDrainProbe{DrainProbe: probe, window: window}
}

type termDrainProbe struct {
	DrainProbe
	window time.Duration
}

func (p termDrainProbe) termDrainIdleWindow() time.Duration { return p.window }

func (c *Controller) inTermDrainIdleWindow(now time.Time) bool {
	if c.watchingSince.IsZero() {
		return false
	}
	tp, ok := c.views.drain.(interface{ termDrainIdleWindow() time.Duration })
	if !ok {
		return false
	}
	window := tp.termDrainIdleWindow()
	return window > 0 && now.Sub(c.watchingSince) < window
}

// drainedUnits returns the draining instances that may be removed now: those
// that have drained for at least drainMin and hold no work, or have drained
// for drainMax. The first time an instance is seen draining only starts its
// clock. The clock lives in memory: after a server restart the wait starts
// over, which only lengthens it.
func (c *Controller) drainedUnits(depID uint, draining []store.Instance) []store.Instance {
	uuids := make([]string, len(draining))
	for i := range draining {
		uuids[i] = draining[i].UUID
	}
	now := c.now()
	unseen := c.inTermDrainIdleWindow(now)
	busy := func(uuid string) bool { return unseen || (c.views.drain != nil && c.views.drain.InFlight(uuid) > 0) }
	done, waiting := c.drainClocks.advance(depID, uuids, now, busy)
	var ready []store.Instance
	for i := range draining {
		if done[draining[i].UUID] {
			ready = append(ready, draining[i])
		}
	}
	if waiting {
		c.q.addAfter(depKey(depID), drainPoll)
	}
	return ready
}

// drainClocks is when each draining instance was first seen draining, by
// deployment. Its zero value is ready to use.
type drainClocks struct {
	mu    sync.Mutex
	byDep map[uint]map[string]time.Time // by deployment, then instance
}

// advance moves dep's clocks to now for the instances still draining and
// says which may be removed (drained for drainMax, or for drainMin while not
// busy) and whether any is still waiting. The clocks are rebuilt each pass
// from the instances still draining, so one that left some other way leaves
// no clock behind.
func (d *drainClocks) advance(dep uint, draining []string, now time.Time, busy func(string) bool) (ready map[string]bool, waiting bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	clocks := d.byDep[dep]
	next := map[string]time.Time{}
	ready = map[string]bool{}
	for _, uuid := range draining {
		since, seen := clocks[uuid]
		if !seen {
			next[uuid] = now
			waiting = true
			continue
		}
		elapsed := now.Sub(since)
		if elapsed >= drainMax || (elapsed >= drainMin && !busy(uuid)) {
			ready[uuid] = true
			continue
		}
		next[uuid] = since
		waiting = true
	}
	if len(next) == 0 {
		delete(d.byDep, dep)
		return ready, waiting
	}
	if d.byDep == nil {
		d.byDep = map[uint]map[string]time.Time{}
	}
	d.byDep[dep] = next
	return ready, waiting
}

// forget drops the clocks of dep's instances.
func (d *drainClocks) forget(dep uint) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.byDep, dep)
}
