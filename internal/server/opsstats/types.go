// Package opsstats runs long-term operational statistics for usage analytics
// (ADR 0055, ADR 0103, ADR 0120): it accumulates finished requests, GPU
// samples, and held card time, writes deltas to the main database and local
// stats.db, rolls finished days up, backfills from the request log, imports
// legacy local stats.db rows once, and enforces data retention.
package opsstats

import (
	"context"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/obsreplica"
	"gpuworks.ai/gpuworks/internal/server/opsstats/opsmodel"
	"gpuworks.ai/gpuworks/internal/server/replicated"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
	"gpuworks.ai/gpuworks/internal/server/uxstore"
)

// Metric and drop-reason constants for dropped replicated statistics rows
// (GWKS-1140).
const (
	MetricStatsRowsDroppedTotal = "gpuworks_stats_rows_dropped_total"
	StatsDropReasonUnwritten    = "unwritten"
	StatsDropReasonForgotten    = "forgotten"
)

// The losses of the audit record (ADR 0104 decision 3).
const (
	MetricAuditDroppedTotal    = "gpuworks_audit_dropped_total"
	MetricAuditUnreportedTotal = "gpuworks_audit_unreported_total"
)

// Sentinel errors returned by store adapters.
var (
	ErrTokenWriteRolledBack      = opsmodel.ErrTokenWriteRolledBack
	ErrStatsWriteRolledBack      = opsmodel.ErrStatsWriteRolledBack
	ErrStopWriteNotSent          = opsmodel.ErrStopWriteNotSent
	ErrStaleSchedulingGeneration = opsmodel.ErrStaleSchedulingGeneration
)

// Value projection aliases shared with internal/server/store via opsmodel.
type (
	Retention            = opsmodel.Retention
	GPUCard              = opsmodel.GPUCard
	GPUHolding           = opsmodel.GPUHolding
	GPUTimeSnapshot      = opsmodel.GPUTimeSnapshot
	UsageRollupState     = opsmodel.UsageRollupState
	StatsRollupState     = opsmodel.StatsRollupState
	PendingUsage         = opsmodel.PendingUsage
	PendingStats         = opsmodel.PendingStats
	TokenFlush           = opsmodel.TokenFlush
	TokenFlushResult     = opsmodel.TokenFlushResult
	StatsFlush           = opsmodel.StatsFlush
	StatsFlushResult     = opsmodel.StatsFlushResult
	MeteringMinute       = opsmodel.MeteringMinute
	MeteringCommit       = opsmodel.MeteringCommit
	SchedulingCard       = opsmodel.SchedulingCard
	SchedulingDeployment = opsmodel.SchedulingDeployment
	SchedulingHour       = opsmodel.SchedulingHour
)

// Passes are the last maintenance results the status reports.
type Passes struct {
	RetainAt, RollupAt, FlushAt    time.Time
	RetainErr, RollupErr           string
	FlushErr                       string
	UsageRollupErr, UsageRetainErr string
	FlushRows                      int
	FlushMS                        int64
	LateRows                       int64
	UnresolvedWrites               int
	UnresolvedSince                time.Time
	DroppedStatsRows               int64
}

// TokenStore writes this process's metering_writers flushes on the member store.
type TokenStore interface {
	FlushTokenUsage(ctx context.Context, f TokenFlush) (TokenFlushResult, error)
	FlushStats(ctx context.Context, f StatsFlush) (StatsFlushResult, error)
}

// Store is the member-scoped store operations used by every cluster member.
type Store interface {
	replicated.Rows
	// AuditCounters is false in a build that keeps no audit events.
	AuditCounters() (opsmodel.AuditCounters, bool)
	DataRetentionSettingKey() string
	DefaultDataRetention(metricsRetention time.Duration, zone string) Retention
	DecodeDataRetention(fallback Retention) func(raw string) (Retention, error)
	EncodeDataRetention(r Retention) (string, error)
	EnsureDataRetention(fallback Retention) (Retention, bool, error)
	UsageRollupState(since time.Time) (UsageRollupState, error)
	StatsRollupState(ctx context.Context) (StatsRollupState, error)
	GPUTimeSnapshot(ctx context.Context) (GPUTimeSnapshot, error)
	ImportStatsQuality(ctx context.Context, importID string, delta map[rollup.QualityKey]rollup.Quality, loc *time.Location) error
	AddQualityBackfill(ctx context.Context, delta map[rollup.QualityKey]rollup.Quality, throughMS int64, done bool) error
	ImportStatsGPUs(ctx context.Context, importID string, delta map[rollup.GPUKey]rollup.GPU, models map[rollup.GPUKey]string, loc *time.Location) error
	EventRetentionCutoffHour(ctx context.Context, now time.Time) (time.Time, error)
	ImportSchedulingHoursMax(ctx context.Context, importID string, hours []SchedulingHour, cutoffMS int64, loc *time.Location) error
}

// TermStore is the leader-term-scoped store operations used by leader-only
// maintenance, backfill, and metering loops.
type TermStore interface {
	UsageRollupState(since time.Time) (UsageRollupState, error)
	StatsRollupState(ctx context.Context) (StatsRollupState, error)
	AddUsageBackfill(ctx context.Context, delta map[rollup.UsageKey]rollup.Usage, throughMS int64, done bool) error
	AddQualityBackfill(ctx context.Context, delta map[rollup.QualityKey]rollup.Quality, throughMS int64, done bool) error
	GPUTimeSnapshot(ctx context.Context) (GPUTimeSnapshot, error)
	LastMeteringMinute(ctx context.Context) (int64, error)
	CommitMeteringMinute(ctx context.Context, m MeteringMinute) (MeteringCommit, error)
	StatsRolledDays(ctx context.Context, from, to rollup.Day) (map[rollup.Day]bool, error)
	UsageDayRolled(ctx context.Context, day rollup.Day) (bool, error)
	RollupUsageDay(ctx context.Context, day rollup.Day, loc *time.Location) error
	StatsDayRolled(ctx context.Context, day rollup.Day) (bool, error)
	RollupStatsDay(ctx context.Context, day rollup.Day, loc *time.Location) error
	RetainUsage(ctx context.Context, hourlyCutoffMS int64, dailyCutoff rollup.Day) (int64, error)
	RetainStats(ctx context.Context, hourlyCutoffMS int64, dailyCutoff rollup.Day) (int64, error)
}

// Observability is the member-local observability pipeline hooks opsstats uses
// for sample hooks, retention, request-log backfill, and dropped-row metrics.
type Observability interface {
	OnSamples(fn func([]tsdb.Sample))
	IngestMetrics(source string, samples []proto.MetricSample)
	SetRequestLogLimits(maxAge time.Duration, maxBytes int64)
	RetainMetrics(ctx context.Context, cutoffMS int64) error
	RetainLogs(ctx context.Context, cutoffMS int64) error
	RetainReplicas(ctx context.Context, policy obsreplica.RetentionPolicy) error
	HasRequestLog() bool
	RequestDays() ([]uxstore.RequestDay, error)
	ScanRequestDay(ctx context.Context, day string, beforeMS int64, fn func(uxrecord.Request) error) error
}

// SchedulingActivity is the scheduling activity service hooks driven by
// leader-term usage maintenance.
type SchedulingActivity interface {
	ReplayContext(ctx context.Context, now time.Time) (read, dropped int, err error)
	RecomputeHistory(ctx context.Context, loc *time.Location) error
	Flush(ctx context.Context, final bool) error
	Reset()
}
