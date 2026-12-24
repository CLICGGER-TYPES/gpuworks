//go:build tenantguard

package store

import (
	"testing"

	"gorm.io/gorm"
)

// The tenant check keeps an audit event in the tenant of its row: neither
// another tenant's handle nor the cross-tenant one inserts it.
//
//	CGO_ENABLED=0 go test -tags tenantguard -run TestAnAuditRowOfAnotherTenantIsRefused ./internal/server/store/
func TestAnAuditRowOfAnotherTenantIsRefused(t *testing.T) {
	s := newAuditStore(t)
	insert := func(handle func(tx *gorm.DB) *gorm.DB) error {
		return s.db.Transaction(func(tx *gorm.DB) error {
			row := auditRowOf(auditEventAt(2, "1", auditTestTime))
			row.ID, row.HashVersion, row.PrevHash, row.Hash = 1, 1, make([]byte, 32), make([]byte, 32)
			return handle(probeTenantGuard(tx)).Create(row).Error
		})
	}
	refused(t, "a row of tenant 2 from tenant 1's handle", insert(s.InTenant(1).mark))
	refused(t, "a row from the cross-tenant handle", insert(func(tx *gorm.DB) *gorm.DB { return acrossTenants(tx).auditEvents() }))
	passed(t, "a row of tenant 2 from its own handle", insert(s.InTenant(2).mark))
	if rows := storedAudit(t, s); len(rows) != 1 || rows[0].TenantID != 2 {
		t.Fatalf("stored %+v, want the one row of tenant 2", rows)
	}
}
