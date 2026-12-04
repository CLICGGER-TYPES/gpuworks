//go:build !tenantguard

package store

import (
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// Without the tenantguard tag the handles' marks are free: each returns the
// db it was given and allocates nothing, so a handle method on a per-event
// path costs what the statement costs (ADR 0099 decision 2). The suite runs
// with the tag everywhere (make test, CI), so this runs only without it:
//
//	CGO_ENABLED=0 go test -run TestTenantMarksAreFreeWithoutTheTag ./internal/server/store/
func TestTenantMarksAreFreeWithoutTheTag(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	id := uint(7)
	for name, mark := range map[string]func() *gorm.DB{
		"markTenant":        func() *gorm.DB { return markTenant(db, 2) },
		"markAcrossTenants": func() *gorm.DB { return markAcrossTenants(db) },
		"markParentIDs":     func() *gorm.DB { return markParentIDs(db, "fixture_events", "deployment_id", id) },
		"uncheckedDB":       func() *gorm.DB { return uncheckedDB(db) },
	} {
		if got := mark(); got != db {
			t.Errorf("%s returned another db", name)
		}
		if n := testing.AllocsPerRun(100, func() { _ = mark() }); n != 0 {
			t.Errorf("%s allocates %v times, want 0", name, n)
		}
	}
}
