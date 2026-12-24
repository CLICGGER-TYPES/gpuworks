package store

import (
	"fmt"
	"slices"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

// TenantID names a tenant (ADR 0094).
type TenantID uint

// DefaultTenantID is the tenant every installation has from the start
// (ADR 0094 decision 2). Every account that existed before migration 257 is
// in it, and so is every account made until a second tenant can be created,
// so an installation with this one tenant behaves as it did before tenants
// existed. A row that names no tenant is refused, not put here (decision 6).
// The role ceiling reads the same value (auth.DefaultTenantID).
const DefaultTenantID TenantID = auth.DefaultTenantID

// DefaultTenantSlug is the slug of DefaultTenantID.
const DefaultTenantSlug = "default"

// tenantOwnedTables are the tables whose rows belong to a tenant (ADR 0094
// decision 1). The list only grows: the checks of decision 5 and the raw
// inserts below look a table up here.
var tenantOwnedTables = []string{"users", "user_identities", "deployments", "deleted_deployments", "instances", "api_keys", "batches", "batch_files", "benchmark_runs", "usage_hourly", "usage_daily",
	"management_sessions", "platform_tokens", "sign_in_tickets", "mfa_factors", "mfa_totp_factors", "mfa_challenges", "card_time_hourly", "card_time_daily",
	"quality_hourly", "quality_daily", "sched_deployment_hourly", "sched_deployment_daily",
	"private_origins", "deployment_origins", "community_operations", "audit_events"}

// tenantChildTable is a tenant child table (ADR 0099 decision 2): its rows
// store no tenant_id and belong to the tenant of the parent rows their
// foreign keys name. Each key is a column and the tenant-owned tables its id
// may name a row of, by that row's id: one table, or several when the parent
// row is in either (an event's deployment_id names a deployment, or after
// the deletion its deleted_deployments row). A child with two keys, such as
// a grant of one key on one deployment, names both, and each row's parents
// are in the same tenant.
type tenantChildTable struct {
	table string
	keys  []tenantParentKey
}

type tenantParentKey struct {
	column  string
	parents []string
	// text says the parents' ids are text (a batch's random id), not
	// integers.
	text bool
}

// tenantChildTables are the tenant child tables the dynamic check of ADR
// 0094 decision 5 knows (tenant_guard_child.go). The list only grows, a
// group of tables at a time, together with their handle methods and the
// static lists in scripts/check_architecture.sh (ADR 0099, implementation
// step 3); a parent is on tenantOwnedTables.
var tenantChildTables = []tenantChildTable{
	{table: "deployment_node_requirements", keys: []tenantParentKey{{column: "deployment_id", parents: []string{"deployments"}}}},
	{table: "lifecycle_schedules", keys: []tenantParentKey{{column: "deployment_id", parents: []string{"deployments"}}}},
	// An event outlives its deployment: after the deletion its parent is
	// the deleted_deployments row written in the same transaction.
	{table: "instance_events", keys: []tenantParentKey{{column: "deployment_id", parents: []string{"deployments", "deleted_deployments"}}}},
	{table: "instance_model_files", keys: []tenantParentKey{{column: "instance_id", parents: []string{"instances"}}}},
	// A grant names a key and a deployment, both of one tenant: the
	// key's, which the grant's writer checks for the deployment.
	{table: "api_key_deployments", keys: []tenantParentKey{
		{column: "api_key_id", parents: []string{"api_keys"}},
		{column: "deployment_id", parents: []string{"deployments"}},
	}},
	{table: "batch_metadata", keys: []tenantParentKey{{column: "batch_id", parents: []string{"batches"}, text: true}}},
	{table: "batch_result_segments", keys: []tenantParentKey{{column: "batch_id", parents: []string{"batches"}, text: true}}},
	{table: "benchmark_points", keys: []tenantParentKey{{column: "run_id", parents: []string{"benchmark_runs"}}}},
	{table: "notice_reads", keys: []tenantParentKey{{column: "user_id", parents: []string{"users"}}}},
}

// writesTenant refuses a raw insert into a tenant-owned table that does not
// name tenant_id. The column has no default (ADR 0094 decision 6), so the
// database would refuse such a row anyway; this says why, at the statement,
// before any row is written.
func writesTenant(table string, columns []string) error {
	if !slices.Contains(tenantOwnedTables, table) || slices.Contains(columns, "tenant_id") {
		return nil
	}
	return fmt.Errorf("an insert into %s must write tenant_id (ADR 0094 decision 6)", table)
}

// Tenant is the ownership scope of core rows (ADR 0094): an account and the
// identities linked to it belong to exactly one tenant. The default tenant is
// written by migration 257 and never removed, because a scope that can
// disappear would orphan what it owns.
//
// Ownership: platform.
type Tenant struct {
	ID   TenantID `gorm:"primaryKey"`
	Slug string   `gorm:"uniqueIndex;size:64;not null"`
	Name string   `gorm:"size:128;not null"`
	// CreatedAt is when the tenant was made.
	CreatedAt time.Time
	// DisabledAt is when the tenant was disabled, nil while it is enabled;
	// DisableReason is why (admin, policy or security), set exactly when
	// DisabledAt is (ADR 0100 decision 5, migration 318). Both are read and
	// written only in account_state.go (budget
	// account_state_reads_outside_refusal). Migration 318 adds the columns
	// with the table's constraints: both empty together, the reason one of
	// the three, and the default tenant never disabled.
	DisabledAt    *time.Time
	DisableReason *string `gorm:"size:16"`
}
