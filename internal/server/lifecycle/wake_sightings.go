package lifecycle

import (
	"sync"
	"time"
)

// WakeSightings is, for each instance this server has seen with a wake in
// flight, the time a sleep's guard counts the wake's limit from (ADR 0059
// decision 8): the wake's order once the guard has read it on the timeline
// (Ordered), else when this server first saw the wake in flight (Sighted).
// The timeline places an order only while it is within the guard's lookback
// and its entry was written (a row from before the order and its entry were
// written together places none); missing evidence must never read as the
// limit having passed, so a wake it cannot place is counted from what this
// memory holds. Each server sees for itself, so a server that took over
// holds a wake it cannot place back again, for one limit, before letting a
// sleep through.
//
// An entry stands however long a sleep takes to ask again: a wake the guard
// has seen is held back for one limit at most, however seldom it is asked
// about. A new wake of the instance writes its own entry on the timeline,
// which moves the start on (Ordered). An entry is dropped once the instance
// is seen with no wake in flight (Landed) or a sleep is written over its
// failed wake (the caller's Landed), once it is gone from its deployment
// (Retain), and with its deployment (Forget), so the memory holds at most
// one entry per live instance. Its zero value is ready to use.
type WakeSightings struct {
	mu   sync.Mutex
	seen map[uint]map[string]wakeStart
}

// wakeStart is where the guard counts one wake from, and whether that is
// the wake's order (Ordered) rather than its first sighting.
type wakeStart struct {
	at      time.Time
	ordered bool
}

// Sighted notes that the instance's wake is in flight at now and returns
// the time the guard counts its limit from: the order the guard last read
// for it (ordered true), else this server's first sighting of it in flight.
func (s *WakeSightings) Sighted(depID uint, uuid string, now time.Time) (start time.Time, ordered bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w, ok := s.seen[depID][uuid]; ok && !now.Before(w.at) {
		return w.at, w.ordered
	}
	s.put(depID, uuid, wakeStart{at: now})
	return now, false
}

// Ordered notes that the timeline places the instance's wake order at at:
// from now on the guard counts from it, even once the order is older than
// the timeline is looked back on. A later order (a new wake) moves the start
// on; so does the same wake ordered again.
func (s *WakeSightings) Ordered(depID uint, uuid string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.put(depID, uuid, wakeStart{at: at, ordered: true})
}

func (s *WakeSightings) put(depID uint, uuid string, start wakeStart) {
	if s.seen == nil {
		s.seen = map[uint]map[string]wakeStart{}
	}
	if s.seen[depID] == nil {
		s.seen[depID] = map[string]wakeStart{}
	}
	s.seen[depID][uuid] = start
}

// Landed forgets the instance: it was seen with no wake in flight.
func (s *WakeSightings) Landed(depID uint, uuid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.seen[depID], uuid)
	if len(s.seen[depID]) == 0 {
		delete(s.seen, depID)
	}
}

// Retain forgets the deployment's instances that are not alive: gone from
// it since they were seen waking. It walks only the deployment's entries,
// none for a deployment with no wake seen in flight.
func (s *WakeSightings) Retain(depID uint, alive func(uuid string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for uuid := range s.seen[depID] {
		if !alive(uuid) {
			delete(s.seen[depID], uuid)
		}
	}
	if len(s.seen[depID]) == 0 {
		delete(s.seen, depID)
	}
}

// Forget drops every entry of the deployment: it stopped or is gone.
func (s *WakeSightings) Forget(depID uint) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.seen, depID)
}

// Reset drops every entry: a new leadership term starts from the store.
func (s *WakeSightings) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = nil
}

// Holds says the memory holds an entry for one of the deployment's
// instances.
func (s *WakeSightings) Holds(depID uint) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.seen[depID]) > 0
}
