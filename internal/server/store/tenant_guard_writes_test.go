//go:build tenantguard

package store

import (
	"fmt"
	"strings"
	"testing"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Run with the tag that compiles the check in, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestTenantGuardChecksWhatAWrite' ./internal/server/store/

// The values an insert or update writes are part of the statement: GORM
// writes an expression or a subquery among them into the SQL, so one that
// reads a guarded table copies another tenant's data into the row written.
// Each refused form below copies a value of the second tenant if the rule
// that refuses it is removed.
func TestTenantGuardChecksWhatAWriteCopies(t *testing.T) {
	st, first, second := openChildFixture(t)
	carol, _, err := second.CreateExternalUser("carol", "acme", "corp:9")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Exec("UPDATE fixture_events SET kind = 'secret' WHERE deployment_id = 2").Error; err != nil {
		t.Fatal(err)
	}
	h := probeTenantGuard(first.db())
	theirKind := func() *gorm.DB { return h.Raw("SELECT kind FROM fixture_events WHERE deployment_id = 2") }
	theirName := func() *gorm.DB { return h.Model(&User{}).Select("username").Where("id = ?", carol.ID) }
	ownEvent := func() *gorm.DB { return h.Model(&fixtureEvent{}).Where("deployment_id = ?", 1) }
	ownUser := func() *gorm.DB { return first.users(h).Where("username = ?", "admin") }

	refused(t, "a child update setting a raw subquery on another tenant's child", ownEvent().Update("kind", theirKind()).Error)
	refused(t, "a child update setting a subquery on users", ownEvent().Updates(map[string]any{"kind": theirName()}).Error)
	refused(t, "a child update setting an expression naming users", ownEvent().
		Update("kind", gorm.Expr("(SELECT username FROM users WHERE id = ?)", carol.ID)).Error)
	refused(t, "a child update with a SET clause reading a child", ownEvent().
		Clauses(clause.Set{{Column: clause.Column{Name: "kind"}, Value: theirKind()}}).Updates(map[string]any{}).Error)
	refused(t, "a child insert writing a raw subquery", h.Model(&fixtureEvent{}).
		Create(map[string]any{"deployment_id": 1, "kind": h.Raw("(SELECT kind FROM fixture_events WHERE deployment_id = 2)")}).Error)
	refused(t, "a users update setting a subquery on users", ownUser().Update("role", theirName()).Error)
	refused(t, "a users update setting a raw subquery on users", ownUser().
		Update("role", h.Raw("(SELECT username FROM users WHERE id = ?)", carol.ID)).Error)
	refused(t, "a users insert writing a raw subquery on users", h.Model(&User{}).
		Create(map[string]any{"tenant_id": DefaultTenantID, "username": h.Raw("(SELECT username || '-copy' FROM users WHERE id = ?)", carol.ID), "role": "user"}).Error)
	refused(t, "a users upsert setting a subquery on users on conflict", h.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "username"}},
		DoUpdates: clause.Set{{Column: clause.Column{Name: "role"}, Value: theirName()}},
	}).Create(&User{TenantID: DefaultTenantID, Username: "admin", Role: "admin"}).Error)
	refused(t, "a node update setting a subquery on users", h.Model(&Node{}).Where("id = ?", 1).Update("name", theirName()).Error)

	// What the statement's own row holds is not another table.
	passed(t, "a child update setting an expression on its own columns", ownEvent().Update("kind", gorm.Expr("upper(kind)")).Error)
	passed(t, "a users update setting an expression on its own columns", ownUser().Update("role", gorm.Expr("lower(users.role)")).Error)

	var kinds []string
	if err := st.DB().Model(&fixtureEvent{}).Order("deployment_id").Pluck("kind", &kinds).Error; err != nil || strings.Join(kinds, ",") != "A,secret,a,a" {
		t.Fatalf("events after the writes = %v (%v), want A,secret,a,a: only deployment 1's own value changed", kinds, err)
	}
	var names []string
	if err := st.DB().Model(&User{}).Order("id").Pluck("username", &names).Error; err != nil || strings.Join(names, ",") != "admin,carol" {
		t.Fatalf("users after the writes = %v (%v), want admin,carol", names, err)
	}
}

// An insert or update writes the table its INSERT or UPDATE clause names,
// and OR REPLACE deletes the row it conflicts with: a clause can take a
// statement to another table, or onto another tenant's row. Each refused
// form below writes or replaces a row of the second tenant, or a table the
// statement does not name, if the rule that refuses it is removed.
func TestTenantGuardChecksWhatAWriteClauseTargets(t *testing.T) {
	st, first, second := openChildFixture(t)
	carol, _, err := second.CreateExternalUser("carol", "acme", "corp:9")
	if err != nil {
		t.Fatal(err)
	}
	h := probeTenantGuard(first.db())
	replace := clause.Insert{Modifier: "OR REPLACE"}

	refused(t, "a child INSERT OR REPLACE over another tenant's event", h.Clauses(replace).
		Create(&fixtureEvent{ID: 2, DeploymentID: 1, Kind: "replaced"}).Error)
	refused(t, "a tenant table INSERT OR REPLACE over another tenant's row", h.Clauses(replace).
		Create(&fixtureDeployment{ID: 2, TenantID: DefaultTenantID, State: "stolen"}).Error)
	refused(t, "a users INSERT OR REPLACE over another tenant's user", h.Clauses(replace).
		Create(&User{ID: carol.ID, TenantID: DefaultTenantID, Username: "replaced", Role: "user"}).Error)
	refused(t, "a users INSERT OR REPLACE from the cross-tenant handle", markAcrossTenants(probeTenantGuard(st.db)).Clauses(replace).
		Create(&User{ID: carol.ID, TenantID: 2, Username: "replaced", Role: "user"}).Error)
	refused(t, "a users UPDATE OR REPLACE", first.users(h).Where("username = ?", "admin").
		Clauses(clause.Update{Modifier: "OR REPLACE"}).Update("username", "carol").Error)
	refused(t, "an insert modifier that is not a conflict resolution", h.Clauses(clause.Insert{Modifier: "OR IGNORE INTO users DEFAULT VALUES; --"}).
		Create(&Node{Name: "n"}).Error)
	refused(t, "a delete modifier", h.Model(&Node{}).Clauses(clause.Delete{Modifier: "FROM users WHERE 1 = 1 OR"}).
		Where("id = ?", 0).Delete(&Node{}).Error)
	refused(t, "a node insert whose clause writes users", h.Table("nodes").Clauses(clause.Insert{Table: clause.Table{Name: "users"}}).
		Create(map[string]any{"tenant_id": 2, "username": "planted", "role": "admin"}).Error)
	refused(t, "a node update whose clause writes users", h.Model(&Node{}).Where("1 = 1").
		Clauses(clause.Update{Table: clause.Table{Name: "users"}}).Updates(map[string]any{"role": "admin"}).Error)

	passed(t, "a node INSERT OR IGNORE", h.Clauses(clause.Insert{Modifier: "OR IGNORE"}).Create(&Node{Name: "ignored"}).Error)
	passed(t, "a users insert that ignores a conflict", h.Clauses(clause.Insert{Modifier: "OR IGNORE"}).
		Create(&User{ID: carol.ID, TenantID: DefaultTenantID, Username: "ignored", Role: "user"}).Error)

	var after User
	if err := st.DB().First(&after, carol.ID).Error; err != nil || after.TenantID != 2 || after.Username != "carol" || after.Role != "user" {
		t.Fatalf("carol after the writes = %+v (%v), want her row unchanged", after, err)
	}
	var planted int64
	if err := st.DB().Model(&User{}).Where("username = ?", "planted").Count(&planted).Error; err != nil || planted != 0 {
		t.Fatalf("users named planted = %d (%v), want none", planted, err)
	}
}

// A row's tenant and a child's parents do not change to another tenant's,
// whichever way an update names the column: a map key in any case (SQLite
// reads column names so), a SET clause, or an upsert's assignments. Each
// refused form below moves a row of the handle's tenant to the second
// tenant if the rule that refuses it is removed.
func TestTenantGuardChecksWhatAWriteMovesRowsTo(t *testing.T) {
	st, first, _ := openChildFixture(t)
	h := probeTenantGuard(first.db())
	ownEvent := func() *gorm.DB { return h.Model(&fixtureEvent{}).Where("deployment_id = ?", 1) }
	ownDeployment := func() *gorm.DB {
		return h.Model(&fixtureDeployment{}).Where("tenant_id = ?", DefaultTenantID).Where("id = ?", 1)
	}

	refused(t, "a child update with an upper-case key", ownEvent().Updates(map[string]any{"DEPLOYMENT_ID": 2}).Error)
	refused(t, "a child update with a mixed-case key", ownEvent().Update("Deployment_Id", 2).Error)
	refused(t, "a child update with the key under two spellings", ownEvent().Updates(map[string]any{"deployment_id": 1, "DEPLOYMENT_ID": 2}).Error)
	refused(t, "a child update with a SET clause on the key", ownEvent().
		Clauses(clause.Set{{Column: clause.Column{Name: "deployment_id"}, Value: 2}}).Updates(map[string]any{"kind": "k"}).Error)
	refused(t, "a child insert with the key under two spellings", h.Model(&fixtureEvent{}).
		Create(map[string]any{"deployment_id": 1, "Deployment_ID": 2, "kind": "k"}).Error)
	refused(t, "a child upsert that sets the key on conflict", h.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key_id"}, {Name: "deployment_id"}},
		DoUpdates: clause.Set{{Column: clause.Column{Name: "deployment_id"}, Value: 2}},
	}).Create(&fixtureGrant{KeyID: 1, DeploymentID: 1}).Error)
	refused(t, "a tenant table update moving its row to another tenant", ownDeployment().Update("tenant_id", 2).Error)
	refused(t, "a tenant table update with an upper-case tenant key", ownDeployment().Updates(map[string]any{"TENANT_ID": 2}).Error)
	refused(t, "a tenant table update with a SET clause on the tenant", ownDeployment().
		Clauses(clause.Set{{Column: clause.Column{Name: "tenant_id"}, Value: 2}}).Updates(map[string]any{"state": "s"}).Error)
	refused(t, "a users upsert that sets the tenant on conflict", h.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "tenant_id"}, {Name: "username"}}, DoUpdates: clause.Set{{Column: clause.Column{Name: "tenant_id"}, Value: 2}},
	}).Create(&User{TenantID: DefaultTenantID, Username: "admin", Role: "admin"}).Error)

	passed(t, "a child update with an upper-case key to its own tenant's parent", ownEvent().Updates(map[string]any{"DEPLOYMENT_ID": 3}).Error)
	passed(t, "a tenant table update that keeps its tenant", ownDeployment().Updates(map[string]any{"tenant_id": DefaultTenantID, "state": "kept"}).Error)
	passed(t, "a users upsert that takes the inserted tenant on conflict", h.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "tenant_id"}, {Name: "username"}}, DoUpdates: clause.AssignmentColumns([]string{"tenant_id", "role"}),
	}).Create(&User{TenantID: DefaultTenantID, Username: "admin", Role: "admin"}).Error)

	var evs []fixtureEvent
	if err := st.DB().Order("id").Find(&evs).Error; err != nil {
		t.Fatal(err)
	}
	var deployments []string
	for _, ev := range evs {
		deployments = append(deployments, fmt.Sprint(ev.DeploymentID))
	}
	if got := strings.Join(deployments, ","); got != "3,2,3,4" {
		t.Fatalf("events' deployments after the updates = %s, want 3,2,3,4: deployment 1's event moved only to deployment 3", got)
	}
	var d fixtureDeployment
	if err := st.DB().First(&d, 1).Error; err != nil || d.TenantID != DefaultTenantID || d.State != "kept" {
		t.Fatalf("deployment 1 after the updates = %+v (%v), want it in the first tenant", d, err)
	}
}

// A write's SQL is read whole, not only its WHERE: a value that comments
// out the rest or a column that is not a plain name takes the WHERE away,
// RETURNING can read any table, and a clause the check does not know is
// SQL it cannot read. A parent subquery keeps the columns and the table
// it shows, and a raw update cannot move a child's rows to another parent.
// Each refused form below reads or writes the second tenant's rows if the
// rule that refuses it is removed.
func TestTenantGuardChecksWhatAWriteWritesBeforeItsWhere(t *testing.T) {
	st, first, second := openChildFixture(t)
	if _, _, err := second.CreateExternalUser("carol", "acme", "corp:9"); err != nil {
		t.Fatal(err)
	}
	h := probeTenantGuard(first.db())
	ownUser := func() *gorm.DB { return first.users(h).Where("username = ?", "admin") }
	ownEvent := func() *gorm.DB { return h.Model(&fixtureEvent{}).Where("deployment_id = ?", 1) }

	refused(t, "a users update whose value comments out the WHERE", ownUser().Update("role", gorm.Expr("'admin' --")).Error)
	refused(t, "a child update whose value comments out the WHERE", ownEvent().Update("kind", gorm.Expr("'x' /*")).Error)
	refused(t, "a users update whose value ends the statement", ownUser().Update("role", gorm.Expr("'admin'; UPDATE nodes SET name = 'x'")).Error)
	refused(t, "a users update with a raw SET column", ownUser().
		Clauses(clause.Set{{Column: clause.Column{Name: "role = 'user', tenant_id", Raw: true}, Value: 2}}).Updates(map[string]any{}).Error)
	refused(t, "a users update with a map key that is not a name", ownUser().Updates(map[string]any{"role` = 'x', `tenant_id": 2}).Error)
	refused(t, "a users insert with a map key that is not a name", h.Model(&User{}).
		Create(map[string]any{"tenant_id": DefaultTenantID, "username": "dora", "role": "user", "role`, `tenant_id": 2}).Error)
	refused(t, "a users update returning another tenant's names", ownUser().Clauses(clause.Returning{Columns: []clause.Column{
		{Name: "(SELECT group_concat(username) FROM users) AS username", Raw: true}}}).Update("role", "admin").Error)
	refused(t, "a users read with a lock clause", first.users(h).Clauses(clause.Locking{Strength: "UPDATE"}).Find(&[]User{}).Error)
	refused(t, "a parent subquery with a SELECT clause of its own", h.Where("deployment_id IN (?)", h.Model(&fixtureDeployment{}).
		Select("id").Clauses(clause.Select{Columns: []clause.Column{{Name: "id + 1", Raw: true}}}).Where("tenant_id = ?", DefaultTenantID)).
		Find(&[]fixtureEvent{}).Error)
	refused(t, "a parent subquery with a FROM clause of its own", h.Where("deployment_id IN (?)", h.Model(&fixtureDeployment{}).
		Select("id").Clauses(clause.From{Tables: []clause.Table{{Name: "fixture_deleted_deployments"}}}).Where("tenant_id = ?", DefaultTenantID)).
		Find(&[]fixtureEvent{}).Error)
	one := markParentIDs(h, "fixture_events", "deployment_id = ?", 1)
	refused(t, "a raw update that moves a child to another parent", one.Exec("UPDATE fixture_events SET deployment_id = 2 WHERE deployment_id = ?", 1).Error)
	refused(t, "a raw update that sets a quoted key", one.Exec(`UPDATE fixture_events SET kind = 'k', "deployment_id" = 2 WHERE deployment_id = ?`, 1).Error)

	passed(t, "a users update returning its own columns", ownUser().Clauses(clause.Returning{Columns: []clause.Column{{Name: "id"}}}).
		Update("role", "admin").Error)
	passed(t, "a raw update of a child's other columns", one.Exec("UPDATE fixture_events SET kind = ? WHERE deployment_id = ?", "k", 1).Error)

	var roles []string
	if err := st.DB().Model(&User{}).Order("id").Pluck("role", &roles).Error; err != nil || strings.Join(roles, ",") != "admin,user" {
		t.Fatalf("roles after the writes = %v (%v), want admin,user", roles, err)
	}
	var deployments []uint
	if err := st.DB().Model(&fixtureEvent{}).Order("id").Pluck("deployment_id", &deployments).Error; err != nil || fmt.Sprint(deployments) != "[1 2 3 4]" {
		t.Fatalf("events' deployments after the writes = %v (%v), want [1 2 3 4]", deployments, err)
	}
}
