package accessaddress

import (
	"sort"
	"sync"
	"time"
)

const pinRetentionTTL = 24 * time.Hour

// PinSet maintains the leader's in-memory union of leaf certificate SPKI
// SHA-256 digests observed across passing access-address checks (ADR 0153
// decision 3 step 5). Pins not seen for 24 hours are evicted.
type PinSet struct {
	mu          sync.Mutex
	seen        map[string]time.Time
	lastChanged time.Time
}

// NewPinSet constructs an empty PinSet.
func NewPinSet() *PinSet {
	return &PinSet{seen: make(map[string]time.Time)}
}

// PinDiff reports what changed during a Merge call so the caller can record an
// audit event whenever pins are added or removed.
type PinDiff struct {
	Added       []string
	Removed     []string
	Active      []string
	LastChanged time.Time
}

// Changed reports whether the active pin set changed.
func (d PinDiff) Changed() bool {
	return len(d.Added) > 0 || len(d.Removed) > 0
}

// Merge unions observed SPKI SHA-256 digests into the set, refreshes their
// timestamps, and evicts entries older than 24 hours.
func (p *PinSet) Merge(observed []string, now time.Time) PinDiff {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seen == nil {
		p.seen = make(map[string]time.Time)
	}
	var added []string
	for _, fp := range observed {
		if fp == "" {
			continue
		}
		if _, exists := p.seen[fp]; !exists {
			added = append(added, fp)
		}
		p.seen[fp] = now
	}
	var removed []string
	cutoff := now.Add(-pinRetentionTTL)
	for fp, at := range p.seen {
		if at.Before(cutoff) {
			delete(p.seen, fp)
			removed = append(removed, fp)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	if len(added) > 0 || len(removed) > 0 {
		p.lastChanged = now
	}
	return PinDiff{
		Added:       added,
		Removed:     removed,
		Active:      p.activeLocked(),
		LastChanged: p.lastChanged,
	}
}

// Reset clears the pin set (for example when the access address URL changes or
// is cleared).
func (p *PinSet) Reset(now time.Time) PinDiff {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.seen) == 0 {
		return PinDiff{LastChanged: p.lastChanged}
	}
	removed := p.activeLocked()
	p.seen = make(map[string]time.Time)
	p.lastChanged = now
	return PinDiff{
		Removed:     removed,
		Active:      []string{},
		LastChanged: p.lastChanged,
	}
}

// Snapshot returns the currently unexpired pins (sorted) and the last change
// timestamp without mutating lastChanged.
func (p *PinSet) Snapshot(now time.Time) ([]string, time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cutoff := now.Add(-pinRetentionTTL)
	out := make([]string, 0, len(p.seen))
	for fp, at := range p.seen {
		if !at.Before(cutoff) {
			out = append(out, fp)
		}
	}
	sort.Strings(out)
	return out, p.lastChanged
}

func (p *PinSet) activeLocked() []string {
	out := make([]string, 0, len(p.seen))
	for fp := range p.seen {
		out = append(out, fp)
	}
	sort.Strings(out)
	return out
}
