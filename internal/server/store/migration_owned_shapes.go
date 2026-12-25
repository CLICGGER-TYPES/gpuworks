package store

import "time"

// The shapes of the other tenant-owned tables that store their tenant (ADR
// 0099 decision 3) as the migrations before each one's rebuild create and
// extend them, frozen for the reason migration_resource_shapes.go gives for
// deployments and instances: those migrations once ran AutoMigrate on the
// live entities, which now carry tenant_id with no default, and SQLite
// refuses to add such a column to a table that has rows. A historical
// migration that ran AutoMigrate on the entity runs it on the shape
// instead, so a new database and an upgraded one reach the rebuild in the
// same shape and leave it with the same schema. They never change again.
// Like those shapes, they give their columns no SQL type of their own, for
// the reason migration_resource_shapes.go gives.

// apiKeyBeforeTenants is api_keys before migration 270 (api_key_tenants).
// The baseline creates it; revoked_at (migration 169), restricted (193) and
// the priority columns (214) are added by name.
type apiKeyBeforeTenants struct {
	ID                     uint   `gorm:"primaryKey"`
	Name                   string `gorm:"size:128"`
	Prefix                 string `gorm:"uniqueIndex;size:16"`
	Hash                   string `gorm:"size:256"`
	UserID                 uint   `gorm:"index"`
	CreatedAt              time.Time
	LastUsed               *time.Time
	RevokedAt              *time.Time
	Restricted             bool
	PriorityClassID        *uint  `gorm:"index"`
	PriorityCeilingClassID *uint  `gorm:"index"`
	PriorityPolicy         string `gorm:"size:16;not null;default:''"`
}

func (apiKeyBeforeTenants) TableName() string { return "api_keys" }

// batchFileBeforeTenants is batch_files before migration 271
// (batch_tenants), as migration 187 creates it.
type batchFileBeforeTenants struct {
	ID        string    `gorm:"primaryKey;size:48;index:idx_batch_files_user_created,priority:3;index:idx_batch_files_created,priority:2"`
	UserID    uint      `gorm:"not null;default:0;index:idx_batch_files_user_created,priority:1"`
	APIKeyID  uint      `gorm:"not null;default:0"`
	Purpose   string    `gorm:"size:16;not null"`
	Filename  string    `gorm:"size:255;not null"`
	Bytes     int64     `gorm:"not null;default:0"`
	Lines     int       `gorm:"not null;default:0"`
	Endpoint  string    `gorm:"size:40;not null;default:''"`
	CreatedAt time.Time `gorm:"index:idx_batch_files_user_created,priority:2;index:idx_batch_files_created,priority:1"`
}

func (batchFileBeforeTenants) TableName() string { return "batch_files" }

// batchBeforeTenants is batches before migration 271, as migration 187
// creates it; priority_class is added by name by migration 215.
type batchBeforeTenants struct {
	ID               string    `gorm:"primaryKey;size:48;index:idx_batches_user_created,priority:3;index:idx_batches_created,priority:2"`
	UserID           uint      `gorm:"not null;default:0;index:idx_batches_user_created,priority:1"`
	APIKeyID         uint      `gorm:"not null;default:0"`
	Endpoint         string    `gorm:"size:40;not null"`
	InputFileID      string    `gorm:"size:48;not null;index"`
	OutputFileID     string    `gorm:"size:48;not null;default:''"`
	ErrorFileID      string    `gorm:"size:48;not null;default:''"`
	CompletionWindow string    `gorm:"size:8;not null"`
	ModelOverride    string    `gorm:"size:128;not null;default:''"`
	PriorityClass    string    `gorm:"size:64;not null;default:''"`
	Status           string    `gorm:"size:16;not null;index"`
	ErrorCode        string    `gorm:"size:64;not null;default:''"`
	ErrorMessage     string    `gorm:"size:512;not null;default:''"`
	Total            int       `gorm:"not null;default:0"`
	Completed        int       `gorm:"not null;default:0"`
	Failed           int       `gorm:"not null;default:0"`
	CheckpointOffset int64     `gorm:"not null;default:0"`
	CreatedAt        time.Time `gorm:"index:idx_batches_user_created,priority:2;index:idx_batches_created,priority:1"`
	ExpiresAt        time.Time `gorm:"not null"`
	InProgressAt     *time.Time
	FinalizingAt     *time.Time
	CompletedAt      *time.Time
	FailedAt         *time.Time
	ExpiredAt        *time.Time
	CancellingAt     *time.Time
	CancelledAt      *time.Time
}

func (batchBeforeTenants) TableName() string { return "batches" }

// benchmarkRunBeforeTenants is benchmark_runs before migration 272
// (benchmark_tenants), as migrations 41, 42, 53 and 58 create and extend
// it; priority_class (migration 215) and admitted_at (263) are added by
// name. Its unsized strings carry no type tag: GORM writes an unsized
// string as text, the type the entity stated for them.
type benchmarkRunBeforeTenants struct {
	ID             uint   `gorm:"primaryKey"`
	Name           string `gorm:"size:128"`
	TargetKind     string `gorm:"size:16;index"`
	DeploymentID   uint   `gorm:"index"`
	InstanceUUID   string `gorm:"size:64;index"`
	BaseURL        string `gorm:"size:512"`
	APIKey         string
	Model          string `gorm:"size:255"`
	LoadOrigin     string `gorm:"size:128;index"`
	PriorityClass  string `gorm:"size:64;not null;default:''"`
	NumGPUs        int
	Dataset        string
	Mode           string `gorm:"size:16;index"`
	Search         string
	TokenizerRef   string `gorm:"size:512"`
	TargetSnapshot string
	Warnings       string
	KeepDetail     bool
	DetailCapMB    int
	State          string `gorm:"size:16;index"`
	Progress       string
	Verdict        string
	Error          string
	CreatedBy      uint `gorm:"index"`
	AdmittedAt     *time.Time
	StartedAt      *time.Time
	EndedAt        *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

func (benchmarkRunBeforeTenants) TableName() string { return "benchmark_runs" }

// usageHourlyBeforeTenants is usage_hourly before migration 273
// (usage_tenants), as migration 170 creates it. Its counts are spelled out
// rather than embedded from UsageCounts, so the shape stays as it was.
type usageHourlyBeforeTenants struct {
	HourMS              int64 `gorm:"primaryKey;autoIncrement:false;index:idx_usage_hourly_key,priority:2"`
	APIKeyID            uint  `gorm:"primaryKey;autoIncrement:false;index:idx_usage_hourly_key,priority:1"`
	UserID              uint  `gorm:"primaryKey;autoIncrement:false"`
	DeploymentID        uint  `gorm:"primaryKey;autoIncrement:false"`
	Source              uint8 `gorm:"primaryKey;autoIncrement:false"`
	Requests            int64
	NoUsage             int64
	PromptTokens        int64
	CompletionTokens    int64
	ReasoningTokens     int64
	ReasoningReported   int64
	CachedTokens        int64
	CacheReported       int64
	CacheReportedPrompt int64
}

func (usageHourlyBeforeTenants) TableName() string { return "usage_hourly" }

// usageDailyBeforeTenants is usage_daily before migration 273, as migration
// 170 creates it.
type usageDailyBeforeTenants struct {
	Day                 int32 `gorm:"primaryKey;autoIncrement:false;index:idx_usage_daily_key,priority:2"`
	APIKeyID            uint  `gorm:"primaryKey;autoIncrement:false;index:idx_usage_daily_key,priority:1"`
	UserID              uint  `gorm:"primaryKey;autoIncrement:false"`
	DeploymentID        uint  `gorm:"primaryKey;autoIncrement:false"`
	Source              uint8 `gorm:"primaryKey;autoIncrement:false"`
	Requests            int64
	NoUsage             int64
	PromptTokens        int64
	CompletionTokens    int64
	ReasoningTokens     int64
	ReasoningReported   int64
	CachedTokens        int64
	CacheReported       int64
	CacheReportedPrompt int64
}

func (usageDailyBeforeTenants) TableName() string { return "usage_daily" }

// usageHourlyV273 is usage_hourly as migration 273 (usage_tenants) rebuilds
// it, with the per-tenant index (tenant_id, hour_ms) that migration 324
// (metering_facts) widens to the page order.
type usageHourlyV273 struct {
	HourMS              int64 `gorm:"primaryKey;autoIncrement:false;index:idx_usage_hourly_key,priority:2;index:idx_usage_hourly_tenant_hour,priority:2"`
	TenantID            uint  `gorm:"primaryKey;autoIncrement:false;not null;check:tenant_id > 0;index:idx_usage_hourly_tenant_hour,priority:1"`
	APIKeyID            uint  `gorm:"primaryKey;autoIncrement:false;index:idx_usage_hourly_key,priority:1"`
	UserID              uint  `gorm:"primaryKey;autoIncrement:false"`
	DeploymentID        uint  `gorm:"primaryKey;autoIncrement:false"`
	Source              uint8 `gorm:"primaryKey;autoIncrement:false"`
	Requests            int64
	NoUsage             int64
	PromptTokens        int64
	CompletionTokens    int64
	ReasoningTokens     int64
	ReasoningReported   int64
	CachedTokens        int64
	CacheReported       int64
	CacheReportedPrompt int64
}

func (usageHourlyV273) TableName() string { return "usage_hourly" }

// usageDailyV273 is usage_daily as migration 273 rebuilds it.
type usageDailyV273 struct {
	Day                 int32 `gorm:"primaryKey;autoIncrement:false;index:idx_usage_daily_key,priority:2;index:idx_usage_daily_tenant_day,priority:2"`
	TenantID            uint  `gorm:"primaryKey;autoIncrement:false;not null;check:tenant_id > 0;index:idx_usage_daily_tenant_day,priority:1"`
	APIKeyID            uint  `gorm:"primaryKey;autoIncrement:false;index:idx_usage_daily_key,priority:1"`
	UserID              uint  `gorm:"primaryKey;autoIncrement:false"`
	DeploymentID        uint  `gorm:"primaryKey;autoIncrement:false"`
	Source              uint8 `gorm:"primaryKey;autoIncrement:false"`
	Requests            int64
	NoUsage             int64
	PromptTokens        int64
	CompletionTokens    int64
	ReasoningTokens     int64
	ReasoningReported   int64
	CachedTokens        int64
	CacheReported       int64
	CacheReportedPrompt int64
}

func (usageDailyV273) TableName() string { return "usage_daily" }

// usageRolledDayBeforeMetering is usage_rolled_days before migration 324
// added card_samples and partial_samples, as migration 170 creates it.
type usageRolledDayBeforeMetering struct {
	Day int32 `gorm:"primaryKey;autoIncrement:false"`
}

func (usageRolledDayBeforeMetering) TableName() string { return "usage_rolled_days" }
