package materialdigest

import (
	"context"
	"time"
)

// HealthState says whether the refresher keeps up.
type HealthState string

const (
	// HealthOK: every admitted entry is younger than WarnAfter.
	HealthOK HealthState = "ok"
	// HealthBehind: the oldest is past WarnAfter (2.5W), not yet StaleAfter.
	HealthBehind HealthState = "behind"
	// HealthStale: the oldest is past StaleAfter (3W): proofs that use it
	// have no answer.
	HealthStale HealthState = "stale"
)

// Health is how far behind the refresher is, for the owner's warning.
type Health struct {
	State HealthState
	// OldestAge is the age of the oldest admitted digest; a key admitted
	// and not yet read counts from its admission.
	OldestAge time.Duration
	// Warn and Limit are WarnAfter and StaleAfter.
	Warn, Limit time.Duration
	// Entries is how many admitted keys count, Bytes their lengths summed.
	Entries int
	Bytes   int64
	// ReadBytesPerSecond is the refresher's read rate over its last round
	// that read anything; zero before one.
	ReadBytesPerSecond int64
	// Since is when the state last left HealthOK; zero while it is OK.
	Since time.Time
}

// Start starts the refresher, once. admit, when set, is the owner's
// admission read: the refresher calls it until one replaces the admission
// set, then reads every admitted key that has no entry (the prefetch), one
// file at a time. It stops when the cache is closed.
func (c *Cache) Start(admit func(context.Context) error) {
	c.startOnce.Do(func() { go c.run(admit) })
}

func (c *Cache) run(admit func(context.Context) error) {
	defer close(c.stopped)
	first := true
	for {
		if !first {
			timer := time.NewTimer(c.opts.Renewal)
			select {
			case <-c.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			case <-c.wake:
				timer.Stop()
			}
		}
		first = false
		if c.ctx.Err() != nil {
			return
		}
		if admit != nil && !c.hasAdmission() {
			_ = admit(c.ctx)
		}
		c.refreshOnce()
		c.notify()
	}
}

func (c *Cache) hasAdmission() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.admittedSeq != 0
}

// refreshOnce is one round of the refresher. First, unbudgeted, the
// admitted keys with no entry (the prefetch) and the entries past WarnAfter,
// oldest first. Then the due entries, earliest due first, within RoundBytes
// and at least one. One file at a time: the refresher waits for each, so it
// holds at most one of the cache's Slots.
func (c *Cache) refreshOnce() {
	started := c.opts.Now()
	// The sweep runs here too, so entries nobody uses leave the table even
	// while no proof or probe comes; the refresher's own reads never count
	// as a use.
	c.mu.Lock()
	c.sweepLocked(started)
	c.mu.Unlock()
	before := c.Stats().ReadBytes
	tried := map[string]bool{}
	for c.ctx.Err() == nil {
		rel := c.nextUrgent(tried)
		if rel == "" {
			break
		}
		tried[rel] = true
		c.refreshKey(rel)
	}
	var spent int64
	for count := 0; c.ctx.Err() == nil; count++ {
		rel, size := c.nextDue(tried)
		if rel == "" || (count > 0 && spent+size > c.opts.RoundBytes) {
			break
		}
		tried[rel] = true
		spent += size
		c.refreshKey(rel)
	}
	if read := c.Stats().ReadBytes - before; read > 0 {
		elapsed := c.opts.Now().Sub(started)
		if elapsed <= 0 {
			elapsed = time.Millisecond
		}
		c.mu.Lock()
		c.health.ReadBytesPerSecond = int64(float64(read) / elapsed.Seconds())
		c.mu.Unlock()
	}
}

// refreshKey reads rel through its flight and waits for it.
func (c *Cache) refreshKey(rel string) {
	c.mu.Lock()
	if c.closed || c.admitted[rel] == nil {
		c.mu.Unlock()
		return
	}
	f := c.flightLocked(rel)
	c.mu.Unlock()
	select {
	case <-f.done:
	case <-c.ctx.Done():
	}
}

// nextUrgent is the oldest admitted key not tried this round that has no
// entry or whose entry is past WarnAfter.
func (c *Cache) nextUrgent(tried map[string]bool) string {
	now := c.opts.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	best, bestAt := "", time.Time{}
	for rel, a := range c.admitted {
		if tried[rel] || a.swept || a.untrusted {
			continue
		}
		at := a.since
		if e := c.entries[rel]; e != nil {
			if now.Sub(e.digestedAt) < c.opts.WarnAfter {
				continue
			}
			at = e.digestedAt
		}
		if best == "" || at.Before(bestAt) || (at.Equal(bestAt) && rel < best) {
			best, bestAt = rel, at
		}
	}
	return best
}

// nextDue is the entry not tried this round that falls due first, among
// those due now, with its length.
func (c *Cache) nextDue(tried map[string]bool) (string, int64) {
	now := c.opts.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	best, bestDue, size := "", time.Time{}, int64(0)
	for rel, e := range c.entries {
		if tried[rel] || e.due.After(now) || c.admitted[rel] == nil {
			continue
		}
		if best == "" || e.due.Before(bestDue) || (e.due.Equal(bestDue) && rel < best) {
			best, bestDue, size = rel, e.due, e.fp.Size
		}
	}
	return best, size
}

// Health answers how far behind the refresher is now.
func (c *Cache) Health() Health {
	now := c.opts.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	h := Health{Warn: c.opts.WarnAfter, Limit: c.opts.StaleAfter, ReadBytesPerSecond: c.health.ReadBytesPerSecond}
	for rel, a := range c.admitted {
		if a.swept || a.untrusted || a.absent {
			continue
		}
		h.Entries++
		h.Bytes += a.size
		age := now.Sub(a.since)
		if e := c.entries[rel]; e != nil {
			age = now.Sub(e.digestedAt)
		}
		if age > h.OldestAge {
			h.OldestAge = age
		}
	}
	switch {
	case h.OldestAge >= c.opts.StaleAfter:
		h.State = HealthStale
	case h.OldestAge >= c.opts.WarnAfter:
		h.State = HealthBehind
	default:
		h.State = HealthOK
	}
	if h.State == HealthOK {
		c.health.Since = time.Time{}
	} else if c.health.Since.IsZero() {
		c.health.Since = now
	}
	h.Since = c.health.Since
	return h
}

// notify calls Options.Notify when the state changed since the last call.
func (c *Cache) notify() {
	h := c.Health()
	c.mu.Lock()
	changed := h.State != c.health.State
	c.health.State = h.State
	c.mu.Unlock()
	if changed && c.opts.Notify != nil {
		c.opts.Notify(h)
	}
}
