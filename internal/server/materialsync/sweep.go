package materialsync

import (
	"slices"
	"sync"
	"time"
)

// MaxRemovalsPerSweep bounds the data-class files one sweep removes (ADR
// 0148 decision 4).
const MaxRemovalsPerSweep = 100

// Candidate is a file a sweep found that the wanted set does not name.
type Candidate struct {
	// Path is the file's path relative to the data directory.
	Path string
	// ModTime is the file's modification time when the sweep saw it.
	ModTime time.Time
	// Data marks a data-class candidate: a final consumer file, or a
	// canonical copy whose key this process derived or kept. Only these
	// have a grace and a limit; any other candidate is removed at once.
	Data bool
}

// Sweep remembers, across successful derivations of the wanted set, which
// data-class candidates the derivations in a row have not wanted. Its zero
// value is ready; it is safe for concurrent use.
type Sweep struct {
	mu          sync.Mutex
	derivations uint64
	// first is the derivation that first found each data candidate, among
	// the derivations in a row that have not wanted it since.
	first map[string]uint64
}

// Decide is called once per successful derivation, never for a failed one
// (a failure is not an empty wanted set), with every candidate it found and
// the member's full sync interval. It answers the paths to remove: every
// candidate that is not data, and the data candidates that two derivations
// in a row did not want and whose modification time is more than one
// interval before now, at most MaxRemovalsPerSweep of those, in path order.
// The modification time is compared with now, not with the first sighting:
// a file written within an interval before its first sighting is removed
// once it is an interval old, and a writer that commits its row late keeps
// its file however soon two derivations follow each other (ADR 0148
// decision 4). A data candidate seen for the first time is only noted; one
// that is wanted again is forgotten. With no interval no data candidate is
// removed. The caller checks each removal once more against a fresh read
// before it removes anything.
func (s *Sweep) Decide(now time.Time, interval time.Duration, candidates []Candidate) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.derivations++
	if s.first == nil {
		s.first = map[string]uint64{}
	}
	seen := make(map[string]bool, len(candidates))
	var remove, data []string
	for _, c := range candidates {
		if !c.Data {
			remove = append(remove, c.Path)
			continue
		}
		seen[c.Path] = true
		first, ok := s.first[c.Path]
		if !ok {
			s.first[c.Path] = s.derivations
			continue
		}
		if first < s.derivations && interval > 0 && now.Sub(c.ModTime) > interval {
			data = append(data, c.Path)
		}
	}
	for path := range s.first {
		if !seen[path] {
			delete(s.first, path)
		}
	}
	slices.Sort(data)
	if len(data) > MaxRemovalsPerSweep {
		data = data[:MaxRemovalsPerSweep]
	}
	slices.Sort(remove)
	return append(remove, data...)
}

// Removed forgets paths the caller removed.
func (s *Sweep) Removed(paths []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, path := range paths {
		delete(s.first, path)
	}
}
