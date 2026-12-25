package obsingest

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/logstore"
)

const (
	// defaultStorageLogMarkerInterval bounds how often gap marker lines are
	// written per (node, instance, source) while member storage is critical
	// (ADR 0109 decision 7).
	defaultStorageLogMarkerInterval = time.Minute
	// storageLogDropKeyCap bounds the number of distinct (node, instance,
	// source) keys tracked in memory while dropping logs under critical
	// storage, comfortably above 3000 instances x 2 sources.
	storageLogDropKeyCap = 8192
)

type storageLogDropKey struct {
	node     string
	instance string
	source   string
}

type storageLogDropRun struct {
	lines   int64
	firstMS int64
	lastMS  int64
}

// storageDropTracker aggregates dropped log lines per (node, instance, source)
// while member storage is critical so the server writes one compact warn
// marker line per period instead of storing raw log batches (ADR 0109
// decision 7, revising ADR 0064 decision 5).
type storageDropTracker struct {
	mu        sync.Mutex
	runs      map[storageLogDropKey]*storageLogDropRun
	lastFlush time.Time
}

func (t *storageDropTracker) record(nodeUUID string, lines []proto.LogLine, nowMS int64) {
	if len(lines) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.runs == nil {
		t.runs = map[storageLogDropKey]*storageLogDropRun{}
	}
	for _, l := range lines {
		source := l.Source
		if source == "" {
			source = logstore.SourceInstance
		}
		ts := l.TimeMS
		if ts <= 0 {
			ts = nowMS
		}
		key := storageLogDropKey{node: nodeUUID, instance: l.Instance, source: source}
		run := t.runs[key]
		if run == nil {
			if len(t.runs) >= storageLogDropKeyCap {
				continue
			}
			t.runs[key] = &storageLogDropRun{lines: 1, firstMS: ts, lastMS: ts}
			continue
		}
		run.lines++
		if ts < run.firstMS {
			run.firstMS = ts
		}
		if ts > run.lastMS {
			run.lastMS = ts
		}
	}
}

func (t *storageDropTracker) recordEntries(entries []logstore.Entry, nowMS int64) {
	if len(entries) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.runs == nil {
		t.runs = map[storageLogDropKey]*storageLogDropRun{}
	}
	for _, e := range entries {
		source := e.Source
		if source == "" {
			source = logstore.SourceInstance
		}
		ts := e.TimeMS
		if ts <= 0 {
			ts = nowMS
		}
		key := storageLogDropKey{node: e.Node, instance: e.Instance, source: source}
		run := t.runs[key]
		if run == nil {
			if len(t.runs) >= storageLogDropKeyCap {
				continue
			}
			t.runs[key] = &storageLogDropRun{lines: 1, firstMS: ts, lastMS: ts}
			continue
		}
		run.lines++
		if ts < run.firstMS {
			run.firstMS = ts
		}
		if ts > run.lastMS {
			run.lastMS = ts
		}
	}
}

func (t *storageDropTracker) hasPending() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.runs) > 0
}

// takeDue returns marker entries when force is true or at least interval has
// passed since the previous flush (or no flush has happened yet and interval
// elapsed since the first dropped timestamp).
func (t *storageDropTracker) takeDue(now time.Time, interval time.Duration, force bool) []logstore.Entry {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.runs) == 0 {
		return nil
	}
	if !force {
		if t.lastFlush.IsZero() {
			t.lastFlush = now
			return nil
		}
		if now.Sub(t.lastFlush) < interval {
			return nil
		}
	}
	runs := t.runs
	t.runs = map[storageLogDropKey]*storageLogDropRun{}
	if force {
		t.lastFlush = time.Time{}
	} else {
		t.lastFlush = now
	}
	keys := make([]storageLogDropKey, 0, len(runs))
	for k := range runs {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].node != keys[j].node {
			return keys[i].node < keys[j].node
		}
		if keys[i].instance != keys[j].instance {
			return keys[i].instance < keys[j].instance
		}
		return keys[i].source < keys[j].source
	})
	out := make([]logstore.Entry, 0, len(keys))
	for _, key := range keys {
		run := runs[key]
		out = append(out, logstore.Entry{
			Instance: key.instance,
			Node:     key.node,
			TimeMS:   run.lastMS,
			Level:    "warn",
			Source:   key.source,
			Line: fmt.Sprintf("gpuworks: %d log lines from %s to %s were dropped: member storage critical",
				run.lines,
				time.UnixMilli(run.firstMS).UTC().Format(time.RFC3339),
				time.UnixMilli(run.lastMS).UTC().Format(time.RFC3339)),
		})
	}
	return out
}

// SetStorageCritical installs the predicate that reports whether this member
// is the leader with critical storage headroom and no ok voter to hand off to
// (ADR 0109 decision 7). While it returns true, metrics are dropped and
// counted and logs are read and dropped with periodic warn gap markers.
func (o *Pipeline) SetStorageCritical(fn func() bool) {
	o.storageCritical = fn
}

// SetStorageLogMarkerInterval overrides how often gap markers are flushed
// while storage is critical (default 1 minute; for tests).
func (o *Pipeline) SetStorageLogMarkerInterval(d time.Duration) {
	if d > 0 {
		o.storageLogMarkerInterval = d
	}
}

func (o *Pipeline) isStorageCritical() bool {
	return o != nil && o.storageCritical != nil && o.storageCritical()
}

func (o *Pipeline) storageMarkerInterval() time.Duration {
	if o.storageLogMarkerInterval > 0 {
		return o.storageLogMarkerInterval
	}
	return defaultStorageLogMarkerInterval
}

// MetricsDropped is the total number of metric samples dropped (queue overflow
// or critical storage headroom).
func (o *Pipeline) MetricsDropped() int64 { return o.metricsDropped.Load() }

// MetricsStorageDropped is the number of metric samples dropped specifically
// because member storage headroom was critical.
func (o *Pipeline) MetricsStorageDropped() int64 { return o.metricsStorageDropped.Load() }

// LogsDropped is the total number of log lines dropped (queue overflow,
// cancelled wait, or critical storage headroom).
func (o *Pipeline) LogsDropped() int64 { return o.logDropped.Load() }

// LogsStorageDropped is the number of log lines dropped specifically because
// member storage headroom was critical.
func (o *Pipeline) LogsStorageDropped() int64 { return o.logStorageDropped.Load() }

// FlushStorageLogMarkers writes any pending critical-storage gap markers to
// logs.db immediately.
func (o *Pipeline) FlushStorageLogMarkers() {
	o.flushStorageLogMarkers(true)
}

func (o *Pipeline) flushStorageLogMarkers(force bool) {
	if o.logs == nil {
		return
	}
	markers := o.storageLogDrops.takeDue(o.clock(), o.storageMarkerInterval(), force)
	if len(markers) == 0 {
		return
	}
	// Best effort: if the disk is completely full, appending the marker fails
	// harmlessly without blocking telemetry readers.
	_ = o.logs.Append(markers)
}
