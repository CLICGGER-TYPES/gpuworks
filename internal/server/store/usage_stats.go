package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/rollup"
)

// The token usage of usage analytics: what every API key used on every
// deployment, per hour for the recent past and per day for long after
// (ADR 0055). It is what customers are
// billed by, so it lives here, backed up and migrated with the platform,
// rather than in stats.db with the rest of the long-term statistics.

// UsageHourly is one hour of a key's use of a deployment in a tenant. Counts
// add up as rollup's deltas arrive; see rollup.Usage for what each one
// counts.
//
// Ownership: tenant.
type UsageHourly struct {
	HourMS int64 `gorm:"primaryKey;autoIncrement:false;index:idx_usage_hourly_key,priority:2;index:idx_usage_hourly_tenant_page,priority:2"`
	// TenantID is the tenant the requests acted in (ADR 0099 decisions 1
	// and 4): their key's, the playground account's, the default tenant's
	// for a request the gateway accepted without a key. It is in the
	// primary key, which is the upsert's conflict target, so a row never
	// adds up two tenants' usage, even of a key id a snapshot restore gave
	// out again (ADR 0099 decision 3). No default (ADR 0094 decision 6).
	// idx_usage_hourly_tenant_page reads one tenant's hours in the order of
	// the rest of the primary key, the order a metering page goes in
	// (migration 324, ADR 0103 decision 1).
	TenantID     TenantID `gorm:"primaryKey;autoIncrement:false;not null;check:tenant_id > 0;index:idx_usage_hourly_tenant_page,priority:1"`
	APIKeyID     uint     `gorm:"primaryKey;autoIncrement:false;index:idx_usage_hourly_key,priority:1;index:idx_usage_hourly_tenant_page,priority:3"`
	UserID       uint     `gorm:"primaryKey;autoIncrement:false;index:idx_usage_hourly_tenant_page,priority:4"`
	DeploymentID uint     `gorm:"primaryKey;autoIncrement:false;index:idx_usage_hourly_tenant_page,priority:5"`
	// Source is uxrecord.Source: 0 the /v1 gateway, 1 the playground.
	Source      uint8 `gorm:"primaryKey;autoIncrement:false;index:idx_usage_hourly_tenant_page,priority:6"`
	UsageCounts `gorm:"embedded"`
}

func (UsageHourly) TableName() string { return "usage_hourly" }

// UsageDaily is one day (YYYYMMDD in the statistics time zone) of a key's use
// of a deployment in a tenant, rolled up from the tenant's hours.
//
// Ownership: tenant.
type UsageDaily struct {
	Day int32 `gorm:"primaryKey;autoIncrement:false;index:idx_usage_daily_key,priority:2;index:idx_usage_daily_tenant_page,priority:2"`
	// TenantID is its hours' tenant, in the primary key as on UsageHourly.
	// idx_usage_daily_tenant_page reads one tenant's days in page order.
	TenantID     TenantID `gorm:"primaryKey;autoIncrement:false;not null;check:tenant_id > 0;index:idx_usage_daily_tenant_page,priority:1"`
	APIKeyID     uint     `gorm:"primaryKey;autoIncrement:false;index:idx_usage_daily_key,priority:1;index:idx_usage_daily_tenant_page,priority:3"`
	UserID       uint     `gorm:"primaryKey;autoIncrement:false;index:idx_usage_daily_tenant_page,priority:4"`
	DeploymentID uint     `gorm:"primaryKey;autoIncrement:false;index:idx_usage_daily_tenant_page,priority:5"`
	Source       uint8    `gorm:"primaryKey;autoIncrement:false;index:idx_usage_daily_tenant_page,priority:6"`
	UsageCounts  `gorm:"embedded"`
}

func (UsageDaily) TableName() string { return "usage_daily" }

// UsageCounts are the counts of a usage row (rollup.Usage).
type UsageCounts struct {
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

// Rollup returns the counts as rollup.Usage.
func (c UsageCounts) Rollup() rollup.Usage {
	return rollup.Usage(c)
}

// UsageRolledDay records a day whose usage rows are rolled up.
//
// Ownership: platform.
type UsageRolledDay struct {
	Day int32 `gorm:"primaryKey;autoIncrement:false"`
	// CardSamples is how many minutes of the day the scheduling leader
	// sampled card time in, to be summed from its hours' periods when the
	// day is rolled up after every one of them closed (ADR 0103 decision 2,
	// implementation step 3; nothing writes it before that step), so the
	// day's coverage outlives its hours. Nil for a day that is no metering
	// day: before metering began, or the day it began in.
	CardSamples *int64
	// PartialSamples is likewise the day's minutes cut part-way, summed
	// from its hours' periods (ADR 0103 decision 2, amendment of
	// 2026-12-10); nil exactly when CardSamples is.
	PartialSamples *int64
}

func (UsageRolledDay) TableName() string { return "usage_rolled_days" }

// UsageRollupState is the single row saying when live accumulation began
// (LiveSinceMS: requests that ended before it are only known from the
// one-off fill out of the request log) and how far that fill got.
//
// Ownership: platform.
type UsageRollupState struct {
	ID                uint `gorm:"primaryKey"`
	LiveSinceMS       int64
	BackfillThroughMS int64
	BackfillDone      bool
}

func (UsageRollupState) TableName() string { return "usage_rollup_state" }

// DeletedDeployment remembers a deleted deployment's names for the usage and
// statistics it leaves behind; written in the transaction that deletes it.
//
// Ownership: tenant.
type DeletedDeployment struct {
	ID uint `gorm:"primaryKey;autoIncrement:false"`
	// TenantID is the deleted deployment's tenant, copied from it in the
	// transaction that deletes it (ADR 0099 decision 1): the events, usage
	// and statistics a deployment leaves behind find their tenant here. It
	// has no default (ADR 0094 decision 6). Its index lets
	// TenantStore.DeploymentScope, read on every request lookup, touch only
	// the tenant's rows; the rows are never cleaned up.
	TenantID   TenantID `gorm:"not null;check:tenant_id > 0;index:idx_deleted_deployments_tenant"`
	Name       string   `gorm:"size:128"`
	ServedName string   `gorm:"size:128"`
	DeletedAt  time.Time
}

// createOperationsUsage is migration 170. It builds the usage tables in their
// shapes before migration 273 gave them their tenant (usage_tenants),
// usage_rolled_days before migration 324 gave it card_samples and
// partial_samples, and
// deleted_deployments in its shape before migration 265.
func createOperationsUsage(db *gorm.DB) error {
	return db.AutoMigrate(&usageHourlyBeforeTenants{}, &usageDailyBeforeTenants{}, &usageRolledDayBeforeMetering{}, &UsageRollupState{}, &deletedDeploymentBeforeTenants{})
}

// AddUsage adds a delta to the hour rows in one transaction, each tenant's
// rows through that tenant's handle (ADR 0099 decision 6). A key that names
// no tenant is a request the gateway accepted without a key: the default
// tenant's. A key of a closed metering hour goes to the first open one, as
// the metering writers' do (FlushTokenUsage). The live requests are written
// by FlushTokenUsage; this writes the history an experience environment
// seeds.
func (s *Store) AddUsage(ctx context.Context, delta map[rollup.UsageKey]rollup.Usage) error {
	if len(delta) == 0 {
		return nil
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		moved, _, err := moveFromClosedHours(tx, delta)
		if err != nil {
			return err
		}
		return s.addUsageTx(tx, moved, keylessRequestTenant)
	})
}

// keylessRequestTenant is the tenant of a live request whose key names
// none: one the gateway accepted without a key, which is the default
// tenant's (ADR 0099 decision 4).
func keylessRequestTenant(rollup.UsageKey) TenantID { return DefaultTenantID }

// AddUsageBackfill adds a delta filled in from the request log and records,
// in the same transaction, that the fill now reaches back to throughMS: a
// fill cut short resumes there and adds nothing twice. The request log keeps
// no tenant, so a key that names none is given its deployment's tenant
// (backfillTenants).
func (s *Store) AddUsageBackfill(ctx context.Context, delta map[rollup.UsageKey]rollup.Usage, throughMS int64, done bool) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		tenantOf, err := backfillTenants(tx, delta)
		if err != nil {
			return err
		}
		if err := s.addUsageTx(tx, delta, tenantOf); err != nil {
			return err
		}
		return tx.Model(&UsageRollupState{}).Where("id = 1").
			Updates(map[string]any{"backfill_through_ms": throughMS, "backfill_done": done}).Error
	})
}

// addUsageTx groups delta by tenant, the key's own or, for a key that names
// none, unnamed's answer, and adds each tenant's rows through its handle in
// tx. Keys that end up naming the same row are summed first: one insert
// cannot update a row twice.
func (s *Store) addUsageTx(tx *gorm.DB, delta map[rollup.UsageKey]rollup.Usage, unnamed func(rollup.UsageKey) TenantID) error {
	byTenant := map[TenantID]map[rollup.UsageKey]rollup.Usage{}
	for k, u := range delta {
		tenant := TenantID(k.TenantID)
		if tenant == 0 {
			tenant = unnamed(k)
		}
		k.TenantID = uint(tenant)
		rows := byTenant[tenant]
		if rows == nil {
			rows = map[rollup.UsageKey]rollup.Usage{}
			byTenant[tenant] = rows
		}
		sum := rows[k]
		sum.Add(u)
		rows[k] = sum
	}
	tenants := slices.Sorted(maps.Keys(byTenant))
	for _, tenant := range tenants {
		keys := slices.SortedFunc(maps.Keys(byTenant[tenant]), compareUsageKeys)
		rows := make([]UsageHourly, len(keys))
		for i, k := range keys {
			rows[i] = UsageHourly{HourMS: k.HourMS, TenantID: tenant, APIKeyID: k.APIKeyID, UserID: k.UserID,
				DeploymentID: k.DeploymentID, Source: uint8(k.Source), UsageCounts: UsageCounts(byTenant[tenant][k])}
		}
		if err := s.InTenant(tenant).addUsageHours(tx, rows); err != nil {
			return err
		}
	}
	return nil
}

// compareUsageKeys orders a tenant's rows, so a delta writes them in one
// order whatever the map's.
func compareUsageKeys(a, b rollup.UsageKey) int {
	return cmp.Or(cmp.Compare(a.HourMS, b.HourMS), cmp.Compare(a.APIKeyID, b.APIKeyID), cmp.Compare(a.UserID, b.UserID),
		cmp.Compare(a.DeploymentID, b.DeploymentID), cmp.Compare(a.Source, b.Source))
}

// backfillTenants answers, for a key of delta that names no tenant, the
// tenant of its request read back from the request log, which keeps none
// (ADR 0099 decision 5): its deployment's, read from deployments or, once
// deleted, deleted_deployments, which is also its key's (decision 4); when
// neither has the deployment, its key's; when the key is gone too, or the
// request named neither, the default tenant's. The reads go across tenants,
// before the rows are written through each tenant's handle (decision 6).
func backfillTenants(tx *gorm.DB, delta map[rollup.UsageKey]rollup.Usage) (func(rollup.UsageKey) TenantID, error) {
	var depIDs, keyIDs []uint
	for k := range delta {
		if k.TenantID != 0 {
			continue
		}
		if k.DeploymentID != 0 {
			depIDs = append(depIDs, k.DeploymentID)
		}
		if k.APIKeyID != 0 {
			keyIDs = append(keyIDs, k.APIKeyID)
		}
	}
	depIDs, keyIDs = uniqueIDs(depIDs), uniqueIDs(keyIDs)
	deps, err := deploymentTenants(tx, depIDs)
	if err != nil {
		return nil, err
	}
	var gone []uint
	for _, id := range depIDs {
		if _, ok := deps[id]; !ok {
			gone = append(gone, id)
		}
	}
	keys := map[uint]TenantID{}
	for _, read := range []struct {
		model any
		ids   []uint
		into  map[uint]TenantID
	}{{&DeletedDeployment{}, gone, deps}, {&APIKey{}, keyIDs, keys}} {
		if len(read.ids) == 0 {
			continue
		}
		var rows []struct {
			ID       uint
			TenantID TenantID
		}
		if err := acrossTenants(tx).db.Model(read.model).Select("id", "tenant_id").Where("id IN ?", read.ids).Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			read.into[row.ID] = row.TenantID
		}
	}
	return func(k rollup.UsageKey) TenantID {
		if tenant, ok := deps[k.DeploymentID]; ok {
			return tenant
		}
		if tenant, ok := keys[k.APIKeyID]; ok {
			return tenant
		}
		return DefaultTenantID
	}, nil
}

// RollupUsageDay writes day's rows from its hours, replacing any written
// before, and records it as rolled. Each tenant's day is rolled up from its
// own hours through its handle (ADR 0099 decision 6), all in one
// transaction.
func (s *Store) RollupUsageDay(ctx context.Context, day rollup.Day, loc *time.Location) error {
	from, to := day.HoursOf(loc)
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		tenants, err := usageDayTenants(tx, int32(day), from, to)
		if err != nil {
			return err
		}
		for _, tenant := range tenants {
			if err := s.InTenant(tenant).rollupUsageDay(tx, int32(day), from, to); err != nil {
				return fmt.Errorf("roll up usage %d of tenant %d: %w", day, tenant, err)
			}
		}
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&UsageRolledDay{Day: int32(day)}).Error
	})
}

// usageDayTenants are the tenants with hour rows from fromMS up to toMS or
// rows on day, read across tenants by the roll-up, which then rolls each
// one's day up through its handle: a tenant whose hours are gone has its
// day rows replaced by none, as before tenants.
func usageDayTenants(tx *gorm.DB, day int32, fromMS, toMS int64) ([]TenantID, error) {
	var hours, days []TenantID
	if err := acrossTenants(tx).db.Model(&UsageHourly{}).Where("hour_ms >= ? AND hour_ms < ?", fromMS, toMS).
		Distinct().Pluck("tenant_id", &hours).Error; err != nil {
		return nil, err
	}
	if err := acrossTenants(tx).db.Model(&UsageDaily{}).Where("day = ?", day).
		Distinct().Pluck("tenant_id", &days).Error; err != nil {
		return nil, err
	}
	out := append(hours, days...)
	slices.Sort(out)
	return slices.Compact(out), nil
}

// UsageDayRolled reports whether day's usage is rolled up.
func (s *Store) UsageDayRolled(ctx context.Context, day rollup.Day) (bool, error) {
	var n int64
	err := s.reader().WithContext(ctx).Model(&UsageRolledDay{}).Where("day = ?", int32(day)).Count(&n).Error
	return n > 0, err
}

// usageRetainBatch bounds one delete, so retention never holds the writer
// long.
const usageRetainBatch = 5000

// RetainUsage deletes hour rows older than hourCutoffMS and day rows before
// dayCutoff, in batches, and returns how many went. Retention is the
// installation's, so it deletes every tenant's rows (ADR 0099 decision 6).
func (s *Store) RetainUsage(ctx context.Context, hourCutoffMS int64, dayCutoff rollup.Day) (int64, error) {
	var total int64
	for _, step := range []struct {
		table, column string
		cutoff        int64
	}{
		{"usage_hourly", "hour_ms", hourCutoffMS},
		{"usage_daily", "day", int64(dayCutoff)},
		{"usage_rolled_days", "day", int64(dayCutoff)},
	} {
		for {
			if err := ctx.Err(); err != nil {
				return total, err
			}
			res := acrossTenants(s.db).db.WithContext(ctx).Exec(`DELETE FROM `+step.table+` WHERE rowid IN (SELECT rowid FROM `+
				step.table+` WHERE `+step.column+` < ? LIMIT ?)`, step.cutoff, usageRetainBatch)
			if res.Error != nil {
				return total, fmt.Errorf("retain %s: %w", step.table, res.Error)
			}
			total += res.RowsAffected
			if res.RowsAffected < usageRetainBatch {
				break
			}
		}
	}
	return total, nil
}

// UsageRowCounts is how many hour and day rows the usage of every tenant
// holds, for the data retention's status.
func (s *Store) UsageRowCounts(ctx context.Context) (hourly, daily int64, err error) {
	db := acrossTenants(s.reader().WithContext(ctx)).db
	if err := db.Model(&UsageHourly{}).Count(&hourly).Error; err != nil {
		return 0, 0, err
	}
	err = db.Model(&UsageDaily{}).Count(&daily).Error
	return hourly, daily, err
}

// UsageRollupState reads the state row; the first call of a fresh database
// creates it with live accumulation starting at now.
func (s *Store) UsageRollupState(now time.Time) (UsageRollupState, error) {
	var state UsageRollupState
	err := s.db.Transaction(func(tx *gorm.DB) error {
		err := tx.First(&state, 1).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			state = UsageRollupState{ID: 1, LiveSinceMS: now.UnixMilli(), BackfillThroughMS: now.UnixMilli()}
			return tx.Create(&state).Error
		}
		return err
	})
	return state, err
}

// DeletedDeployments returns the names deleted deployments left, by id.
func (s *Store) DeletedDeployments(ids []uint) (map[uint]DeletedDeployment, error) {
	out := map[uint]DeletedDeployment{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []DeletedDeployment
	if err := acrossTenants(s.reader()).db.Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.ID] = r
	}
	return out, nil
}

// GPUTimeSnapshot is what the card-time sampler reads once a minute: the
// cards every awake instance holds and every card of an online node, each
// in lean columns (one indexed read per table, no instance specs).
type GPUTimeSnapshot struct {
	Holdings []GPUHolding
	Cards    []GPU
	// NodeUUIDs names the online nodes by ID: GPU samples carry the UUID.
	NodeUUIDs map[uint]string
	// NodeHosts are the online nodes by ID, in the columns a card's vendor
	// is admitted on: the sampler counts a card as capacity only where the
	// node's runtime carries it (Node.CardTakesWork).
	NodeHosts map[uint]Node
}

// GPUHolding is an instance holding cards: its deployment, node and the
// cards' identities (Instance.GPUIdents), with the deployment's dGPU memory
// limit (0 for whole cards) and owner: its tenant and owner account, which
// the metered card time is recorded under (ADR 0103 decision 1). TenantID
// is 0 when the deployment was gone by the time it was read.
type GPUHolding struct {
	DeploymentID   uint
	NodeID         uint
	Idents         []string
	VRAMLimitBytes int64
	TenantID       TenantID
	OwnerAccountID uint
}

// GPUTimeSnapshot reads the card-time sampler's view under ctx.
func (s *Store) GPUTimeSnapshot(ctx context.Context) (GPUTimeSnapshot, error) {
	var out GPUTimeSnapshot
	if err := ctx.Err(); err != nil {
		return out, err
	}
	db := s.reader().WithContext(ctx)
	var nodes []Node
	if err := acrossTenants(db).db.Select("ID", "UUID", "OS", "Arch", "RuntimeDriver", "Framework").Where("state = ?", NodeStateOnline).Find(&nodes).Error; err != nil {
		return out, err
	}
	online := make([]uint, 0, len(nodes))
	out.NodeUUIDs = make(map[uint]string, len(nodes))
	out.NodeHosts = make(map[uint]Node, len(nodes))
	for _, n := range nodes {
		online = append(online, n.ID)
		out.NodeUUIDs[n.ID] = n.UUID
		out.NodeHosts[n.ID] = n
	}
	if len(online) > 0 {
		if err := acrossTenants(db).db.Select("ID", "NodeID", "Ident", "Index", "UUID", "Name", "Vendor", "ArchID", "ComputeCapability", "MemoryTotal", "Ownership", "HealthStatus", "ForeignProcesses", "SchedulingStopped", "SchedulingAllowedAt", "SchedulingHeldBy").
			Where("node_id IN ?", online).Find(&out.Cards).Error; err != nil {
			return out, err
		}
	}
	var insts []Instance
	if err := acrossTenants(db).db.Select("DeploymentID", "NodeID", "GPUIdents").
		Where("state IN ? AND sleep_level = 0", []string{proto.InstRunning, proto.InstStarting}).Find(&insts).Error; err != nil {
		return out, err
	}
	depIDs := map[uint]bool{}
	for _, in := range insts {
		var idents []string
		if json.Unmarshal([]byte(in.GPUIdents), &idents) != nil || len(idents) == 0 {
			continue
		}
		out.Holdings = append(out.Holdings, GPUHolding{DeploymentID: in.DeploymentID, NodeID: in.NodeID, Idents: idents})
		depIDs[in.DeploymentID] = true
	}
	if len(depIDs) == 0 {
		return out, nil
	}
	ids := make([]uint, 0, len(depIDs))
	for id := range depIDs {
		ids = append(ids, id)
	}
	var deps []Deployment
	// Columns are named by field: GORM spells VRAMLimitBytes' column its own
	// way, and a hand-written name is how a query drifts from the entity.
	if err := acrossTenants(db).db.Select("ID", "VRAMLimitBytes", "TenantID", "OwnerAccountID").Where("id IN ?", ids).Find(&deps).Error; err != nil {
		return out, err
	}
	byID := make(map[uint]Deployment, len(deps))
	for _, d := range deps {
		byID[d.ID] = d
	}
	for i := range out.Holdings {
		d := byID[out.Holdings[i].DeploymentID]
		out.Holdings[i].VRAMLimitBytes = max(d.VRAMLimitBytes, 0)
		out.Holdings[i].TenantID, out.Holdings[i].OwnerAccountID = d.TenantID, d.OwnerAccountID
	}
	return out, nil
}
