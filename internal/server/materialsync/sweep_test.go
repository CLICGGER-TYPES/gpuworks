package materialsync

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// A data-class file is removed only after two derivations in a row did not
// want it and only once now is more than one full sync interval past its
// modification time; a file that is wanted again in between starts over
// (ADR 0148 decision 4).
func TestSweepRemovesDataOnlyAfterTwoDerivationsAndItsGrace(t *testing.T) {
	var s Sweep
	interval := 5 * time.Minute
	start := time.Unix(1700000000, 0)
	old := Candidate{Path: "images/old.tar", ModTime: start.Add(-time.Hour), Data: true}
	if got := s.Decide(start, interval, []Candidate{old}); len(got) != 0 {
		t.Fatalf("first sighting removed %v", got)
	}
	if got := s.Decide(start.Add(interval), interval, []Candidate{old}); !slices.Equal(got, []string{"images/old.tar"}) {
		t.Fatalf("the second derivation in a row removes %v, want the old file", got)
	}
	// Wanted again between two sweeps: forgotten, and a later sighting starts
	// over.
	var w Sweep
	w.Decide(start, interval, []Candidate{old})
	w.Decide(start.Add(interval), interval, nil)
	if got := w.Decide(start.Add(2*interval), interval, []Candidate{old}); len(got) != 0 {
		t.Fatalf("a file wanted in between was removed at once: %v", got)
	}
	if got := w.Decide(start.Add(3*interval), interval, []Candidate{old}); !slices.Equal(got, []string{"images/old.tar"}) {
		t.Fatalf("the second sighting in a row removes %v", got)
	}
	// No interval: no data candidate goes.
	var n Sweep
	n.Decide(start, 0, []Candidate{old})
	if got := n.Decide(start.Add(interval), 0, []Candidate{old}); len(got) != 0 {
		t.Fatalf("a sweep with no interval removed %v", got)
	}
}

// A file a follower fetched in the interval before the sweep first saw it,
// whose row was deleted before the next derivation, is removed once now is
// an interval past its modification time, however long the process lives
// (ADR 0148 decision 4: the modification time is compared with now, not
// with the first sighting).
func TestSweepRemovesAFileWrittenJustBeforeItsFirstSightingOnceItIsAnIntervalOld(t *testing.T) {
	var s Sweep
	interval := 5 * time.Minute
	start := time.Unix(1700000000, 0)
	fetched := Candidate{Path: "images/fetched.tar", ModTime: start.Add(-30 * time.Second), Data: true}
	if got := s.Decide(start, interval, []Candidate{fetched}); len(got) != 0 {
		t.Fatalf("first sighting removed %v", got)
	}
	// Two derivations in a row, but the file is not yet an interval old.
	if got := s.Decide(start.Add(time.Minute), interval, []Candidate{fetched}); len(got) != 0 {
		t.Fatalf("a file %v old removed: %v", time.Minute+30*time.Second, got)
	}
	if got := s.Decide(start.Add(interval-30*time.Second), interval, []Candidate{fetched}); len(got) != 0 {
		t.Fatalf("a file exactly an interval old removed: %v", got)
	}
	if got := s.Decide(start.Add(interval), interval, []Candidate{fetched}); !slices.Equal(got, []string{"images/fetched.tar"}) {
		t.Fatalf("a file more than an interval old, unwanted by every derivation since, removes %v", got)
	}
}

// Full passes may follow each other closely (a forced pass, a change of
// members): a writer that wrote its file and commits its row a little
// later keeps the file through any number of derivations in that time,
// since the grace is the configured full interval, not the time between two
// derivations (ADR 0148 decision 4).
func TestSweepKeepsALateCommittingWritersFileThroughBackToBackPasses(t *testing.T) {
	var s Sweep
	interval := 5 * time.Minute
	start := time.Unix(1700000000, 0)
	written := Candidate{Path: "logos/new.png", ModTime: start.Add(-time.Second), Data: true}
	for i := range 20 {
		if got := s.Decide(start.Add(time.Duration(i)*time.Second), interval, []Candidate{written}); len(got) != 0 {
			t.Fatalf("back-to-back pass %d removed %v", i, got)
		}
	}
	// The row is committed: the file is wanted, and forgotten by the sweep.
	if got := s.Decide(start.Add(21*time.Second), interval, nil); len(got) != 0 {
		t.Fatalf("a wanted file removed: %v", got)
	}
	if got := s.Decide(start.Add(10*interval), interval, []Candidate{written}); len(got) != 0 {
		t.Fatalf("a file no longer wanted removed at its first sighting since: %v", got)
	}
}

// Anything that is not a data-class candidate (a secret in the canonical
// copy, a manifest nothing holds) is removed at the first sweep, every
// sweep, without a limit; data candidates are removed at most
// MaxRemovalsPerSweep at a time.
func TestSweepRemovesOtherCandidatesAtOnceAndLimitsData(t *testing.T) {
	var s Sweep
	interval := time.Minute
	start := time.Unix(1700000000, 0)
	var candidates []Candidate
	for i := range MaxRemovalsPerSweep + 5 {
		candidates = append(candidates, Candidate{Path: fmt.Sprintf("images/%03d.tar", i), ModTime: start.Add(-time.Hour), Data: true})
	}
	for i := range MaxRemovalsPerSweep + 5 {
		candidates = append(candidates, Candidate{Path: fmt.Sprintf("material-replicas/%03d", i)})
	}
	first := s.Decide(start, interval, candidates)
	if len(first) != MaxRemovalsPerSweep+5 || first[0] != "material-replicas/000" {
		t.Fatalf("first sweep removes %d (%v...), want every non-data candidate", len(first), first[:1])
	}
	second := s.Decide(start.Add(interval), interval, candidates[:MaxRemovalsPerSweep+5])
	if len(second) != MaxRemovalsPerSweep || second[0] != "images/000.tar" {
		t.Fatalf("second sweep removes %d, want %d data files", len(second), MaxRemovalsPerSweep)
	}
	s.Removed(second)
	third := s.Decide(start.Add(2*interval), interval, candidates[MaxRemovalsPerSweep:MaxRemovalsPerSweep+5])
	if len(third) != 5 {
		t.Fatalf("third sweep removes %v, want the five left", third)
	}
}
