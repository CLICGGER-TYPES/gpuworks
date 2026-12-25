//go:build linux && dqlite

package materials

import (
	"slices"
	"strconv"
	"sync"
	"time"
)

// ReferencePendingNotice follows a run of passes that found something to report
// that closes nothing (ADR 0148 decision 4).
type ReferencePendingNotice struct {
	mu       sync.Mutex
	since    time.Time
	reported time.Time
}

func (n *ReferencePendingNotice) observe(now time.Time, pending int) (report, ended bool, since time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if pending == 0 {
		ended, since = !n.reported.IsZero(), n.since
		n.since, n.reported = time.Time{}, time.Time{}
		return false, ended, since
	}
	if n.since.IsZero() {
		n.since = now
	}
	if !n.reported.IsZero() && now.Sub(n.reported) < MaterialPendingReportEvery {
		return false, false, n.since
	}
	n.reported = now
	return true, false, n.since
}

func (s *Service) referencesPendingObserved(now time.Time, pending []string) {
	report, ended, since := s.ReferencesPending.observe(now, len(pending))
	if s.Host.Log == nil {
		return
	}
	if ended {
		s.Host.Log.Info("this member holds every material file the rows name again", "was_missing_for", now.Sub(since).Round(time.Second).String())
		return
	}
	if report {
		s.Host.Log.Warn("this member lacks material files the rows name; it fetches them from the members that hold them on every pass, and nothing closes for them",
			"missing", len(pending), "example", slices.Min(pending), "missing_for", now.Sub(since).Round(time.Second).String())
	}
}

func (s *Service) unmanagedTokenizerRunsObserved(now time.Time, runs []uint) {
	report, ended, since := s.UnmanagedTokenizers.observe(now, len(runs))
	if s.Host.Log == nil {
		return
	}
	if ended {
		s.Host.Log.Info("no benchmark run names an unmanaged server tokenizer file any more", "was_present_for", now.Sub(since).Round(time.Second).String())
		return
	}
	if report {
		s.Host.Log.Warn("benchmark runs name a server tokenizer file that is not a managed upload or fetch; it is not replicated, and a run that still executes reads it from the leader's own disk",
			"runs", len(runs), "example_run_id", strconv.FormatUint(uint64(slices.Min(runs)), 10), "present_for", now.Sub(since).Round(time.Second).String())
	}
}

func (s *Service) unstableObserved(now time.Time, unstable int) {
	report, ended, since := s.Unstable.observe(now, unstable)
	if s.Host.Log == nil {
		return
	}
	if ended {
		s.Host.Log.Info("this member's material files are stable again", "were_unstable_for", now.Sub(since).Round(time.Second).String())
		return
	}
	if report {
		s.Host.Log.Warn("this member's material files keep changing between passes; they are not published until they settle",
			"files", unstable, "unstable_for", now.Sub(since).Round(time.Second).String())
	}
}

func (s *Service) rowFaultsObserved(now time.Time, faults []MaterialRowFault) {
	report, ended, since := s.RowFaults.observe(now, len(faults))
	if s.Host.Log == nil {
		return
	}
	if ended {
		s.Host.Log.Info("no replicated row names material in a shape no member can hold any more", "was_present_for", now.Sub(since).Round(time.Second).String())
		return
	}
	if report {
		first := faults[0]
		s.Host.Log.Warn("replicated rows name material in a shape no member can hold; they are left out of the material and close no member",
			"rows", len(faults), "example_class", string(first.Class), "example_row", first.Row, "example_reason", first.Reason,
			"present_for", now.Sub(since).Round(time.Second).String())
	}
}

func (s *Service) wantedGapsObserved(now time.Time, gaps []WantedGap) {
	report, ended, since := s.WantedGaps.observe(now, len(gaps))
	if s.Host.Log == nil {
		return
	}
	if ended {
		s.Host.Log.Info("every material file the rows name resolves to one content again", "was_unresolved_for", now.Sub(since).Round(time.Second).String())
		return
	}
	if report {
		first := gaps[0]
		s.Host.Log.Warn("rows name material files that resolve to no one content; no member can be completed with them, and nothing closes for them",
			"files", len(gaps), "example_class", string(first.Class), "example_path", first.Path, "example_reason", first.Reason,
			"unresolved_for", now.Sub(since).Round(time.Second).String())
	}
}

func (s *Service) consumerDiffersObserved(now time.Time, differs []Missing) {
	report, ended, since := s.ConsumerDiffers.observe(now, len(differs))
	if s.Host.Log == nil {
		return
	}
	if ended {
		s.Host.Log.Info("this member's files at material paths match the rows that name them again", "differed_for", now.Sub(since).Round(time.Second).String())
		return
	}
	if report {
		first := differs[0]
		s.Host.Log.Warn("this member's files at material paths differ from the rows that name them; they are not replaced and stay missing until removed",
			"files", len(differs), "class", first.Item.Class, "path", first.Item.Path, "err", first.Err, "differs_for", now.Sub(since).Round(time.Second).String())
	}
}
