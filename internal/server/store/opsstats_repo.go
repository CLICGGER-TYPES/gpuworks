package store

import (
	"context"
	"errors"
	"time"

	"gpuworks.ai/gpuworks/internal/server/opsstats/opsmodel"
	"gpuworks.ai/gpuworks/internal/server/rollup"
)

var errNilOpsStatsStore = errors.New("opsstats store is nil")

// OpsStatsRepo adapts *Store to opsmodel.Store, opsmodel.TokenStore, and
// opsmodel.TermStore without leaking GORM entities into opsmodel.
type OpsStatsRepo struct {
	st *Store
}

// OpsStatsRepo returns the store-backed repository for operational statistics.
func (s *Store) OpsStatsRepo() *OpsStatsRepo {
	if s == nil {
		return nil
	}
	return &OpsStatsRepo{st: s}
}

// DataRetentionToOpsStats converts a store.DataRetention to opsmodel.Retention.
func DataRetentionToOpsStats(r DataRetention) opsmodel.Retention {
	return opsmodel.Retention{
		MetricsHours:    r.MetricsHours,
		LogsHours:       r.LogsHours,
		RequestLogDays:  r.RequestLogDays,
		RequestLogMaxMB: r.RequestLogMaxMB,
		UsageHourlyDays: r.UsageHourlyDays,
		UsageDailyDays:  r.UsageDailyDays,
		StatsHourlyDays: r.StatsHourlyDays,
		StatsDailyDays:  r.StatsDailyDays,
		Quality:         r.Quality,
		GPU:             r.GPU,
		GPUTime:         r.GPUTime,
		TimeZone:        r.TimeZone,
	}
}

// DataRetentionFromOpsStats converts an opsmodel.Retention to store.DataRetention.
func DataRetentionFromOpsStats(r opsmodel.Retention) DataRetention {
	return DataRetention{
		MetricsHours:    r.MetricsHours,
		LogsHours:       r.LogsHours,
		RequestLogDays:  r.RequestLogDays,
		RequestLogMaxMB: r.RequestLogMaxMB,
		UsageHourlyDays: r.UsageHourlyDays,
		UsageDailyDays:  r.UsageDailyDays,
		StatsHourlyDays: r.StatsHourlyDays,
		StatsDailyDays:  r.StatsDailyDays,
		Quality:         r.Quality,
		GPU:             r.GPU,
		GPUTime:         r.GPUTime,
		TimeZone:        r.TimeZone,
	}
}

// GPUTimeSnapshotToOpsStats converts a store.GPUTimeSnapshot into opsstats's
// pure value snapshot, evaluating Node.CardTakesWork for every card.
func GPUTimeSnapshotToOpsStats(snap GPUTimeSnapshot) opsmodel.GPUTimeSnapshot {
	cards := make([]opsmodel.GPUCard, len(snap.Cards))
	for i, c := range snap.Cards {
		host := snap.NodeHosts[c.NodeID]
		cards[i] = opsmodel.GPUCard{
			NodeID:      c.NodeID,
			NodeUUID:    snap.NodeUUIDs[c.NodeID],
			Index:       c.Index,
			UUID:        c.UUID,
			Name:        c.Name,
			Ident:       c.Ident,
			Ownership:   c.Ownership,
			MemoryTotal: c.MemoryTotal,
			Schedulable: host.CardTakesWork(c),
		}
	}
	holdings := make([]opsmodel.GPUHolding, len(snap.Holdings))
	for i, h := range snap.Holdings {
		holdings[i] = opsmodel.GPUHolding{
			DeploymentID:   h.DeploymentID,
			NodeID:         h.NodeID,
			Idents:         h.Idents,
			VRAMLimitBytes: h.VRAMLimitBytes,
			TenantID:       uint(h.TenantID),
			OwnerAccountID: h.OwnerAccountID,
		}
	}
	return opsmodel.GPUTimeSnapshot{Cards: cards, Holdings: holdings}
}

func mapOpsStatsErr(err error) error {
	if err == nil {
		return nil
	}
	var sentinels []error
	if errors.Is(err, ErrTokenWriteRolledBack) {
		sentinels = append(sentinels, opsmodel.ErrTokenWriteRolledBack)
	}
	if errors.Is(err, ErrStatsWriteRolledBack) {
		sentinels = append(sentinels, opsmodel.ErrStatsWriteRolledBack)
	}
	if errors.Is(err, ErrStopWriteNotSent) {
		sentinels = append(sentinels, opsmodel.ErrStopWriteNotSent)
	}
	if errors.Is(err, ErrStaleSchedulingGeneration) {
		sentinels = append(sentinels, opsmodel.ErrStaleSchedulingGeneration)
	}
	if len(sentinels) == 0 {
		return err
	}
	return errors.Join(append(sentinels, err)...)
}

// AuditCounters is Store.AuditCounters.
func (r *OpsStatsRepo) AuditCounters() (opsmodel.AuditCounters, bool) {
	if r == nil || r.st == nil {
		return opsmodel.AuditCounters{}, false
	}
	return r.st.AuditCounters()
}

func (r *OpsStatsRepo) LookupSettingRow(key string) (string, bool, error) {
	if r == nil || r.st == nil {
		return "", false, errNilOpsStatsStore
	}
	return r.st.LookupSettingRow(key)
}

func (r *OpsStatsRepo) SaveSettingRow(ctx context.Context, key, value string) error {
	if r == nil || r.st == nil {
		return errNilOpsStatsStore
	}
	return r.st.SaveSettingRow(ctx, key, value)
}

func (r *OpsStatsRepo) SeedSettingRow(ctx context.Context, key, value string) (bool, error) {
	if r == nil || r.st == nil {
		return false, errNilOpsStatsStore
	}
	return r.st.SeedSettingRow(ctx, key, value)
}

func (r *OpsStatsRepo) ReplaceSettingRow(ctx context.Context, key, value string, unchanged func(raw string, found bool) bool) error {
	if r == nil || r.st == nil {
		return errNilOpsStatsStore
	}
	return r.st.ReplaceSettingRow(ctx, key, value, unchanged)
}

func (r *OpsStatsRepo) DataRetentionSettingKey() string { return string(SettingDataRetention) }

func (r *OpsStatsRepo) DefaultDataRetention(metricsRetention time.Duration, zone string) opsmodel.Retention {
	return DataRetentionToOpsStats(DefaultDataRetention(metricsRetention, zone))
}

func (r *OpsStatsRepo) DecodeDataRetention(fallback opsmodel.Retention) func(raw string) (opsmodel.Retention, error) {
	dec := DecodeDataRetention(DataRetentionFromOpsStats(fallback))
	return func(raw string) (opsmodel.Retention, error) {
		out, err := dec(raw)
		return DataRetentionToOpsStats(out), err
	}
}

func (r *OpsStatsRepo) EncodeDataRetention(ret opsmodel.Retention) (string, error) {
	return EncodeDataRetention(DataRetentionFromOpsStats(ret))
}

func (r *OpsStatsRepo) EnsureDataRetention(fallback opsmodel.Retention) (opsmodel.Retention, bool, error) {
	if r == nil || r.st == nil {
		return opsmodel.Retention{}, false, errNilOpsStatsStore
	}
	cur, created, err := r.st.EnsureDataRetention(DataRetentionFromOpsStats(fallback))
	return DataRetentionToOpsStats(cur), created, err
}

func (r *OpsStatsRepo) UsageRollupState(since time.Time) (opsmodel.UsageRollupState, error) {
	if r == nil || r.st == nil {
		return opsmodel.UsageRollupState{}, errNilOpsStatsStore
	}
	st, err := r.st.UsageRollupState(since)
	if err != nil {
		return opsmodel.UsageRollupState{}, err
	}
	return opsmodel.UsageRollupState{
		LiveSinceMS:       st.LiveSinceMS,
		BackfillThroughMS: st.BackfillThroughMS,
		BackfillDone:      st.BackfillDone,
	}, nil
}

func (r *OpsStatsRepo) StatsRollupState(ctx context.Context) (opsmodel.StatsRollupState, error) {
	if r == nil || r.st == nil {
		return opsmodel.StatsRollupState{}, errNilOpsStatsStore
	}
	st, err := r.st.StatsRollupState(ctx)
	if err != nil {
		return opsmodel.StatsRollupState{}, err
	}
	return opsmodel.StatsRollupState{
		QualityBackfillThroughMS: st.QualityBackfillThroughMS,
		QualityBackfillDone:      st.QualityBackfillDone,
	}, nil
}

func (r *OpsStatsRepo) GPUTimeSnapshot(ctx context.Context) (opsmodel.GPUTimeSnapshot, error) {
	if r == nil || r.st == nil {
		return opsmodel.GPUTimeSnapshot{}, errNilOpsStatsStore
	}
	snap, err := r.st.GPUTimeSnapshot(ctx)
	if err != nil {
		return opsmodel.GPUTimeSnapshot{}, err
	}
	return GPUTimeSnapshotToOpsStats(snap), nil
}

func pendingUsageToStore(in []opsmodel.PendingUsage) []PendingUsage {
	if len(in) == 0 {
		return nil
	}
	out := make([]PendingUsage, len(in))
	for i, p := range in {
		out[i] = PendingUsage{Stamp: p.Stamp, Delta: p.Delta}
	}
	return out
}

func pendingStatsToStore(in []opsmodel.PendingStats) []PendingStats {
	if len(in) == 0 {
		return nil
	}
	out := make([]PendingStats, len(in))
	for i, p := range in {
		out[i] = PendingStats{Stamp: p.Stamp, Quality: p.Quality, GPUs: p.GPUs, Models: p.Models}
	}
	return out
}

func (r *OpsStatsRepo) FlushTokenUsage(ctx context.Context, f opsmodel.TokenFlush) (opsmodel.TokenFlushResult, error) {
	if r == nil || r.st == nil {
		return opsmodel.TokenFlushResult{}, errNilOpsStatsStore
	}
	out, err := r.st.FlushTokenUsage(ctx, TokenFlush{
		Writer:       f.Writer,
		MemberID:     f.MemberID,
		AtMS:         f.AtMS,
		Stamp:        f.Stamp,
		Delta:        f.Delta,
		Pending:      pendingUsageToStore(f.Pending),
		PendingStats: pendingStatsToStore(f.PendingStats),
		Final:        f.Final,
		RowSeen:      f.RowSeen,
	})
	return opsmodel.TokenFlushResult{
		Rows:                  out.Rows,
		LateRows:              out.LateRows,
		Resolved:              out.Resolved,
		Dropped:               out.Dropped,
		DroppedRows:           out.DroppedRows,
		DroppedRequests:       out.DroppedRequests,
		DroppedRecordedHourMS: out.DroppedRecordedHourMS,
		DroppedStats:          out.DroppedStats,
		DroppedStatsRows:      out.DroppedStatsRows,
	}, mapOpsStatsErr(err)
}

func (r *OpsStatsRepo) FlushStats(ctx context.Context, f opsmodel.StatsFlush) (opsmodel.StatsFlushResult, error) {
	if r == nil || r.st == nil {
		return opsmodel.StatsFlushResult{}, errNilOpsStatsStore
	}
	out, err := r.st.FlushStats(ctx, StatsFlush{
		Writer:       f.Writer,
		MemberID:     f.MemberID,
		AtMS:         f.AtMS,
		Stamp:        f.Stamp,
		Quality:      f.Quality,
		GPUs:         f.GPUs,
		Models:       f.Models,
		PendingUsage: pendingUsageToStore(f.PendingUsage),
		PendingStats: pendingStatsToStore(f.PendingStats),
		Final:        f.Final,
		RowSeen:      f.RowSeen,
	})
	return opsmodel.StatsFlushResult{
		QualityRows:           out.QualityRows,
		GPURows:               out.GPURows,
		ResolvedStats:         out.ResolvedStats,
		DroppedStats:          out.DroppedStats,
		DroppedStatsRows:      out.DroppedStatsRows,
		UsageRows:             out.UsageRows,
		LateUsageRows:         out.LateUsageRows,
		ResolvedUsage:         out.ResolvedUsage,
		DroppedUsage:          out.DroppedUsage,
		DroppedUsageRows:      out.DroppedUsageRows,
		DroppedUsageRequests:  out.DroppedUsageRequests,
		DroppedRecordedHourMS: out.DroppedRecordedHourMS,
	}, mapOpsStatsErr(err)
}

func (r *OpsStatsRepo) ImportStatsQuality(ctx context.Context, importID string, delta map[rollup.QualityKey]rollup.Quality, loc *time.Location) error {
	if r == nil || r.st == nil {
		return errNilOpsStatsStore
	}
	return r.st.ImportStatsQuality(ctx, importID, delta, loc)
}

func (r *OpsStatsRepo) AddUsageBackfill(ctx context.Context, delta map[rollup.UsageKey]rollup.Usage, throughMS int64, done bool) error {
	if r == nil || r.st == nil {
		return errNilOpsStatsStore
	}
	return r.st.AddUsageBackfill(ctx, delta, throughMS, done)
}

func (r *OpsStatsRepo) AddQualityBackfill(ctx context.Context, delta map[rollup.QualityKey]rollup.Quality, throughMS int64, done bool) error {
	if r == nil || r.st == nil {
		return errNilOpsStatsStore
	}
	return r.st.AddQualityBackfill(ctx, delta, throughMS, done)
}

func (r *OpsStatsRepo) ImportStatsGPUs(ctx context.Context, importID string, delta map[rollup.GPUKey]rollup.GPU, models map[rollup.GPUKey]string, loc *time.Location) error {
	if r == nil || r.st == nil {
		return errNilOpsStatsStore
	}
	return r.st.ImportStatsGPUs(ctx, importID, delta, models, loc)
}

func (r *OpsStatsRepo) EventRetentionCutoffHour(ctx context.Context, now time.Time) (time.Time, error) {
	if r == nil || r.st == nil {
		return time.Time{}, errNilOpsStatsStore
	}
	return r.st.EventRetentionCutoffHour(ctx, now)
}

func (r *OpsStatsRepo) ImportSchedulingHoursMax(ctx context.Context, importID string, hours []opsmodel.SchedulingHour, cutoffMS int64, loc *time.Location) error {
	if r == nil || r.st == nil {
		return errNilOpsStatsStore
	}
	converted := make([]SchedulingHour, len(hours))
	for i, h := range hours {
		cards := make([]SchedulingCard, len(h.Cards))
		for j, c := range h.Cards {
			cards[j] = SchedulingCard{NodeUUID: c.NodeUUID, GPU: c.GPU, Switches: c.Switches}
		}
		deps := make([]SchedulingDeployment, len(h.Deployments))
		for j, d := range h.Deployments {
			deps[j] = SchedulingDeployment{
				DeploymentID: d.DeploymentID, AwakeSeconds: d.AwakeSeconds, PresentSeconds: d.PresentSeconds,
				Yielded: d.Yielded, YieldedTo: d.YieldedTo, Wakes: d.Wakes,
			}
		}
		converted[i] = SchedulingHour{HourMS: h.HourMS, Reasons: h.Reasons, Cards: cards, Deployments: deps}
	}
	return r.st.ImportSchedulingHoursMax(ctx, importID, converted, cutoffMS, loc)
}

func (r *OpsStatsRepo) LastMeteringMinute(ctx context.Context) (int64, error) {
	if r == nil || r.st == nil {
		return 0, errNilOpsStatsStore
	}
	return r.st.LastMeteringMinute(ctx)
}

func (r *OpsStatsRepo) CommitMeteringMinute(ctx context.Context, m opsmodel.MeteringMinute) (opsmodel.MeteringCommit, error) {
	if r == nil || r.st == nil {
		return opsmodel.MeteringCommit{}, errNilOpsStatsStore
	}
	out, err := r.st.CommitMeteringMinute(ctx, MeteringMinute{
		Writer:      m.Writer,
		NowMS:       m.NowMS,
		LiveSinceMS: m.LiveSinceMS,
		MinuteMS:    m.MinuteMS,
		Sampled:     m.Sampled,
		Card:        m.Card,
	})
	return opsmodel.MeteringCommit{
		CardRows:     out.CardRows,
		LateCardRows: out.LateCardRows,
		Closed:       out.Closed,
		Forgotten:    out.Forgotten,
	}, mapOpsStatsErr(err)
}

func (r *OpsStatsRepo) StatsRolledDays(ctx context.Context, from, to rollup.Day) (map[rollup.Day]bool, error) {
	if r == nil || r.st == nil {
		return nil, errNilOpsStatsStore
	}
	return r.st.StatsRolledDays(ctx, from, to)
}

func (r *OpsStatsRepo) UsageDayRolled(ctx context.Context, day rollup.Day) (bool, error) {
	if r == nil || r.st == nil {
		return false, errNilOpsStatsStore
	}
	return r.st.UsageDayRolled(ctx, day)
}

func (r *OpsStatsRepo) RollupUsageDay(ctx context.Context, day rollup.Day, loc *time.Location) error {
	if r == nil || r.st == nil {
		return errNilOpsStatsStore
	}
	return r.st.RollupUsageDay(ctx, day, loc)
}

func (r *OpsStatsRepo) StatsDayRolled(ctx context.Context, day rollup.Day) (bool, error) {
	if r == nil || r.st == nil {
		return false, errNilOpsStatsStore
	}
	return r.st.StatsDayRolled(ctx, day)
}

func (r *OpsStatsRepo) RollupStatsDay(ctx context.Context, day rollup.Day, loc *time.Location) error {
	if r == nil || r.st == nil {
		return errNilOpsStatsStore
	}
	return r.st.RollupStatsDay(ctx, day, loc)
}

func (r *OpsStatsRepo) RetainUsage(ctx context.Context, hourlyCutoffMS int64, dailyCutoff rollup.Day) (int64, error) {
	if r == nil || r.st == nil {
		return 0, errNilOpsStatsStore
	}
	return r.st.RetainUsage(ctx, hourlyCutoffMS, dailyCutoff)
}

func (r *OpsStatsRepo) RetainStats(ctx context.Context, hourlyCutoffMS int64, dailyCutoff rollup.Day) (int64, error) {
	if r == nil || r.st == nil {
		return 0, errNilOpsStatsStore
	}
	return r.st.RetainStats(ctx, hourlyCutoffMS, dailyCutoff)
}
