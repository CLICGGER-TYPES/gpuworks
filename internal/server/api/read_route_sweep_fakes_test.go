package api

import (
	"context"
	"io"
	"log/slog"
	"net/http"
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
	d.Server = sweepAccessAddressServer{ServerSettings: d.Server}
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

type sweepAccessAddressServer struct {
	ServerSettings
}

func (s sweepAccessAddressServer) base() ServerSettings {
	if s.ServerSettings != nil {
		return s.ServerSettings
	}
	return StaticServerSettings{}
}

func (s sweepAccessAddressServer) LoopbackURL() string          { return s.base().LoopbackURL() }
func (s sweepAccessAddressServer) StorageDeniedPaths() []string { return s.base().StorageDeniedPaths() }
func (s sweepAccessAddressServer) Listen() dto.ServerListen     { return s.base().Listen() }
func (s sweepAccessAddressServer) UpdateListen(u dto.ServerListenUpdate, local string) (dto.ServerListen, error) {
	return s.base().UpdateListen(u, local)
}
func (s sweepAccessAddressServer) Restart() error                   { return s.base().Restart() }
func (s sweepAccessAddressServer) UpdateChannel() (string, bool)    { return s.base().UpdateChannel() }
func (s sweepAccessAddressServer) SetUpdateChannel(ch string) error { return s.base().SetUpdateChannel(ch) }
func (s sweepAccessAddressServer) AutoCheckUpdates() (bool, bool)   { return s.base().AutoCheckUpdates() }
func (s sweepAccessAddressServer) SetAutoCheckUpdates(on bool) error {
	return s.base().SetAutoCheckUpdates(on)
}
func (s sweepAccessAddressServer) InstallID() string          { return s.base().InstallID() }
func (s sweepAccessAddressServer) SelfUpgradeBlocker() string { return s.base().SelfUpgradeBlocker() }
func (s sweepAccessAddressServer) InstallDir() string         { return s.base().InstallDir() }
func (s sweepAccessAddressServer) RollbackResult(a, b string) (dto.ServerUpgradeProgress, error) {
	return s.base().RollbackResult(a, b)
}
func (s sweepAccessAddressServer) Upgrade(ctx context.Context, ar io.Reader, by string, target dto.ServerUpgradeSelection) (dto.ServerUpgradeStarted, error) {
	return s.base().Upgrade(ctx, ar, by, target)
}
func (s sweepAccessAddressServer) ReleaseRefusedByData(r, b string) error {
	return s.base().ReleaseRefusedByData(r, b)
}
func (s sweepAccessAddressServer) RaiseDataFileTenancy(v int) error {
	return s.base().RaiseDataFileTenancy(v)
}

func (sweepAccessAddressServer) AccessAddressStatus(context.Context) (dto.AccessAddressStatus, error) {
	return dto.AccessAddressStatus{Convergence: dto.AccessAddressConvergence{Buckets: []dto.AccessAddressConvergenceBucket{}}, Entries: []dto.AccessAddressEntry{}}, nil
}

func (sweepAccessAddressServer) CheckAccessAddress(_ context.Context, rawURL string) dto.AccessAddressCheck {
	return dto.AccessAddressCheck{OK: true, URL: rawURL, CheckedAt: time.Now().UTC(), Items: []dto.AccessAddressCheckItem{{ID: "format", Status: "pass"}}}
}

func (sweepAccessAddressServer) SaveAccessAddress(context.Context, string, string) (dto.AccessAddressSaveResponse, bool, error) {
	return dto.AccessAddressSaveResponse{}, false, nil
}

func (sweepAccessAddressServer) ClearAccessAddress(context.Context, string) error { return nil }

func (sweepAccessAddressServer) RetryAccessAddressReverted(context.Context, dto.AccessAddressRetryRequest, string) (dto.AccessAddressRetryResponse, error) {
	return dto.AccessAddressRetryResponse{Items: []dto.AccessAddressRetryItem{}}, nil
}

func (sweepAccessAddressServer) ServeEntryProof(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"kind": "single", "proof": "sweep"})
}
