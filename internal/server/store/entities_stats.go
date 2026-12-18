package store

import "gpuworks.ai/gpuworks/internal/server/rollup"

// Replicated long-term statistics tables (ADR 0120 decisions 4.3 and 4.4):
// service quality, GPU utilization and scheduling activity live in the main
// replicated database so a leadership change never splits or loses their
// history. Analytics card time (gpu_time_hourly / gpu_capacity_hourly) stays
// in each member's stats.db; metered card time is CardTimeHourly (ADR 0103).

// QualityHourly is one hour of a deployment's service quality in its tenant,
// split by request priority class ("" before classes).
//
// Ownership: tenant.
type QualityHourly struct {
	HourMS        int64    `gorm:"primaryKey;autoIncrement:false;index:idx_quality_hourly_tenant_page,priority:2;index:idx_quality_hourly_deployment,priority:2"`
	TenantID      TenantID `gorm:"primaryKey;autoIncrement:false;not null;check:tenant_id > 0;index:idx_quality_hourly_tenant_page,priority:1"`
	DeploymentID  uint     `gorm:"primaryKey;autoIncrement:false;index:idx_quality_hourly_tenant_page,priority:3;index:idx_quality_hourly_deployment,priority:1"`
	PriorityClass string   `gorm:"primaryKey;size:64;not null;default:'';index:idx_quality_hourly_tenant_page,priority:4"`
	Requests      int64
	Completed     int64
	Length        int64
	ClientClosed  int64
	Interrupted   int64
	Error         int64
	TTFTHist      []byte `gorm:"column:ttft_hist"`
	E2EHist       []byte `gorm:"column:e2e_hist"`
	OutputTokens  int64
	DecodeMS      int64 `gorm:"column:decode_ms"`
}

func (QualityHourly) TableName() string { return "quality_hourly" }

// QualityDaily is one day (YYYYMMDD in the statistics time zone) of a
// deployment's service quality in its tenant, rolled up from its hours.
//
// Ownership: tenant.
type QualityDaily struct {
	Day           int32    `gorm:"primaryKey;autoIncrement:false;index:idx_quality_daily_tenant_page,priority:2;index:idx_quality_daily_deployment,priority:2"`
	TenantID      TenantID `gorm:"primaryKey;autoIncrement:false;not null;check:tenant_id > 0;index:idx_quality_daily_tenant_page,priority:1"`
	DeploymentID  uint     `gorm:"primaryKey;autoIncrement:false;index:idx_quality_daily_tenant_page,priority:3;index:idx_quality_daily_deployment,priority:1"`
	PriorityClass string   `gorm:"primaryKey;size:64;not null;default:'';index:idx_quality_daily_tenant_page,priority:4"`
	Requests      int64
	Completed     int64
	Length        int64
	ClientClosed  int64
	Interrupted   int64
	Error         int64
	TTFTHist      []byte `gorm:"column:ttft_hist"`
	E2EHist       []byte `gorm:"column:e2e_hist"`
	OutputTokens  int64
	DecodeMS      int64 `gorm:"column:decode_ms"`
}

func (QualityDaily) TableName() string { return "quality_daily" }

// GPUStatsCounts are the figure columns shared by every GPU utilization table.
type GPUStatsCounts struct {
	UtilSum    float64
	UtilN      int64
	UtilMax    float64
	MemUsedSum float64
	MemUsedN   int64
	MemUsedMax float64
	MemTotal   float64
	PowerSum   float64
	PowerN     int64
	TempSum    float64
	TempN      int64
	TempMax    float64
}

// Rollup returns the counts as rollup.GPU.
func (c GPUStatsCounts) Rollup() rollup.GPU {
	return rollup.GPU{
		UtilSum: c.UtilSum, UtilN: c.UtilN, UtilMax: c.UtilMax,
		MemUsedSum: c.MemUsedSum, MemUsedN: c.MemUsedN, MemUsedMax: c.MemUsedMax, MemTotal: c.MemTotal,
		PowerSum: c.PowerSum, PowerN: c.PowerN,
		TempSum: c.TempSum, TempN: c.TempN, TempMax: c.TempMax,
	}
}

func gpuStatsCountsFrom(g rollup.GPU) GPUStatsCounts {
	return GPUStatsCounts{
		UtilSum: g.UtilSum, UtilN: g.UtilN, UtilMax: g.UtilMax,
		MemUsedSum: g.MemUsedSum, MemUsedN: g.MemUsedN, MemUsedMax: g.MemUsedMax, MemTotal: g.MemTotal,
		PowerSum: g.PowerSum, PowerN: g.PowerN,
		TempSum: g.TempSum, TempN: g.TempN, TempMax: g.TempMax,
	}
}

// GPUHourly is one hour of a single card's GPU utilization samples.
//
// Ownership: platform.
type GPUHourly struct {
	HourMS         int64  `gorm:"primaryKey;autoIncrement:false"`
	NodeUUID       string `gorm:"primaryKey;size:64"`
	GPUIndex       int    `gorm:"column:gpu_index;primaryKey;autoIncrement:false"`
	GPUUUID        string `gorm:"column:gpu_uuid;primaryKey;size:128"`
	GPUModel       string `gorm:"column:gpu_model;size:128;not null;default:''"`
	GPUStatsCounts `gorm:"embedded"`
}

func (GPUHourly) TableName() string { return "gpu_hourly" }

// GPUDaily is one day of a single card's GPU utilization samples.
//
// Ownership: platform.
type GPUDaily struct {
	Day            int32  `gorm:"primaryKey;autoIncrement:false"`
	NodeUUID       string `gorm:"primaryKey;size:64"`
	GPUIndex       int    `gorm:"column:gpu_index;primaryKey;autoIncrement:false"`
	GPUUUID        string `gorm:"column:gpu_uuid;primaryKey;size:128"`
	GPUModel       string `gorm:"column:gpu_model;size:128;not null;default:''"`
	GPUStatsCounts `gorm:"embedded"`
}

func (GPUDaily) TableName() string { return "gpu_daily" }

// GPUNodeHourly is one hour of a node's cards summed per card model.
//
// Ownership: platform.
type GPUNodeHourly struct {
	HourMS         int64  `gorm:"primaryKey;autoIncrement:false"`
	NodeUUID       string `gorm:"primaryKey;size:64"`
	GPUModel       string `gorm:"column:gpu_model;primaryKey;size:128"`
	GPUStatsCounts `gorm:"embedded"`
}

func (GPUNodeHourly) TableName() string { return "gpu_node_hourly" }

// GPUNodeDaily is one day of a node's cards summed per card model.
//
// Ownership: platform.
type GPUNodeDaily struct {
	Day            int32  `gorm:"primaryKey;autoIncrement:false"`
	NodeUUID       string `gorm:"primaryKey;size:64"`
	GPUModel       string `gorm:"column:gpu_model;primaryKey;size:128"`
	GPUStatsCounts `gorm:"embedded"`
}

func (GPUNodeDaily) TableName() string { return "gpu_node_daily" }

// GPUModelHourly is one hour of every card of a model summed across the fleet.
//
// Ownership: platform.
type GPUModelHourly struct {
	HourMS         int64  `gorm:"primaryKey;autoIncrement:false"`
	GPUModel       string `gorm:"column:gpu_model;primaryKey;size:128"`
	GPUStatsCounts `gorm:"embedded"`
}

func (GPUModelHourly) TableName() string { return "gpu_model_hourly" }

// GPUModelDaily is one day of every card of a model summed across the fleet.
//
// Ownership: platform.
type GPUModelDaily struct {
	Day            int32  `gorm:"primaryKey;autoIncrement:false"`
	GPUModel       string `gorm:"column:gpu_model;primaryKey;size:128"`
	GPUStatsCounts `gorm:"embedded"`
}

func (GPUModelDaily) TableName() string { return "gpu_model_daily" }

// SchedReasonHourly is one hour's count of scheduling events of one reason.
//
// Ownership: platform.
type SchedReasonHourly struct {
	HourMS int64  `gorm:"primaryKey;autoIncrement:false"`
	Reason string `gorm:"primaryKey;size:64"`
	Events int64  `gorm:"not null;default:0"`
}

func (SchedReasonHourly) TableName() string { return "sched_reason_hourly" }

// SchedReasonDaily is one day's count of scheduling events of one reason.
//
// Ownership: platform.
type SchedReasonDaily struct {
	Day    int32  `gorm:"primaryKey;autoIncrement:false"`
	Reason string `gorm:"primaryKey;size:64"`
	Events int64  `gorm:"not null;default:0"`
}

func (SchedReasonDaily) TableName() string { return "sched_reason_daily" }

// SchedCardHourly is one hour's switch count on one card.
//
// Ownership: platform.
type SchedCardHourly struct {
	HourMS   int64  `gorm:"primaryKey;autoIncrement:false"`
	NodeUUID string `gorm:"primaryKey;size:64"`
	GPUIndex int    `gorm:"column:gpu_index;primaryKey;autoIncrement:false"`
	Switches int64  `gorm:"not null;default:0"`
}

func (SchedCardHourly) TableName() string { return "sched_card_hourly" }

// SchedCardDaily is one day's switch count on one card.
//
// Ownership: platform.
type SchedCardDaily struct {
	Day      int32  `gorm:"primaryKey;autoIncrement:false"`
	NodeUUID string `gorm:"primaryKey;size:64"`
	GPUIndex int    `gorm:"column:gpu_index;primaryKey;autoIncrement:false"`
	Switches int64  `gorm:"not null;default:0"`
}

func (SchedCardDaily) TableName() string { return "sched_card_daily" }

// SchedDeploymentCounts are the columns of one deployment's scheduling row.
type SchedDeploymentCounts struct {
	AwakeSeconds   int64
	PresentSeconds int64
	Yielded        int64
	YieldedTo      int64
	Wakes          int64
}

// SchedDeploymentHourly is one hour of a sharing deployment's scheduling
// activity in its tenant.
//
// Ownership: tenant.
type SchedDeploymentHourly struct {
	HourMS                int64    `gorm:"primaryKey;autoIncrement:false;index:idx_sched_deployment_hourly_tenant_page,priority:2;index:idx_sched_deployment_hourly_deployment,priority:2"`
	TenantID              TenantID `gorm:"primaryKey;autoIncrement:false;not null;check:tenant_id > 0;index:idx_sched_deployment_hourly_tenant_page,priority:1"`
	DeploymentID          uint     `gorm:"primaryKey;autoIncrement:false;index:idx_sched_deployment_hourly_tenant_page,priority:3;index:idx_sched_deployment_hourly_deployment,priority:1"`
	SchedDeploymentCounts `gorm:"embedded"`
}

func (SchedDeploymentHourly) TableName() string { return "sched_deployment_hourly" }

// SchedDeploymentDaily is one day of a sharing deployment's scheduling
// activity in its tenant, rolled up from its hours.
//
// Ownership: tenant.
type SchedDeploymentDaily struct {
	Day                   int32    `gorm:"primaryKey;autoIncrement:false;index:idx_sched_deployment_daily_tenant_page,priority:2;index:idx_sched_deployment_daily_deployment,priority:2"`
	TenantID              TenantID `gorm:"primaryKey;autoIncrement:false;not null;check:tenant_id > 0;index:idx_sched_deployment_daily_tenant_page,priority:1"`
	DeploymentID          uint     `gorm:"primaryKey;autoIncrement:false;index:idx_sched_deployment_daily_tenant_page,priority:3;index:idx_sched_deployment_daily_deployment,priority:1"`
	SchedDeploymentCounts `gorm:"embedded"`
}

func (SchedDeploymentDaily) TableName() string { return "sched_deployment_daily" }

// StatsRolledDay records a day whose replicated quality, GPU utilization and
// scheduling activity rows have been rolled up from their hour rows.
//
// Ownership: platform.
type StatsRolledDay struct {
	Day int32 `gorm:"primaryKey;autoIncrement:false"`
}

func (StatsRolledDay) TableName() string { return "stats_rolled_days" }

// StatsRollupState records the one-off quality backfill progress and the
// scheduling activity history import/recomputation state (ADR 0120 4.3, 4.4).
//
// Ownership: platform.
type StatsRollupState struct {
	ID                       uint  `gorm:"primaryKey"`
	QualityBackfillThroughMS int64 `gorm:"not null;default:0"`
	QualityBackfillDone      bool  `gorm:"not null;default:false"`
	// SchedRecomputeDone records whether the one-off leader recomputation of
	// scheduling activity from retained instance events after upgrading from
	// local stats.db has finished.
	SchedRecomputeDone bool `gorm:"not null;default:false"`
	// SchedMergedBeforeMS is the exclusive upper bound (Unix ms) of older
	// scheduling hours stitched from member-local stats.db files because
	// their raw events had already been pruned before the upgrade.
	SchedMergedBeforeMS int64 `gorm:"not null;default:0"`
}

func (StatsRollupState) TableName() string { return "stats_rollup_state" }

// StatsLocalImport records a member's one-time import of one kind from its
// legacy local stats.db so crashes or transport errors after commit never
// double-count the same local file (ADR 0120 "存量与混跑").
//
// Ownership: platform.
type StatsLocalImport struct {
	ImportID     string `gorm:"primaryKey;size:64"`
	Kind         string `gorm:"primaryKey;size:32"`
	ImportedAtMS int64  `gorm:"not null"`
}

func (StatsLocalImport) TableName() string { return "stats_local_imports" }

// StatsKind names one statistic stored in the replicated database.
type StatsKind string

const (
	StatsKindQuality    StatsKind = "quality"
	StatsKindGPU        StatsKind = "gpu"
	StatsKindScheduling StatsKind = "scheduling"
)

// StatsRange is a span of hour or day rows: [From, To) of hour_ms or YYYYMMDD.
type StatsRange struct {
	Daily    bool
	From, To int64
}

// QualityRow is one bucket of a deployment's service quality.
type QualityRow struct {
	Bucket        int64
	TenantID      TenantID
	DeploymentID  uint
	PriorityClass string
	rollup.Quality
}

// GPUFilter narrows a GPU utilization query.
type GPUFilter struct {
	NodeUUIDs []string
	GPUModel  string
}

// GPUGroupBy is what a GPU utilization query groups by.
type GPUGroupBy string

const (
	GPUByModel GPUGroupBy = "model"
	GPUByNode  GPUGroupBy = "node"
	GPUByCard  GPUGroupBy = "gpu"
)

// GPUCard is a card's statistics summed over a range.
type GPUCard struct {
	NodeUUID string
	GPUIndex int
	GPUUUID  string
	GPUModel string
	rollup.GPU
}

// GPUGroup is a group's statistics summed over a range.
type GPUGroup struct {
	Group string
	rollup.GPU
}

// GPUCell is one bucket of a GPU group.
type GPUCell struct {
	Bucket int64
	Group  string
	rollup.GPU
}

// SchedulingHour is one hour of scheduling activity, written whole.
type SchedulingHour struct {
	HourMS      int64
	Reasons     map[string]int64
	Cards       []SchedulingCard
	Deployments []SchedulingDeployment
}

// SchedulingCard is a card's switches over a bucket or range.
type SchedulingCard struct {
	NodeUUID string
	GPU      int
	Switches int64
}

// SchedulingDeployment is a deployment's scheduling figures over a bucket or range.
type SchedulingDeployment struct {
	DeploymentID   uint
	AwakeSeconds   int64
	PresentSeconds int64
	Yielded        int64
	YieldedTo      int64
	Wakes          int64
}

// SchedulingReasonRow is one bucket's events of one reason.
type SchedulingReasonRow struct {
	Bucket int64
	Reason string
	Events int64
}
