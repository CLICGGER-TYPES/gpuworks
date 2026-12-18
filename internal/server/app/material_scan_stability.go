//go:build linux && dqlite

package app

import (
	"errors"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// errMaterialOwnRewritten is the self-check's answer when every file that
// differs from this member's publication changed between two passes: it is
// being written, so the pass is pending and the next one scans again. Only
// stable bytes that differ from the publication are a negative finding
// (ADR 0148 decision 3, GWKS-884).
var errMaterialOwnRewritten = errors.New("material differs from its publication while it is being rewritten")

// materialUnstablePasses is how many passes in a row a file may differ from
// its publication without settling before it is reported as unstable.
const materialUnstablePasses = 3

// materialScanFacts are what one scan saw of a file; absent when it was not
// there.
type materialScanFacts struct {
	digest  string
	size    int64
	modTime time.Time
	absent  bool
}

func (f materialScanFacts) equal(o materialScanFacts) bool {
	return f.absent == o.absent && f.digest == o.digest && f.size == o.size && f.modTime.Equal(o.modTime)
}

// materialScanStability remembers, for the files that differed from this
// member's publication, what the self-checks of the last pass saw of them.
// A file is stable when two consecutive passes saw the same facts; the
// checks within one pass (the periodic check reads the files before and
// after asking the peers, and the full pass may judge them again) are one
// sighting, never two. The record holds only differing files and forgets a
// file once it matches its publication again, so it stays as small as the
// difference.
type materialScanStability struct {
	mu sync.Mutex
	// pass counts begin calls; judged is the pass the last judgment
	// belonged to.
	pass, judged uint64
	// previous is what the last pass that judged saw, current what this
	// pass saw so far.
	previous, current map[string]materialScanFacts
	// unstable counts, per file, the passes in a row it differed without
	// settling; counted marks the files this pass has counted already.
	unstable map[string]int
	counted  map[string]bool
}

// begin starts a pass: the judgments until the next begin are one sighting.
func (s *materialScanStability) begin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pass++
}

// judge records this self-check's facts of the differing files and answers
// which of them are stable, and which have now been unstable for
// materialUnstablePasses passes in a row (reported once, when they reach
// it).
func (s *materialScanStability) judge(differing map[string]materialScanFacts) (stable, reached []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unstable == nil {
		s.unstable = map[string]int{}
	}
	// A judgment before any begin belongs to the first pass.
	if s.counted == nil {
		s.counted = map[string]bool{}
	}
	if s.judged != s.pass {
		s.judged = s.pass
		if s.current != nil {
			s.previous = s.current
		}
		s.current = nil
		s.counted = map[string]bool{}
	}
	for path, facts := range differing {
		if prior, ok := s.previous[path]; ok && prior.equal(facts) {
			stable = append(stable, path)
			delete(s.unstable, path)
			continue
		}
		if s.counted[path] {
			continue
		}
		s.counted[path] = true
		s.unstable[path]++
		if s.unstable[path] == materialUnstablePasses {
			reached = append(reached, path)
		}
	}
	for path := range s.unstable {
		if _, ok := differing[path]; !ok {
			delete(s.unstable, path)
		}
	}
	s.current = differing
	if s.current == nil {
		s.current = map[string]materialScanFacts{}
	}
	return stable, reached
}

// unstableCount answers how many files have differed without settling for
// materialUnstablePasses checks or more.
func (s *materialScanStability) unstableCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, passes := range s.unstable {
		if passes >= materialUnstablePasses {
			n++
		}
	}
	return n
}

// unstableByClass answers the count per material class of files that have
// differed without settling for materialUnstablePasses checks or more
// (ADR 0148 decisions 3 and 6).
func (s *materialScanStability) unstableByClass() map[MaterialClass]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out map[MaterialClass]int
	for path, passes := range s.unstable {
		if passes < materialUnstablePasses {
			continue
		}
		p, ok := memberdata.Lookup(path)
		if !ok || p.Class == "" {
			continue
		}
		if out == nil {
			out = map[MaterialClass]int{}
		}
		out[p.Class]++
	}
	return out
}
