package opsstats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/opsstats/opsmodel"
	"gpuworks.ai/gpuworks/internal/server/replicated"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
)

type fakeOpsStore struct {
	mu           sync.Mutex
	settings     map[string]string
	retention    Retention
	liveSinceMS  int64
	lastMinute   int64
	tokenFlushes []TokenFlush
	statsFlushes []StatsFlush
	tokenErr     error
	statsErr     error
	snap         GPUTimeSnapshot
	audit        *opsmodel.AuditCounters // nil in a build without audit events
}

func (f *fakeOpsStore) AuditCounters() (opsmodel.AuditCounters, bool) {
	if f.audit == nil {
		return opsmodel.AuditCounters{}, false
	}
	return *f.audit, true
}

func newFakeOpsStore(now time.Time) *fakeOpsStore {
	return &fakeOpsStore{
		settings: map[string]string{},
		retention: Retention{
			MetricsHours: 72, LogsHours: 72,
			RequestLogDays: 7, RequestLogMaxMB: 2048,
			UsageHourlyDays: 31, UsageDailyDays: 400,
			StatsHourlyDays: 31, StatsDailyDays: 400,
			Quality: true, GPU: true, GPUTime: true, TimeZone: "UTC",
		},
		liveSinceMS: now.UnixMilli(),
	}
}

func (f *fakeOpsStore) LookupSettingRow(key string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.settings[key]
	return v, ok, nil
}

func (f *fakeOpsStore) SaveSettingRow(_ context.Context, key, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.settings[key] = value
	return nil
}

func (f *fakeOpsStore) SeedSettingRow(_ context.Context, key, value string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.settings[key]; ok {
		return false, nil
	}
	f.settings[key] = value
	return true, nil
}

func (f *fakeOpsStore) ReplaceSettingRow(_ context.Context, key, value string, unchanged func(raw string, found bool) bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, ok := f.settings[key]
	if !unchanged(raw, ok) {
		return replicated.ErrChanged
	}
	f.settings[key] = value
	return nil
}

func (f *fakeOpsStore) DataRetentionSettingKey() string { return "data_retention" }

func (f *fakeOpsStore) DefaultDataRetention(_ time.Duration, zone string) Retention {
	r := f.retention
	r.TimeZone = zone
	return r
}

func (f *fakeOpsStore) DecodeDataRetention(fallback Retention) func(string) (Retention, error) {
	return func(raw string) (Retention, error) {
		var out Retention
		if json.Unmarshal([]byte(raw), &out) == nil && out.TimeZone != "" {
			return out, nil
		}
		return fallback, nil
	}
}

func (f *fakeOpsStore) EncodeDataRetention(r Retention) (string, error) {
	b, err := json.Marshal(r)
	return string(b), err
}

func (f *fakeOpsStore) EnsureDataRetention(fallback Retention) (Retention, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if raw, ok := f.settings["data_retention"]; ok {
		var out Retention
		if json.Unmarshal([]byte(raw), &out) == nil {
			return out, false, nil
		}
	}
	b, _ := json.Marshal(fallback)
	f.settings["data_retention"] = string(b)
	return fallback, true, nil
}

func (f *fakeOpsStore) UsageRollupState(_ time.Time) (UsageRollupState, error) {
	return UsageRollupState{LiveSinceMS: f.liveSinceMS, BackfillDone: true}, nil
}

func (f *fakeOpsStore) StatsRollupState(context.Context) (StatsRollupState, error) {
	return StatsRollupState{QualityBackfillDone: true}, nil
}

func (f *fakeOpsStore) GPUTimeSnapshot(context.Context) (GPUTimeSnapshot, error) {
	return f.snap, nil
}

func (f *fakeOpsStore) FlushTokenUsage(_ context.Context, fl TokenFlush) (TokenFlushResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokenFlushes = append(f.tokenFlushes, fl)
	if f.tokenErr != nil {
		return TokenFlushResult{}, f.tokenErr
	}
	return TokenFlushResult{Rows: len(fl.Delta)}, nil
}

func (f *fakeOpsStore) FlushStats(_ context.Context, fl StatsFlush) (StatsFlushResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statsFlushes = append(f.statsFlushes, fl)
	if f.statsErr != nil {
		return StatsFlushResult{}, f.statsErr
	}
	return StatsFlushResult{QualityRows: len(fl.Quality), GPURows: len(fl.GPUs)}, nil
}

func (f *fakeOpsStore) ImportStatsQuality(context.Context, string, map[rollup.QualityKey]rollup.Quality, *time.Location) error {
	return nil
}
func (f *fakeOpsStore) AddUsageBackfill(context.Context, map[rollup.UsageKey]rollup.Usage, int64, bool) error {
	return nil
}
func (f *fakeOpsStore) AddQualityBackfill(context.Context, map[rollup.QualityKey]rollup.Quality, int64, bool) error {
	return nil
}
func (f *fakeOpsStore) ImportStatsGPUs(context.Context, string, map[rollup.GPUKey]rollup.GPU, map[rollup.GPUKey]string, *time.Location) error {
	return nil
}
func (f *fakeOpsStore) EventRetentionCutoffHour(context.Context, time.Time) (time.Time, error) {
	return time.Time{}, nil
}
func (f *fakeOpsStore) ImportSchedulingHoursMax(context.Context, string, []SchedulingHour, int64, *time.Location) error {
	return nil
}
func (f *fakeOpsStore) LastMeteringMinute(context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastMinute, nil
}
func (f *fakeOpsStore) CommitMeteringMinute(_ context.Context, m MeteringMinute) (MeteringCommit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastMinute = max(f.lastMinute, m.MinuteMS)
	return MeteringCommit{}, nil
}
func (f *fakeOpsStore) StatsRolledDays(context.Context, rollup.Day, rollup.Day) (map[rollup.Day]bool, error) {
	return map[rollup.Day]bool{}, nil
}
func (f *fakeOpsStore) UsageDayRolled(context.Context, rollup.Day) (bool, error) { return true, nil }
func (f *fakeOpsStore) RollupUsageDay(context.Context, rollup.Day, *time.Location) error {
	return nil
}
func (f *fakeOpsStore) StatsDayRolled(context.Context, rollup.Day) (bool, error) { return true, nil }
func (f *fakeOpsStore) RollupStatsDay(context.Context, rollup.Day, *time.Location) error {
	return nil
}
func (f *fakeOpsStore) RetainUsage(context.Context, int64, rollup.Day) (int64, error) { return 0, nil }
func (f *fakeOpsStore) RetainStats(context.Context, int64, rollup.Day) (int64, error) { return 0, nil }

func TestReadHeldCardsPureProjection(t *testing.T) {
	snap := GPUTimeSnapshot{
		Cards: []GPUCard{
			{NodeID: 1, NodeUUID: "node-1", Ident: "GPU-a", Index: 0, UUID: "GPU-a", Name: "H20", MemoryTotal: 96 << 30, Schedulable: true},
			{NodeID: 1, NodeUUID: "node-1", Ident: "GPU-b", Index: 1, UUID: "GPU-b", Name: "H20", MemoryTotal: 96 << 30, Ownership: "passthrough", Schedulable: true},
		},
		Holdings: []GPUHolding{
			{DeploymentID: 17, NodeID: 1, Idents: []string{"GPU-a"}, TenantID: 1, OwnerAccountID: 4},
			{DeploymentID: 21, NodeID: 1, Idents: []string{"GPU-a", "GPU-gone"}, VRAMLimitBytes: 24 << 30, TenantID: 2, OwnerAccountID: 9},
		},
	}
	got := ReadHeldCards(snap)
	wantCards := []rollup.Card{{Model: "H20", Schedulable: true}}
	if !reflect.DeepEqual(got.Cards, wantCards) {
		t.Fatalf("Cards = %+v, want %+v", got.Cards, wantCards)
	}
	wantInst := []rollup.CardHolding{
		{TenantID: 1, OwnerAccountID: 4, DeploymentID: 17, Cards: []rollup.HeldCard{{Model: "H20", Share: 1}}},
		{TenantID: 2, OwnerAccountID: 9, DeploymentID: 21, Cards: []rollup.HeldCard{{Model: "H20", Share: 0.25}}},
	}
	if !reflect.DeepEqual(got.Instances, wantInst) {
		t.Fatalf("Instances = %+v, want %+v", got.Instances, wantInst)
	}
}

func TestServiceTokenRollbackAndPendingResolution(t *testing.T) {
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	st := newFakeOpsStore(now)
	svc, err := New(Config{
		Settings:         replicated.NewGroup(slog.New(slog.DiscardHandler)),
		DataDir:          t.TempDir(),
		MetricsRetention: 72 * time.Hour,
		Since:            now,
		Member:           st,
		Term:             st,
		Tokens:           st,
		Log:              slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	svc.SetClock(func() time.Time { return now })

	svc.ObserveRequest(uxrecord.Request{
		DeploymentID: 7, APIKeyID: 3, Source: uxrecord.SourceAPI, Outcome: uxrecord.OutcomeOK,
		ReceivedMS: now.UnixMilli(), EndMS: 50, PromptTokens: 10, CompletionTokens: 5, Usage: true,
	})
	st.tokenErr = fmt.Errorf("%w: lock", ErrTokenWriteRolledBack)
	if err := svc.FlushUsage(t.Context(), false); !errors.Is(err, ErrTokenWriteRolledBack) {
		t.Fatalf("FlushUsage rollback err = %v", err)
	}
	if svc.PendingUsageCount() != 0 {
		t.Fatalf("rolled back write should not stay pending")
	}
	st.tokenErr = errors.New("outcome unknown")
	now = now.Add(time.Minute)
	if err := svc.FlushUsage(t.Context(), false); err == nil {
		t.Fatal("expected unknown-outcome error")
	}
	if svc.PendingUsageCount() != 1 {
		t.Fatalf("pending = %d, want 1", svc.PendingUsageCount())
	}
	st.tokenErr = nil
	now = now.Add(time.Minute)
	if err := svc.FlushUsage(t.Context(), false); err != nil {
		t.Fatalf("recovery FlushUsage: %v", err)
	}
	if svc.PendingUsageCount() != 0 {
		t.Fatalf("pending after recovery = %d, want 0", svc.PendingUsageCount())
	}
}

func TestNewRequiresMemberStore(t *testing.T) {
	if _, err := New(Config{DataDir: t.TempDir()}); err == nil {
		t.Fatal("expected error when Member store is nil")
	}
}
