package store

// The metering facts (ADR 0103): the cards each deployment held, in
// integers per hour and day, beside the token usage of usage_stats.go; the
// hours as periods that close once every writer has written them; and the
// processes that write token usage, whose watermarks decide when an hour
// closes. Migration 324 (migration_metering.go) creates them.

// CardTimeHourly is one hour of the cards a deployment held in its tenant
// under its owner account, per card model (ADR 0103 decision 1). The
// tenant and the owner account are the deployment's at the sample and are
// never rewritten: a deployment moved to another owner within the hour
// gives the hour two rows. Rows are only ever added to, by the scheduling
// leader's minute write (CommitMeteringMinute), until the hour closes.
// idx_card_time_hourly_tenant_page reads one tenant's hours in the order a
// page goes.
//
// Ownership: tenant.
type CardTimeHourly struct {
	HourMS   int64    `gorm:"primaryKey;autoIncrement:false;index:idx_card_time_hourly_tenant_page,priority:2"`
	TenantID TenantID `gorm:"primaryKey;autoIncrement:false;not null;check:tenant_id > 0;index:idx_card_time_hourly_tenant_page,priority:1"`
	// OwnerAccountID is the deployment's owner_account_id (ADR 0099
	// decision 3); 0 for a deployment from before migration 265, whose card
	// time belongs to its tenant and to no account.
	OwnerAccountID uint   `gorm:"primaryKey;autoIncrement:false;index:idx_card_time_hourly_tenant_page,priority:3"`
	DeploymentID   uint   `gorm:"primaryKey;autoIncrement:false;index:idx_card_time_hourly_tenant_page,priority:4"`
	GPUModel       string `gorm:"primaryKey;autoIncrement:false;index:idx_card_time_hourly_tenant_page,priority:5"`
	CardTimeCounts `gorm:"embedded"`
	// LastMinuteMS is the key of the last minute added to the row
	// (MeteringMinute.MinuteMS), 0 before any. A minute is written in
	// transactions of at most cardTimeMinuteChunk rows, and a row takes a
	// minute only while this is below its key, so a chunk written again
	// adds nothing (ADR 0103 decision 2, amendment of 2026-12-10). It cannot
	// be derived: the counts do not say which minutes made them.
	LastMinuteMS int64 `gorm:"not null;default:0"`
}

func (CardTimeHourly) TableName() string { return "card_time_hourly" }

// CardTimeDaily is one day (YYYYMMDD in the statistics time zone) of a
// deployment's card time in its tenant, rolled up from the day's closed
// hours.
//
// Ownership: tenant.
type CardTimeDaily struct {
	Day            int32    `gorm:"primaryKey;autoIncrement:false;index:idx_card_time_daily_tenant_page,priority:2"`
	TenantID       TenantID `gorm:"primaryKey;autoIncrement:false;not null;check:tenant_id > 0;index:idx_card_time_daily_tenant_page,priority:1"`
	OwnerAccountID uint     `gorm:"primaryKey;autoIncrement:false;index:idx_card_time_daily_tenant_page,priority:3"`
	DeploymentID   uint     `gorm:"primaryKey;autoIncrement:false;index:idx_card_time_daily_tenant_page,priority:4"`
	GPUModel       string   `gorm:"primaryKey;autoIncrement:false;index:idx_card_time_daily_tenant_page,priority:5"`
	CardTimeCounts `gorm:"embedded"`
}

func (CardTimeDaily) TableName() string { return "card_time_daily" }

// CardTimeCounts are the integer counts of a card time row (ADR 0103
// decision 1): integer sums do not depend on their order, so a copy, a
// day's roll-up and a re-read of the same span agree to the unit.
type CardTimeCounts struct {
	// CardMS is card milliseconds, a dGPU slice weighed by its share of the
	// card's memory (at most 1), each sample's share times the interval
	// rounded to the millisecond.
	CardMS int64
	// WholeCardSeconds counts every held card whole.
	WholeCardSeconds int64
	// InstanceSeconds counts each instance once, under its first card's
	// model.
	InstanceSeconds int64
}

// MeteringPeriod is one hour of the whole installation as a metering period
// (ADR 0103 decision 2): open while a writer may still add to it, closed
// once every live writer has written past it, and never changed after.
// Closing is kept because the promise outlives the process that made it,
// and cannot be derived from the usage rows: an hour with rows may still be
// written.
//
// Ownership: platform.
type MeteringPeriod struct {
	HourMS int64 `gorm:"primaryKey;autoIncrement:false"`
	// CardSamples is how many minutes of the hour the scheduling leader
	// sampled card time in, so a reader tells "no card held" from "not
	// observed". A minute counts here in the last transaction of its write,
	// with its last card time rows (ADR 0103 decision 2, amendment of
	// 2026-12-10).
	CardSamples int64 `gorm:"not null;default:0"`
	// PartialSamples is how many minutes of the hour were begun and not
	// finished: counted in a minute's first transaction, before its card
	// time, and moved to CardSamples by its last, so a minute cut between
	// them (its leader lost its term or failed) stays here, some card time
	// rows holding it and others not. No card time row ever holds more
	// minutes than CardSamples plus PartialSamples (amendment of
	// 2026-12-10). It cannot be derived: the rows do not say which minutes
	// made them.
	PartialSamples int64 `gorm:"not null;default:0"`
	// ClosedAtMS is when the hour closed; nil while it is open.
	ClosedAtMS *int64
	// DroppedRows counts the token usage rows writers dropped while this
	// hour was the open one their writes added to, because whether they had
	// committed could not be told (ADR 0103 refinement 8.8). It is where the
	// drop was recorded, not where the usage belonged: the dropped usage is
	// of this hour or earlier ones, so the usage up to and including this
	// hour may be short by them.
	// idx_metering_periods_dropped holds only the hours that have any, so
	// the status reads them without a scan.
	DroppedRows int64 `gorm:"not null;default:0;index:idx_metering_periods_dropped,where:dropped_rows > 0"`
	// StartedMinuteMS is the key of the last minute begun on this hour
	// (MeteringMinute.MinuteMS) and FinishedMinuteMS of the last one
	// finished, 0 before any. A minute is begun only while its key is above
	// StartedMinuteMS and finished only while it is the one begun and above
	// FinishedMinuteMS, so a transaction of a minute written again counts
	// nothing (amendment of 2026-12-10). The newest StartedMinuteMS over all
	// periods is where a new leader's keys begin.
	StartedMinuteMS  int64 `gorm:"not null;default:0"`
	FinishedMinuteMS int64 `gorm:"not null;default:0"`
}

func (MeteringPeriod) TableName() string { return "metering_periods" }

// MeteringWriter is one server process that writes token usage (ADR 0103
// decision 2): every member's gateway counts its own requests. Its row is
// what keeps an hour open until the process has written it.
//
// Ownership: platform.
type MeteringWriter struct {
	// ID is made at random when the process starts.
	ID string `gorm:"primaryKey;size:32"`
	// MemberID is the control-plane cluster member the process runs on, 0
	// on a server that is no member; it only tells the rows apart.
	MemberID int64 `gorm:"not null;default:0"`
	// FlushedThroughMS is the start of the hour the process has written
	// everything before: an hour that ends no later than it gets nothing
	// more from this process.
	FlushedThroughMS int64 `gorm:"not null"`
	// LastFlushMS increases strictly with every write: the wall clock, or
	// one more than the previous write when the clock stepped back. A
	// write whose outcome was unknown committed exactly when the row holds
	// its value (the ADR 0120 addendum). A writer that wrote within five
	// minutes is alive.
	LastFlushMS int64 `gorm:"not null"`
}

func (MeteringWriter) TableName() string { return "metering_writers" }
