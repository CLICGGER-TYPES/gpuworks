package obsingest

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/logstore"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
)

type spyTSDB struct {
	tsdb.Store
	mu      sync.Mutex
	samples []tsdb.Sample
}

func (s *spyTSDB) WriteBatch(samples []tsdb.Sample) error {
	s.mu.Lock()
	s.samples = append(s.samples, samples...)
	s.mu.Unlock()
	return nil
}

type spyLogs struct {
	logstore.Store
	mu      sync.Mutex
	entries []logstore.Entry
}

func (s *spyLogs) Append(entries []logstore.Entry) error {
	s.mu.Lock()
	s.entries = append(s.entries, entries...)
	s.mu.Unlock()
	return nil
}
func (s *spyLogs) snapshot() []logstore.Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]logstore.Entry, len(s.entries))
	copy(out, s.entries)
	return out
}

func TestStorageCriticalDropsMetricsAndCountsThem(t *testing.T) {
	td := &spyTSDB{}
	p := New(Stores{TSDB: td})
	var critical atomic.Bool
	p.SetStorageCritical(critical.Load)

	// Healthy -> written.
	p.IngestMetrics("node-1", []proto.MetricSample{{Metric: "gpu_util", Value: 50, TimeMS: 1000}})
	if len(td.samples) != 1 || p.MetricsStorageDropped() != 0 {
		t.Fatalf("healthy ingest: samples=%d dropped=%d", len(td.samples), p.MetricsStorageDropped())
	}

	// Critical -> dropped and counted, nothing written to tsdb.
	critical.Store(true)
	p.IngestMetrics("node-1", []proto.MetricSample{
		{Metric: "gpu_util", Value: 60, TimeMS: 2000},
		{Metric: "gpu_util", Value: 70, TimeMS: 3000},
	})
	if len(td.samples) != 1 || p.MetricsStorageDropped() != 2 || p.MetricsDropped() != 2 {
		t.Fatalf("critical ingest: samples=%d storageDropped=%d dropped=%d", len(td.samples), p.MetricsStorageDropped(), p.MetricsDropped())
	}

	// Recovered -> resumes writing.
	critical.Store(false)
	p.IngestMetrics("node-1", []proto.MetricSample{{Metric: "gpu_util", Value: 80, TimeMS: 4000}})
	if len(td.samples) != 2 {
		t.Fatalf("recovered ingest: samples=%d, want 2", len(td.samples))
	}
}

func TestStorageCriticalDropsLogsAndWritesGapMarkers(t *testing.T) {
	ls := &spyLogs{}
	p := New(Stores{Logs: ls})
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }
	p.SetStorageLogMarkerInterval(30 * time.Second)
	var critical atomic.Bool
	critical.Store(true)
	p.SetStorageCritical(critical.Load)

	t1 := time.Date(2026, 12, 19, 10, 0, 1, 0, time.UTC).UnixMilli()
	t2 := time.Date(2026, 12, 19, 10, 0, 5, 0, time.UTC).UnixMilli()
	t3 := time.Date(2026, 12, 19, 10, 0, 40, 0, time.UTC).UnixMilli()

	// Both telemetry stream (IngestLogsWait) and ctrl channel (IngestLogs) drop without error.
	if err := p.IngestLogsWait(t.Context(), "node-1", []proto.LogLine{
		{Instance: "inst-a", TimeMS: t1, Level: "info", Line: "line 1"},
		{Instance: "inst-a", TimeMS: t2, Level: "info", Line: "line 2"},
	}); err != nil {
		t.Fatalf("IngestLogsWait returned err while critical: %v", err)
	}
	p.IngestLogs("node-1", []proto.LogLine{
		{Instance: "inst-a", Source: "agent", TimeMS: t1, Level: "info", Line: "agent 1"},
	})
	if p.LogsStorageDropped() != 3 || p.LogsDropped() != 3 {
		t.Fatalf("dropped = %d/%d, want 3/3", p.LogsStorageDropped(), p.LogsDropped())
	}
	// Period has not elapsed yet -> no raw lines stored.
	if got := ls.snapshot(); len(got) != 0 {
		t.Fatalf("expected 0 stored rows before marker interval, got %+v", got)
	}

	// Advance past marker interval -> periodic warn markers written per (instance, source).
	now = now.Add(35 * time.Second)
	if err := p.IngestLogsWait(t.Context(), "node-1", []proto.LogLine{
		{Instance: "inst-a", TimeMS: t3, Level: "info", Line: "line 3"},
	}); err != nil {
		t.Fatal(err)
	}
	got := ls.snapshot()
	if len(got) != 2 {
		t.Fatalf("periodic markers = %d (%+v), want 2", len(got), got)
	}
	// Sorted by (node, instance, source): "agent" before "instance".
	if got[0].Source != "agent" || got[0].Level != "warn" ||
		got[0].Line != "gpuworks: 1 log lines from 2026-12-19T10:00:01Z to 2026-12-19T10:00:01Z were dropped: member storage critical" {
		t.Fatalf("agent marker = %+v", got[0])
	}
	if got[1].Source != logstore.SourceInstance || got[1].Level != "warn" ||
		got[1].Line != "gpuworks: 3 log lines from 2026-12-19T10:00:01Z to 2026-12-19T10:00:40Z were dropped: member storage critical" {
		t.Fatalf("instance marker = %+v", got[1])
	}

	// Drop one more line, then recover -> recovery marker must precede surviving line.
	t4 := time.Date(2026, 12, 19, 10, 0, 50, 0, time.UTC).UnixMilli()
	t5 := time.Date(2026, 12, 19, 10, 1, 0, 0, time.UTC).UnixMilli()
	_ = p.IngestLogsWait(t.Context(), "node-1", []proto.LogLine{{Instance: "inst-a", TimeMS: t4, Level: "info", Line: "dropped 4"}})
	critical.Store(false)
	if err := p.IngestLogsWait(t.Context(), "node-1", []proto.LogLine{{Instance: "inst-a", TimeMS: t5, Level: "info", Line: "survived"}}); err != nil {
		t.Fatal(err)
	}
	got = ls.snapshot()
	if len(got) != 4 {
		t.Fatalf("after recovery len = %d (%+v), want 4", len(got), got)
	}
	if !strings.Contains(got[2].Line, "1 log lines from 2026-12-19T10:00:50Z to 2026-12-19T10:00:50Z were dropped: member storage critical") {
		t.Fatalf("recovery marker = %+v", got[2])
	}
	if got[3].Line != "survived" {
		t.Fatalf("surviving line = %+v, want survived", got[3])
	}
}

func TestQueuedTelemetryIngestNeverBlocksWhileStorageCritical(t *testing.T) {
	p, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	var critical atomic.Bool
	critical.Store(true)
	p.SetStorageCritical(critical.Load)
	p.SetStorageLogMarkerInterval(10 * time.Millisecond)

	// Even before RunLogs starts (or if queue were full), IngestLogsWait must
	// return immediately without backpressure while storage is critical.
	for i := 0; i < logIngestQueueChunks*3; i++ {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		err := p.IngestLogsWait(ctx, "node-1", []proto.LogLine{{
			Instance: "inst-1",
			TimeMS:   time.Date(2026, 12, 19, 11, 0, 0, 0, time.UTC).UnixMilli(),
			Level:    "info",
			Line:     "flood",
		}})
		cancel()
		if err != nil {
			t.Fatalf("batch %d blocked/failed: %v", i, err)
		}
	}
	if p.LogsStorageDropped() != int64(logIngestQueueChunks*3) {
		t.Fatalf("LogsStorageDropped = %d, want %d", p.LogsStorageDropped(), logIngestQueueChunks*3)
	}

	// Start RunLogs and recover: the gap marker and new log line land in logs.db.
	runCtx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.RunLogs(runCtx)
	}()
	critical.Store(false)
	if err := p.IngestLogsWait(t.Context(), "node-1", []proto.LogLine{{
		Instance: "inst-1",
		TimeMS:   time.Date(2026, 12, 19, 11, 1, 0, 0, time.UTC).UnixMilli(),
		Level:    "info",
		Line:     "after-recovery",
	}}); err != nil {
		t.Fatal(err)
	}
	cancel()
	<-done

	res, err := p.Logs().Search(logstore.Filter{Instance: "inst-1", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var sawMarker, sawRecovered bool
	for _, e := range res.Entries {
		if e.Level == "warn" && strings.Contains(e.Line, "were dropped: member storage critical") {
			sawMarker = true
		}
		if e.Line == "after-recovery" {
			sawRecovered = true
		}
	}
	if !sawMarker || !sawRecovered {
		t.Fatalf("after recovery entries = %+v (sawMarker=%v sawRecovered=%v)", res.Entries, sawMarker, sawRecovered)
	}
}

func TestStorageDropTrackerForceFlushResetsWindow(t *testing.T) {
	var tr storageDropTracker
	t0 := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	tr.record("n1", []proto.LogLine{{Instance: "i1", TimeMS: t0.UnixMilli(), Line: "a"}}, t0.UnixMilli())
	// Forced flush on recovery emits immediately and clears lastFlush.
	if got := tr.takeDue(t0, time.Minute, true); len(got) != 1 {
		t.Fatalf("force takeDue = %+v, want 1", got)
	}
	// A later critical episode starts a fresh interval (does not flush immediately).
	t1 := t0.Add(10 * time.Minute)
	tr.record("n1", []proto.LogLine{{Instance: "i1", TimeMS: t1.UnixMilli(), Line: "b"}}, t1.UnixMilli())
	if got := tr.takeDue(t1, time.Minute, false); len(got) != 0 {
		t.Fatalf("first non-force takeDue after recovery = %+v, want nil", got)
	}
	if got := tr.takeDue(t1.Add(time.Minute), time.Minute, false); len(got) != 1 {
		t.Fatalf("periodic takeDue after interval = %+v, want 1", got)
	}
}
