package api

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/debuglog"
	"gpuworks.ai/gpuworks/internal/server/aihelper"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/monitor"
	"gpuworks.ai/gpuworks/internal/server/monitorapi"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
)

// sweepReached counts, per Deps field, the calls the sweep's handlers made
// into the recording fakes the rig wires for the dependencies a handler
// answers 2xx without (TestTheSweepWiresEveryDependencyAHandlerAnswersWithout):
// a read route that reached its fake ran its real path.
type sweepReached struct {
	mu sync.Mutex
	n  map[string]int
}

func (s *sweepReached) reach(field string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n[field]++
}

// unreached are the fields wired with a recording fake that no handler
// called.
func (s *sweepReached) unreached() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for field, n := range s.n {
		if n == 0 {
			out = append(out, field)
		}
	}
	sort.Strings(out)
	return out
}

// wireRecordingDeps wires, into d, a recording fake for each dependency a
// handler of a read route answers 2xx without. Each answers what its real
// counterpart answers for an installation with no data yet (empty lists,
// no notices, the report off), so the handler runs its path to the end;
// the diagnostics and the monitoring center are the real services over
// temporary storage.
func wireRecordingDeps(t *testing.T, d *Deps, st *store.Store) *sweepReached {
	t.Helper()
	reached := &sweepReached{n: map[string]int{}}
	for _, field := range []string{"AI", "AgentUpgrades.Errors", "Diagnostics", "LogsContext", "LogsHistogram", "LogsSearch", "MetricsQuery", "Monitor", "Notices", "RecentRejects", "UsageReport"} {
		reached.n[field] = 0
	}
	// The assistant is the token rig's fake (ai_test.go): no endpoint is
	// called; its findings are none.
	d.AI = reachingAI{AIService: d.AI, reached: reached}
	d.AgentUpgrades.Errors = func() map[string]string {
		reached.reach("AgentUpgrades.Errors")
		return map[string]string{}
	}
	d.Diagnostics = reachingDiagnostics{
		Diagnostics: diagnostics.NewManager(t.TempDir(), debuglog.New(slog.NewTextHandler(io.Discard, nil)), offlineNodes{}, testScope{st}, slog.New(slog.DiscardHandler)),
		reached:     reached,
	}
	d.LogsSearch = func(context.Context, LogsFilter) (LogsPage, error) {
		reached.reach("LogsSearch")
		return LogsPage{Items: []LogEntry{}}, nil
	}
	d.LogsContext = func(context.Context, LogsAnchor) (LogsWindow, error) {
		reached.reach("LogsContext")
		return LogsWindow{Items: []LogEntry{}}, nil
	}
	d.LogsHistogram = func(context.Context, LogsFilter, int64) (LogsBuckets, error) {
		reached.reach("LogsHistogram")
		return LogsBuckets{List: dto.NewList[LogsBucket](nil)}, nil
	}
	d.MetricsQuery = func(context.Context, string, map[string]string, int64, int64, int64) (MetricsAnswer, error) {
		reached.reach("MetricsQuery")
		return MetricsAnswer{Series: []dto.MonitorSeries{}}, nil
	}
	// The monitoring center is the real service over a real metric store:
	// a stand-in would answer /monitor/series without reading anything.
	// Its inventory is the rig's nodes, deployments and instances being
	// none, which the overview reads as an installation with nothing yet.
	samples, err := tsdb.OpenSQLite(filepath.Join(t.TempDir(), "sweep-tsdb.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = samples.Close() })
	d.Monitor = &reachingMonitor{MonitorService: sweepMonitorService{monitorapi.New(monitorapi.Deps{
		TSDB:           samples,
		Inventory:      func(context.Context) (monitor.Inventory, error) { return monitor.Inventory{}, nil },
		NotFound:       ErrMonitorDeploymentNotFound,
		SeriesTooLarge: ErrMonitorSeriesTooLarge,
		BadQuery:       ErrMonitorRequestsQueryInvalid,
	})}, reached: reached}
	d.Notices = &reachingNotices{fakeNotices: &fakeNotices{list: dto.NoticeList{Notices: []dto.Notice{}}}, reached: reached}
	d.RecentRejects = func() []dto.AgentReject {
		reached.reach("RecentRejects")
		return []dto.AgentReject{}
	}
	d.UsageReport = &reachingUsageReport{fakeUsageReport: &fakeUsageReport{}, reached: reached}
	return reached
}

type reachingDiagnostics struct {
	Diagnostics
	reached *sweepReached
}

func (r reachingDiagnostics) DebugStatus() (diagnostics.DebugSession, bool) {
	r.reached.reach("Diagnostics")
	return r.Diagnostics.DebugStatus()
}

// sweepMonitorService is monitorapi.Service as the API takes it, as the
// server adapts it: its view as of a range's end is a MonitorService too.
type sweepMonitorService struct{ *monitorapi.Service }

func (m sweepMonitorService) At(end time.Time) MonitorService {
	return sweepMonitorService{m.Service.At(end)}
}

type reachingMonitor struct {
	MonitorService
	reached *sweepReached
}

func (r *reachingMonitor) Overview(ctx context.Context, rng time.Duration) (dto.MonitorOverview, error) {
	r.reached.reach("Monitor")
	return r.MonitorService.Overview(ctx, rng)
}

func (r *reachingMonitor) Series(ctx context.Context, metric, by, fn string, rng, step time.Duration) ([]dto.MonitorSeries, dto.Coverage, error) {
	r.reached.reach("Monitor")
	return r.MonitorService.Series(ctx, metric, by, fn, rng, step)
}

func (r *reachingMonitor) At(end time.Time) MonitorService {
	return &reachingMonitor{MonitorService: r.MonitorService.At(end), reached: r.reached}
}

func (r *reachingMonitor) Metrics() []dto.MonitorMetricSeries {
	r.reached.reach("Monitor")
	return r.MonitorService.Metrics()
}

type reachingNotices struct {
	*fakeNotices
	reached *sweepReached
}

func (r *reachingNotices) List(tenant store.TenantID, userID uint) (dto.NoticeList, error) {
	r.reached.reach("Notices")
	list, err := r.fakeNotices.List(tenant, userID)
	if list.Notices == nil {
		// The notice service answers an empty list, never null.
		list.Notices = []dto.Notice{}
	}
	return list, err
}

type reachingUsageReport struct {
	*fakeUsageReport
	reached *sweepReached
}

func (r *reachingUsageReport) Status() dto.UsageReportStatus {
	r.reached.reach("UsageReport")
	return r.fakeUsageReport.Status()
}

type reachingAI struct {
	AIService
	reached *sweepReached
}

func (r reachingAI) InstanceFindings(instanceUUID string) ([]aihelper.Finding, error) {
	r.reached.reach("AI")
	return r.AIService.InstanceFindings(instanceUUID)
}
