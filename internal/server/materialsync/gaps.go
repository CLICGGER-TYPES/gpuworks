package materialsync

import (
	"bufio"
	"cmp"
	"io"
	"slices"
	"strconv"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// MetricMaterialMissing is the gauge counting wanted data-tier files currently
// missing on a control-plane member, labelled by class (ADR 0148 decision 6).
const MetricMaterialMissing = "gpuworks_cluster_material_missing"

// MetricMaterialMissingOldestSeconds is the gauge reporting the age in seconds
// of the oldest currently missing data-tier file on a control-plane member,
// labelled by class (ADR 0148 decision 6).
const MetricMaterialMissingOldestSeconds = "gpuworks_cluster_material_missing_oldest_seconds"

// GapKey identifies one wanted material file tracked for degradation
// visibility.
type GapKey struct {
	Class memberdata.Class
	Path  string
}

// GapObservation is one missing wanted material item seen by a completion
// pass (either a wanted item whose bytes are not local or an unresolvable
// wanted gap such as an ambiguous/unheld tokenizer prefix).
type GapObservation struct {
	Class  memberdata.Class
	Path   string
	Key    string
	Reason string
}

// GapTransition is a gap that appeared or cleared on a completion pass, for
// structured logging (ADR 0148 decision 6).
type GapTransition struct {
	Class           memberdata.Class
	Path            string
	Key             string
	Reason          string
	DurationSeconds int64
}

// ClassGapSummary summarizes one class's missing wanted files on a member.
type ClassGapSummary struct {
	Count         int   `json:"count"`
	OldestSeconds int64 `json:"oldest_seconds"`
}

// GapSnapshot is a point-in-time view of missing wanted files per class.
type GapSnapshot struct {
	Missing map[memberdata.Class]ClassGapSummary
}

type gapRecord struct {
	since  time.Time
	key    string
	reason string
}

// GapTracker tracks missing wanted data-tier material files on one member:
// when each gap first appeared, transitions (appeared / cleared) for logging,
// per-class count & oldest missing duration for self-report / observation /
// cluster-status, and Prometheus gauge values (ADR 0148 decision 6).
// Its zero value is ready to use.
type GapTracker struct {
	mu      sync.Mutex
	missing map[GapKey]gapRecord
}

// Observe replaces the currently missing set with current at instant now,
// keeping the first-seen timestamp of any gap that was already missing, and
// returns the gaps that newly appeared and those that cleared (sorted by
// class, then path).
func (t *GapTracker) Observe(now time.Time, current []GapObservation) (appeared, cleared []GapTransition) {
	return t.ObservePartial(now, current, nil)
}

// ObservePartial updates the tracked missing set at instant now after a pass
// that may have stopped early on its time budget. Any previously missing key
// present in unexamined is preserved with its original first-seen timestamp
// instead of being falsely cleared, while keys no longer wanted (neither in
// current nor in unexamined) are cleared as usual.
func (t *GapTracker) ObservePartial(now time.Time, current []GapObservation, unexamined map[GapKey]bool) (appeared, cleared []GapTransition) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.missing == nil {
		t.missing = map[GapKey]gapRecord{}
	}
	seen := make(map[GapKey]bool, len(current))
	for _, obs := range current {
		k := GapKey{Class: obs.Class, Path: obs.Path}
		if seen[k] {
			continue
		}
		seen[k] = true
		if _, existed := t.missing[k]; !existed {
			t.missing[k] = gapRecord{since: now, key: obs.Key, reason: obs.Reason}
			appeared = append(appeared, GapTransition{
				Class:  obs.Class,
				Path:   obs.Path,
				Key:    obs.Key,
				Reason: obs.Reason,
			})
		} else {
			rec := t.missing[k]
			rec.key = obs.Key
			rec.reason = obs.Reason
			t.missing[k] = rec
		}
	}
	for k, rec := range t.missing {
		if seen[k] || unexamined[k] {
			continue
		}
		delete(t.missing, k)
		dur := int64(now.Sub(rec.since).Seconds())
		if dur < 0 {
			dur = 0
		}
		cleared = append(cleared, GapTransition{
			Class:           k.Class,
			Path:            k.Path,
			Key:             rec.key,
			Reason:          rec.reason,
			DurationSeconds: dur,
		})
	}
	sortTransitions(appeared)
	sortTransitions(cleared)
	return appeared, cleared
}

func sortTransitions(list []GapTransition) {
	slices.SortFunc(list, func(a, b GapTransition) int {
		if c := cmp.Compare(a.Class, b.Class); c != 0 {
			return c
		}
		return cmp.Compare(a.Path, b.Path)
	})
}

// Snapshot returns the per-class missing count and oldest missing duration in
// whole seconds at instant now. Classes with zero missing files are omitted.
func (t *GapTracker) Snapshot(now time.Time) GapSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.missing) == 0 {
		return GapSnapshot{}
	}
	counts := map[memberdata.Class]int{}
	earliest := map[memberdata.Class]time.Time{}
	for k, rec := range t.missing {
		counts[k.Class]++
		if prev, ok := earliest[k.Class]; !ok || rec.since.Before(prev) {
			earliest[k.Class] = rec.since
		}
	}
	out := make(map[memberdata.Class]ClassGapSummary, len(counts))
	for class, count := range counts {
		age := int64(now.Sub(earliest[class]).Seconds())
		if age < 0 {
			age = 0
		}
		out[class] = ClassGapSummary{Count: count, OldestSeconds: age}
	}
	return GapSnapshot{Missing: out}
}

// DataClasses returns every registered data-tier material class sorted by name.
func DataClasses() []memberdata.Class {
	var out []memberdata.Class
	for _, c := range memberdata.MaterialClasses() {
		if tier, ok := memberdata.TierOf(c); ok && tier == memberdata.TierData {
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return out
}

// WritePrometheusMetrics writes gpuworks_cluster_material_missing{class} and
// gpuworks_cluster_material_missing_oldest_seconds{class} in Prometheus text
// exposition format (version 0.0.4) for every registered data-tier class
// (ADR 0148 decision 6).
func (t *GapTracker) WritePrometheusMetrics(w io.Writer, now time.Time) error {
	snap := t.Snapshot(now)
	classes := DataClasses()
	bw := bufio.NewWriter(w)
	_, _ = bw.WriteString("# HELP " + MetricMaterialMissing + " Wanted data-tier material files currently missing on this control-plane member, by class.\n")
	_, _ = bw.WriteString("# TYPE " + MetricMaterialMissing + " gauge\n")
	for _, class := range classes {
		summary := snap.Missing[class]
		_, _ = bw.WriteString(MetricMaterialMissing + `{class="` + string(class) + `"} ` + strconv.Itoa(summary.Count) + "\n")
	}
	_, _ = bw.WriteString("# HELP " + MetricMaterialMissingOldestSeconds + " Age in seconds of the oldest currently missing data-tier material file on this control-plane member, by class.\n")
	_, _ = bw.WriteString("# TYPE " + MetricMaterialMissingOldestSeconds + " gauge\n")
	for _, class := range classes {
		summary := snap.Missing[class]
		_, _ = bw.WriteString(MetricMaterialMissingOldestSeconds + `{class="` + string(class) + `"} ` + strconv.FormatInt(summary.OldestSeconds, 10) + "\n")
	}
	return bw.Flush()
}
