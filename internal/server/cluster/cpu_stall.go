package cluster

import (
	"context"
	"time"
)

const (
	// cpuStallTickInterval is how often the process checks for scheduling gaps
	// and cgroup CPU throttling. Half a second is frequent enough to detect a
	// 5 % CPU cap within a few seconds while costing negligible CPU on an
	// unthrottled server.
	cpuStallTickInterval = 500 * time.Millisecond
	// cpuPauseFloor is the shortest unbroken scheduling gap treated as a
	// process stall, preventing brief bursts on the 150 ms standard tier from
	// triggering leadership handovers.
	cpuPauseFloor = time.Second
	// cpuStarveFloor is the shortest cumulative sustained CPU throttling span
	// treated as CPU starvation, even on the 150 ms standard tier.
	cpuStarveFloor = 2 * time.Second
	// cpuStallTriggerCooldown spaces leader handover triggers produced by
	// ongoing CPU starvation when a previous attempt could not hand over (for
	// example when all members are starved). The member's own pastElection mark
	// is still refreshed on every detection so peers keep seeing it as stalled.
	cpuStallTriggerCooldown = stallHandoverTimeout
)

// cpuStallSample is one monotonic reading of kernel-reported CPU starvation
// counters for this process's cgroup (zero on platforms without cgroup stats).
type cpuStallSample struct {
	// throttled is cumulative CFS bandwidth throttling time (cgroup v2
	// cpu.stat throttled_usec or cgroup v1 cpu.stat throttled_time).
	throttled    time.Duration
	hasThrottled bool
	// fullPSI is cumulative time during which every runnable task in the
	// cgroup waited for CPU (cgroup v2 cpu.pressure "full total").
	fullPSI    time.Duration
	hasFullPSI bool
}

// cpuStallMonitor detects local CPU starvation of this server process by
// watching both unbroken scheduling gaps (the monitor goroutine going
// unscheduled past the election timeout) and sustained kernel CPU throttling /
// full CPU pressure (for example systemd cpu.max 5 %, where the dqlite helper's
// lightweight Raft loop stays under the election timeout while the Go server
// process is starved).
type cpuStallMonitor struct {
	interval        time.Duration
	pauseFloor      time.Duration
	starveFloor     time.Duration
	triggerCooldown time.Duration
	now             func() time.Time
	electionTimeout func() time.Duration
	sample          func() cpuStallSample
	onStall         func(stall, electionTimeout time.Duration, notifyLeader bool) bool

	initialized bool
	prevAt      time.Time
	prevSample  cpuStallSample
	accumulated time.Duration
	lastTrigger time.Time
}

func newCPUStallMonitor(onStall func(stall, electionTimeout time.Duration, notifyLeader bool) bool) *cpuStallMonitor {
	return &cpuStallMonitor{
		interval:        cpuStallTickInterval,
		pauseFloor:      cpuPauseFloor,
		starveFloor:     cpuStarveFloor,
		triggerCooldown: cpuStallTriggerCooldown,
		now:             time.Now,
		electionTimeout: func() time.Duration { return ProcessStorageTier().ElectionTimeout() },
		sample:          newCgroupCPUReader().read,
		onStall:         onStall,
	}
}

func (m *cpuStallMonitor) run(ctx context.Context) {
	m.tick()
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.tick()
		}
	}
}

func (m *cpuStallMonitor) tick() {
	stall, timeout, ok := m.step(m.now(), m.sample())
	if !ok || m.onStall == nil {
		return
	}
	now := m.prevAt
	notify := m.lastTrigger.IsZero() || now.Sub(m.lastTrigger) >= m.triggerCooldown
	if dispatched := m.onStall(stall, timeout, notify); notify && dispatched {
		m.lastTrigger = now
	}
}

// step advances the monitor by one observation and reports whether a CPU stall
// past the election timeout was detected on this tick.
func (m *cpuStallMonitor) step(now time.Time, cur cpuStallSample) (stall, timeout time.Duration, detected bool) {
	if !m.initialized {
		m.initialized = true
		m.prevAt = now
		m.prevSample = cur
		return 0, 0, false
	}
	wall := now.Sub(m.prevAt)
	prev := m.prevSample
	m.prevAt = now
	m.prevSample = cur
	if wall <= 0 {
		return 0, 0, false
	}
	timeout = m.electionTimeout()
	if timeout <= 0 {
		return 0, 0, false
	}

	late := max(wall-m.interval, 0)
	pauseLimit := max(timeout, m.pauseFloor)
	if late > pauseLimit {
		m.accumulated = 0
		return late, timeout, true
	}

	var dThrottled time.Duration
	if cur.hasThrottled {
		if prev.hasThrottled {
			if cur.throttled > prev.throttled {
				dThrottled = cur.throttled - prev.throttled
			}
		} else if cur.throttled > 0 {
			// cpu.max was enabled at runtime: throttled_usec just appeared.
			dThrottled = cur.throttled
		}
	}
	var dFullPSI time.Duration
	if cur.hasFullPSI && prev.hasFullPSI && cur.fullPSI > prev.fullPSI {
		dFullPSI = cur.fullPSI - prev.fullPSI
	}

	stalled := min(max(late, dThrottled, dFullPSI), wall)
	if stalled*2 >= wall {
		m.accumulated += stalled
	} else {
		m.accumulated = 0
		return 0, 0, false
	}

	starveLimit := max(timeout, m.starveFloor)
	if m.accumulated > starveLimit {
		reported := m.accumulated
		m.accumulated = 0
		return reported, timeout, true
	}
	return 0, 0, false
}
