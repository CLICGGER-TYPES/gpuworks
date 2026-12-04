//go:build !tenantguard

package store

import "gorm.io/gorm"

// Without the tenantguard build tag the dynamic check of ADR 0094 decision 5
// (tenant_guard.go) is not compiled in: nothing is installed, nothing is
// skipped and nothing is marked, so production statements carry no extra
// cost, on the per-event paths of the tenant handles too (ADR 0099
// decision 2). Each function returns its db as it is. A mark takes a db that
// has not started a statement, which the tagged build enforces
// (tenant_marks.go), so both builds chain from it alike.

func uncheckedDB(db *gorm.DB) *gorm.DB { return db }

func installTenantGuard(*gorm.DB) {}

func markTenant(db *gorm.DB, _ TenantID) *gorm.DB { return db }

func markAcrossTenants(db *gorm.DB) *gorm.DB { return db }

func markParentIDs(db *gorm.DB, _, _ string, _ ...uint) *gorm.DB { return db }
