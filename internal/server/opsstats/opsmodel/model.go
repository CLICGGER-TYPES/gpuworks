// Package opsmodel holds the pure value projections and sentinel errors shared
// between internal/server/opsstats and internal/server/store without creating
// a test-import cycle through internal/server/replicated.
package opsmodel

import (
	"errors"
	"fmt"
	"time"

	"gpuworks.ai/gpuworks/internal/server/rollup"
)

// Sentinel errors returned by store adapters.
var (
	ErrTokenWriteRolledBack      = errors.New("token write rolled back")
	ErrStatsWriteRolledBack      = errors.New("statistics write rolled back")
	ErrStopWriteNotSent          = errors.New("not sent: the member is stopping and found no database leader for the write")
	ErrStaleSchedulingGeneration = errors.New("scheduling generation changed")
)

// Retention is how long the platform keeps each kind of observation and
// statistic, and the time zone days are counted in.
type Retention struct {
	MetricsHours    int
	LogsHours       int
	RequestLogDays  int
	RequestLogMaxMB int
	UsageHourlyDays int
	UsageDailyDays  int
	StatsHourlyDays int
	StatsDailyDays  int
	Quality         bool
	GPU             bool
	GPUTime         bool
	TimeZone        string
}

// Location is the statistics time zone.
func (r Retention) Location() (*time.Location, error) {
	if r.TimeZone == "" {
		return nil, fmt.Errorf("no time zone")
	}
	return time.LoadLocation(r.TimeZone)
}

// GPUCard is a lean projection of an online node's card for card-time
// sampling and GPU row model naming.
type GPUCard struct {
	NodeID      uint
	NodeUUID    string
	Index       int
	UUID        string
	Name        string
	Ident       string
	Ownership   string
	MemoryTotal int64
	// Schedulable reports whether the node's runtime admits work on this card
	// (Node.CardTakesWork).
	Schedulable bool
}

// GPUHolding is an awake instance holding cards on an online node.
type GPUHolding struct {
	DeploymentID   uint
	NodeID         uint
	Idents         []string
	VRAMLimitBytes int64
	TenantID       uint
	OwnerAccountID uint
}

// GPUTimeSnapshot is what the card-time sampler reads once a minute.
type GPUTimeSnapshot struct {
	Cards    []GPUCard
	Holdings []GPUHolding
}

// UsageRollupState is the replicated token-usage backfill checkpoint and the
// timestamp when live accumulation began.
type UsageRollupState struct {
	LiveSinceMS       int64
	BackfillThroughMS int64
	BackfillDone      bool
}

// StatsRollupState is the replicated service-quality backfill checkpoint.
type StatsRollupState struct {
	QualityBackfillThroughMS int64
	QualityBackfillDone      bool
}

// PendingUsage is a token write whose commit outcome was unknown when it failed.
type PendingUsage struct {
	Stamp int64
	Delta map[rollup.UsageKey]rollup.Usage
}

// PendingStats is a service quality and GPU write whose commit outcome was
// unknown when it failed.
type PendingStats struct {
	Stamp   int64
	Quality map[rollup.QualityKey]rollup.Quality
	GPUs    map[rollup.GPUKey]rollup.GPU
	Models  map[rollup.GPUKey]string
}

// TokenFlush is one minute's write of a metering writer.
type TokenFlush struct {
	Writer       string
	MemberID     int64
	AtMS         int64
	Stamp        int64
	Delta        map[rollup.UsageKey]rollup.Usage
	Pending      []PendingUsage
	PendingStats []PendingStats
	Final        bool
	RowSeen      bool
}

// TokenFlushResult is what a FlushTokenUsage call wrote and resolved.
type TokenFlushResult struct {
	Rows, LateRows        int
	Resolved              int
	Dropped               int
	DroppedRows           int
	DroppedRequests       int64
	DroppedRecordedHourMS int64
	DroppedStats          int
	DroppedStatsRows      int
}

// StatsFlush is one member's periodic flush of service quality and GPU
// utilization deltas into the replicated database.
type StatsFlush struct {
	Writer       string
	MemberID     int64
	AtMS         int64
	Stamp        int64
	Quality      map[rollup.QualityKey]rollup.Quality
	GPUs         map[rollup.GPUKey]rollup.GPU
	Models       map[rollup.GPUKey]string
	PendingUsage []PendingUsage
	PendingStats []PendingStats
	Final        bool
	RowSeen      bool
}

// StatsFlushResult is what a FlushStats call wrote and resolved.
type StatsFlushResult struct {
	QualityRows           int
	GPURows               int
	ResolvedStats         int
	DroppedStats          int
	DroppedStatsRows      int
	UsageRows             int
	LateUsageRows         int
	ResolvedUsage         int
	DroppedUsage          int
	DroppedUsageRows      int
	DroppedUsageRequests  int64
	DroppedRecordedHourMS int64
}

// MeteringMinute is what the scheduling leader's minute writes.
type MeteringMinute struct {
	Writer      string
	NowMS       int64
	LiveSinceMS int64
	MinuteMS    int64
	Sampled     bool
	Card        rollup.CardTimeSample
}

// MeteringCommit is what a CommitMeteringMinute call did.
type MeteringCommit struct {
	CardRows, LateCardRows int
	Closed                 []int64
	Forgotten              int
}

// SchedulingCard is one card's switch count in a scheduling activity hour.
type SchedulingCard struct {
	NodeUUID string
	GPU      int
	Switches int64
}

// SchedulingDeployment is one deployment's residency/switch totals in a
// scheduling activity hour.
type SchedulingDeployment struct {
	DeploymentID   uint
	AwakeSeconds   int64
	PresentSeconds int64
	Yielded        int64
	YieldedTo      int64
	Wakes          int64
}

// SchedulingHour is one pre-cutoff local scheduling activity hour imported
// into the replicated database.
type SchedulingHour struct {
	HourMS      int64
	Reasons     map[string]int64
	Cards       []SchedulingCard
	Deployments []SchedulingDeployment
}

// AuditCounters are the losses of the audit record since the process started.
type AuditCounters struct {
	// Dropped is how many events of something that happened were not stored,
	// by reason (the store's AuditDrop values, each present).
	Dropped map[string]uint64
	// Unreported is how many successful management writes said nothing of
	// what they changed.
	Unreported uint64
}
