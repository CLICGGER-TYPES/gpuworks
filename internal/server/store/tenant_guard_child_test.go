//go:build tenantguard

package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Run with the tag that compiles the check in, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestTenantGuard.*Child|TestTenantChildTables' ./internal/server/store/

// Fixture tables in the shapes of ADR 0099 decision 2, which exist only in
// these tests: fixture_deployments and fixture_deleted_deployments store
// their tenant; fixture_events is a child whose deployment_id names a row of
// either (a deployment, or after the deletion its record);
// fixture_grants is a child of two parents, a key and a deployment.
type fixtureDeployment struct {
	ID       uint
	TenantID TenantID
	State    string
	Events   []fixtureEvent `gorm:"foreignKey:DeploymentID"`
}

type fixtureDeletedDeployment struct {
	ID       uint `gorm:"primaryKey;autoIncrement:false"`
	TenantID TenantID
}

type fixtureKey struct {
	ID       uint
	TenantID TenantID
}

type fixtureEvent struct {
	ID           uint
	DeploymentID uint
	Kind         string
}

type fixtureGrant struct {
	KeyID        uint `gorm:"primaryKey;autoIncrement:false"`
	DeploymentID uint `gorm:"primaryKey;autoIncrement:false"`
}

var fixtureChildTables = []tenantChildTable{
	{table: "fixture_events", keys: []tenantParentKey{{column: "deployment_id", parents: []string{"fixture_deployments", "fixture_deleted_deployments"}}}},
	{table: "fixture_grants", keys: []tenantParentKey{
		{column: "key_id", parents: []string{"fixture_keys"}},
		{column: "deployment_id", parents: []string{"fixture_deployments"}},
	}},
}

// openChildFixture opens a store with a second tenant and the fixture
// tables, and has the check know them for the rest of the test. Tenant 1
// has deployment 1, deleted deployment 3 and key 1; tenant 2 has
// deployment 2, deleted deployment 4 and key 2; each deployment, live or
// deleted, has one event, and each key a grant on its tenant's deployment.
func openChildFixture(t *testing.T) (st *Store, first, second *TenantStore) {
	t.Helper()
	st = openUserIdentitiesStore(t)
	first, second = probe(t, st)
	db := st.DB()
	if err := db.AutoMigrate(&fixtureDeployment{}, &fixtureDeletedDeployment{}, &fixtureKey{}, &fixtureEvent{}, &fixtureGrant{}); err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{
		&fixtureDeployment{ID: 1, TenantID: 1, State: "running"}, &fixtureDeployment{ID: 2, TenantID: 2, State: "running"},
		&fixtureDeletedDeployment{ID: 3, TenantID: 1}, &fixtureDeletedDeployment{ID: 4, TenantID: 2},
		&fixtureKey{ID: 1, TenantID: 1}, &fixtureKey{ID: 2, TenantID: 2},
		&[]fixtureEvent{{DeploymentID: 1, Kind: "a"}, {DeploymentID: 2, Kind: "a"}, {DeploymentID: 3, Kind: "a"}, {DeploymentID: 4, Kind: "a"}},
		&[]fixtureGrant{{KeyID: 1, DeploymentID: 1}, {KeyID: 2, DeploymentID: 2}},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	g, err := newGuardTables(append(slices.Clone(tenantOwnedTables), "fixture_deployments", "fixture_deleted_deployments", "fixture_keys"),
		append(slices.Clone(tenantChildTables), fixtureChildTables...))
	if err != nil {
		t.Fatal(err)
	}
	prev := guardTablesNow.Swap(g)
	t.Cleanup(func() { guardTablesNow.Store(prev) })
	return st, first, second
}

func passed(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s was refused: %v", what, err)
	}
}

func eventDeployments(t *testing.T, what string, q *gorm.DB) []uint {
	t.Helper()
	var evs []fixtureEvent
	passed(t, what, q.Order("deployment_id").Find(&evs).Error)
	var out []uint
	for _, ev := range evs {
		out = append(out, ev.DeploymentID)
	}
	return out
}

// A statement on a child table from a tenant handle names its parent rows,
// by id, by a subquery on the parent with the tenant or by a join to it with
// the tenant, and the check reads the parents it names by id. Each refused
// form below would read or change another tenant's rows, or rows of no
// tenant, if the rule that refuses it were removed.
func TestTenantGuardChecksChildStatementsByTheirParents(t *testing.T) {
	st, first, _ := openChildFixture(t)
	h := probeTenantGuard(first.db())
	var n int64

	// Reads by parent id: a deployment, a deleted one (the second parent
	// table of the same key), a list, a struct and a map condition.
	if got := eventDeployments(t, "a read by parent id", h.Where("deployment_id = ?", 1)); !slices.Equal(got, []uint{1}) {
		t.Fatalf("read by parent id = %v, want [1]", got)
	}
	if got := eventDeployments(t, "a read by ids in both parent tables", h.Where("deployment_id IN ?", []uint{1, 3})); !slices.Equal(got, []uint{1, 3}) {
		t.Fatalf("read by ids = %v, want [1 3]", got)
	}
	passed(t, "a struct condition", h.Where(&fixtureEvent{DeploymentID: 1}).Find(&[]fixtureEvent{}).Error)
	passed(t, "a map condition with a list", h.Where(map[string]any{"deployment_id": []uint{1, 3}}).Find(&[]fixtureEvent{}).Error)
	passed(t, "a qualified key beside other conditions", h.Where("fixture_events.deployment_id = ?", 1).Where("kind = ? OR kind = ?", "a", "b").Find(&[]fixtureEvent{}).Error)
	passed(t, "an inline condition", h.Find(&[]fixtureEvent{}, "deployment_id = ?", 3).Error)

	// A subquery on a parent that carries the handle's tenant.
	sub := h.Model(&fixtureDeployment{}).Select("id").Where("tenant_id = ?", DefaultTenantID)
	if got := eventDeployments(t, "a subquery on the parent", h.Where("deployment_id IN (?)", sub)); !slices.Equal(got, []uint{1}) {
		t.Fatalf("read by subquery = %v, want [1]", got)
	}
	// A join to the parent with the parent's tenant, which may then filter
	// on the parent's columns too.
	join := "JOIN fixture_deployments ON fixture_deployments.id = fixture_events.deployment_id"
	if got := eventDeployments(t, "a join to the parent", h.Model(&fixtureEvent{}).Joins(join).
		Where("fixture_deployments.tenant_id = ?", DefaultTenantID).Where("fixture_deployments.state = ?", "running")); !slices.Equal(got, []uint{1}) {
		t.Fatalf("read by join = %v, want [1]", got)
	}
	passed(t, "a join written the other way round", h.Model(&fixtureEvent{}).
		Joins("INNER JOIN fixture_deployments ON fixture_events.deployment_id = fixture_deployments.id").
		Where("fixture_deployments.tenant_id = ?", DefaultTenantID).Count(&n).Error)

	// The cross-tenant handle reads every tenant's child rows.
	if err := acrossTenants(probeTenantGuard(st.db)).db.Model(&fixtureEvent{}).Count(&n).Error; err != nil || n != 4 {
		t.Fatalf("the cross-tenant handle counted %d (%v), want 4", n, err)
	}

	// No handle, or no parent at the top of the WHERE.
	refused(t, "a read from the store's own handle", probeTenantGuard(st.db).Where("deployment_id = ?", 1).Find(&[]fixtureEvent{}).Error)
	refused(t, "a count without a parent", h.Model(&fixtureEvent{}).Count(&n).Error)
	refused(t, "a read by another column", h.Where("kind = ?", "a").Find(&[]fixtureEvent{}).Error)
	refused(t, "a read by primary key", h.First(&fixtureEvent{}, 1).Error)
	refused(t, "a tenant predicate on a table without tenant_id", h.Where("tenant_id = ?", DefaultTenantID).Find(&[]fixtureEvent{}).Error)
	refused(t, "a parent predicate an OR undoes", h.Where("deployment_id = ? OR kind = ?", 1, "a").Find(&[]fixtureEvent{}).Error)
	refused(t, "a parent predicate widened by Or", h.Where("deployment_id = ?", 1).Or("deployment_id = ?", 2).Find(&[]fixtureEvent{}).Error)
	refused(t, "a key compared with text", h.Where("deployment_id = ?", "1").Find(&[]fixtureEvent{}).Error)
	refused(t, "a key compared with a scalar subquery", h.Where("deployment_id = (?)", sub).Find(&[]fixtureEvent{}).Error)

	// Parent ids the handle did not read: another tenant's, of either
	// parent table, or no row at all.
	refused(t, "another tenant's deployment", h.Where("deployment_id = ?", 2).Find(&[]fixtureEvent{}).Error)
	refused(t, "another tenant's deleted deployment", h.Where("deployment_id = ?", 4).Find(&[]fixtureEvent{}).Error)
	refused(t, "a list with one id of another tenant", h.Where("deployment_id IN ?", []uint{1, 2}).Find(&[]fixtureEvent{}).Error)
	refused(t, "a map condition of another tenant", h.Where(map[string]any{"deployment_id": 2}).Find(&[]fixtureEvent{}).Error)
	refused(t, "a parent that does not exist", h.Where("deployment_id = ?", 99).Find(&[]fixtureEvent{}).Error)
	refused(t, "parent id 0", h.Where("deployment_id = ?", 0).Find(&[]fixtureEvent{}).Error)

	// Subqueries that do not keep to the handle's tenant's parents.
	refused(t, "a subquery without the tenant", h.Where("deployment_id IN (?)", h.Model(&fixtureDeployment{}).Select("id")).Find(&[]fixtureEvent{}).Error)
	refused(t, "a subquery on another tenant", h.Where("deployment_id IN (?)", h.Model(&fixtureDeployment{}).Select("id").Where("tenant_id = ?", 2)).Find(&[]fixtureEvent{}).Error)
	refused(t, "a subquery on a table that is not the key's parent", h.Where("deployment_id IN (?)", h.Model(&fixtureKey{}).Select("id").Where("tenant_id = ?", DefaultTenantID)).Find(&[]fixtureEvent{}).Error)
	refused(t, "a subquery selecting another column", h.Where("deployment_id IN (?)", h.Model(&fixtureDeployment{}).Select("tenant_id").Where("tenant_id = ?", DefaultTenantID)).Find(&[]fixtureEvent{}).Error)
	refused(t, "a subquery whose tenant an OR undoes", h.Where("deployment_id IN (?)", h.Model(&fixtureDeployment{}).Select("id").Where("tenant_id = ? OR 1 = 1", DefaultTenantID)).Find(&[]fixtureEvent{}).Error)
	refused(t, "a subquery reaching users", h.Where("deployment_id IN (?)", h.Model(&fixtureDeployment{}).Select("id").Where("tenant_id = ?", DefaultTenantID).
		Where("state IN (SELECT username FROM users)")).Find(&[]fixtureEvent{}).Error)

	// Joins other than the one to a parent with its tenant.
	refused(t, "a join without the parent's tenant", h.Model(&fixtureEvent{}).Joins(join).Where("fixture_deployments.state = ?", "running").Find(&[]fixtureEvent{}).Error)
	refused(t, "a join with another tenant", h.Model(&fixtureEvent{}).Joins(join).Where("fixture_deployments.tenant_id = ?", 2).Find(&[]fixtureEvent{}).Error)
	refused(t, "a join on another condition", h.Model(&fixtureEvent{}).Joins("JOIN fixture_deployments ON fixture_deployments.tenant_id = 1").
		Where("fixture_deployments.tenant_id = ?", DefaultTenantID).Find(&[]fixtureEvent{}).Error)
	refused(t, "a join on another column of the parent", h.Model(&fixtureEvent{}).Joins("JOIN fixture_deployments ON fixture_deployments.tenant_id = fixture_events.deployment_id").
		Where("fixture_deployments.tenant_id = ?", DefaultTenantID).Find(&[]fixtureEvent{}).Error)
	refused(t, "a join with an OR in its condition", h.Model(&fixtureEvent{}).Joins(join+" OR 1 = 1").
		Where("fixture_deployments.tenant_id = ?", DefaultTenantID).Find(&[]fixtureEvent{}).Error)
	refused(t, "a join to a table that is not the key's parent", h.Model(&fixtureEvent{}).Joins("JOIN fixture_keys ON fixture_keys.id = fixture_events.deployment_id").
		Where("fixture_keys.tenant_id = ?", DefaultTenantID).Find(&[]fixtureEvent{}).Error)
	refused(t, "a join onto users", h.Model(&fixtureEvent{}).Joins("JOIN users ON users.id = fixture_events.deployment_id").
		Where("deployment_id = ?", 1).Find(&[]fixtureEvent{}).Error)
	refused(t, "a condition naming another tenant-owned table", h.Where("deployment_id = ?", 1).
		Where("kind IN (SELECT username FROM users)").Find(&[]fixtureEvent{}).Error)
	refused(t, "a condition naming a parent that is not joined", h.Where("deployment_id = ?", 1).
		Where("EXISTS (SELECT 1 FROM fixture_deployments WHERE state = 'running')").Find(&[]fixtureEvent{}).Error)
	refused(t, "a child under an alias", h.Table("fixture_events AS e").Where("deployment_id = ?", 1).Find(&[]fixtureEvent{}).Error)

	// Other statements cannot reach a child either.
	refused(t, "a join onto a child", h.Model(&Node{}).Joins("JOIN fixture_events ON fixture_events.id = nodes.id").Find(&[]Node{}).Error)
	refused(t, "a subquery on a child", h.Model(&Node{}).Where("id IN (?)", h.Model(&fixtureEvent{}).Select("id")).Find(&[]Node{}).Error)
}

// Updates and deletes are scoped the same way, and an update cannot move a
// row under another tenant's parent.
func TestTenantGuardChecksChildWritesByTheirParents(t *testing.T) {
	st, first, _ := openChildFixture(t)
	h := probeTenantGuard(first.db())
	ev := h.Model(&fixtureEvent{}).Where("deployment_id = ?", 1)

	passed(t, "an update by parent id", ev.Update("kind", "b").Error)
	passed(t, "an update moving a row to the handle's deleted deployment", h.Model(&fixtureEvent{}).Where("deployment_id = ?", 1).Update("deployment_id", 3).Error)
	passed(t, "an update moving it back with a map", h.Model(&fixtureEvent{}).Where("deployment_id = ?", 3).Updates(map[string]any{"deployment_id": 1}).Error)
	passed(t, "an update of a struct without the key", h.Model(&fixtureEvent{}).Where("deployment_id = ?", 1).Updates(&fixtureEvent{Kind: "c"}).Error)

	refused(t, "an update without a parent", h.Model(&fixtureEvent{}).Where("kind = ?", "b").Update("kind", "x").Error)
	refused(t, "an update of another tenant's rows", h.Model(&fixtureEvent{}).Where("deployment_id = ?", 2).Update("kind", "x").Error)
	refused(t, "an update moving a row under another tenant's deployment", h.Model(&fixtureEvent{}).Where("deployment_id = ?", 1).Update("deployment_id", 2).Error)
	refused(t, "a map update moving a row under another tenant's deleted deployment", h.Model(&fixtureEvent{}).Where("deployment_id = ?", 1).Updates(map[string]any{"DeploymentID": 4}).Error)
	refused(t, "a struct update moving a row", h.Model(&fixtureEvent{}).Where("deployment_id = ?", 1).Updates(&fixtureEvent{DeploymentID: 2}).Error)
	refused(t, "an update moving a row to no parent", h.Model(&fixtureEvent{}).Where("deployment_id = ?", 1).Update("deployment_id", 0).Error)
	refused(t, "an update setting the key to an expression", h.Model(&fixtureEvent{}).Where("deployment_id = ?", 1).Update("deployment_id", gorm.Expr("deployment_id + 1")).Error)
	refused(t, "a delete without a parent", h.Where("kind = ?", "c").Delete(&fixtureEvent{}).Error)
	refused(t, "a delete of another tenant's rows", h.Where("deployment_id = ?", 2).Delete(&fixtureEvent{}).Error)

	rows := func() string {
		var left []fixtureEvent
		if err := st.DB().Order("deployment_id, id").Find(&left).Error; err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range left {
			got = append(got, fmt.Sprintf("%d%s", e.DeploymentID, e.Kind))
		}
		return strings.Join(got, ",")
	}
	// Deployment 3's event moved to 1 and back with deployment 1's own.
	if got := rows(); got != "1c,1c,2a,4a" {
		t.Fatalf("rows after the updates = %s, want 1c,1c,2a,4a: only the handle's tenant's rows changed", got)
	}
	passed(t, "a delete by parent id", h.Where("deployment_id = ?", 1).Delete(&fixtureEvent{}).Error)
	if got := rows(); got != "2a,4a" {
		t.Fatalf("rows after the delete = %s, want 2a,4a", got)
	}
}

// An insert into a child names every key's parent on every row, each of the
// handle's tenant; for a child of two parents both are read.
func TestTenantGuardChecksChildInsertsByTheirParents(t *testing.T) {
	st, first, second := openChildFixture(t)
	h := probeTenantGuard(first.db())

	passed(t, "an insert under the handle's deployment", h.Create(&fixtureEvent{DeploymentID: 1, Kind: "n"}).Error)
	passed(t, "an insert under the handle's deleted deployment", h.Create(&fixtureEvent{DeploymentID: 3, Kind: "n"}).Error)
	passed(t, "a map row by column", h.Table("fixture_events").Create(map[string]any{"deployment_id": 1, "kind": "m"}).Error)
	passed(t, "a map row by field", h.Model(&fixtureEvent{}).Create(map[string]any{"DeploymentID": 3, "Kind": "m"}).Error)
	other := probeTenantGuard(second.db())
	passed(t, "a grant deleted by its key", other.Where("key_id = ?", 2).Delete(&fixtureGrant{}).Error)
	passed(t, "a grant with both parents in the tenant", other.Create(&fixtureGrant{KeyID: 2, DeploymentID: 2}).Error)

	refused(t, "an insert from the store's own handle", probeTenantGuard(st.db).Create(&fixtureEvent{DeploymentID: 1}).Error)
	refused(t, "an insert through the cross-tenant handle", acrossTenants(probeTenantGuard(st.db)).db.Create(&fixtureEvent{DeploymentID: 1}).Error)
	refused(t, "an insert under another tenant's deployment", h.Create(&fixtureEvent{DeploymentID: 2}).Error)
	refused(t, "an insert under another tenant's deleted deployment", h.Create(&fixtureEvent{DeploymentID: 4}).Error)
	refused(t, "an insert under no parent", h.Create(&fixtureEvent{Kind: "x"}).Error)
	refused(t, "an insert under a parent that does not exist", h.Create(&fixtureEvent{DeploymentID: 99}).Error)
	refused(t, "a map row without its parent", h.Table("fixture_events").Create(map[string]any{"kind": "x"}).Error)
	refused(t, "a map row with a nil parent", h.Table("fixture_events").Create(map[string]any{"deployment_id": nil}).Error)
	refused(t, "a batch with one row of another tenant", h.Create(&[]fixtureEvent{{DeploymentID: 1}, {DeploymentID: 2}}).Error)
	refused(t, "a grant on another tenant's deployment", h.Create(&fixtureGrant{KeyID: 1, DeploymentID: 2}).Error)
	refused(t, "a grant of another tenant's key", h.Create(&fixtureGrant{KeyID: 2, DeploymentID: 1}).Error)
	refused(t, "a grant without its key", h.Create(&fixtureGrant{DeploymentID: 1}).Error)
}

// A child of two parents is checked through whichever key a statement
// filters by, and through the parent it joins.
func TestTenantGuardChecksATwoParentChildByEachKey(t *testing.T) {
	_, first, second := openChildFixture(t)
	h := probeTenantGuard(first.db())
	var grants []fixtureGrant

	passed(t, "grants by key", h.Where("key_id = ?", 1).Find(&grants).Error)
	passed(t, "grants by deployment", h.Where("deployment_id = ?", 1).Find(&grants).Error)
	passed(t, "grants by both", h.Where("key_id = ? AND deployment_id = ?", 1, 1).Find(&grants).Error)
	passed(t, "grants by key and deployment, separately", h.Where("key_id = ?", 1).Where("deployment_id IN ?", []uint{1}).Find(&grants).Error)
	passed(t, "grants joined to their deployments", h.Model(&fixtureGrant{}).
		Joins("JOIN fixture_deployments ON fixture_deployments.id = fixture_grants.deployment_id").
		Where("fixture_deployments.tenant_id = ?", DefaultTenantID).Find(&grants).Error)
	passed(t, "grants by a subquery on the keys", h.Where("key_id IN (?)", h.Model(&fixtureKey{}).Select("id").Where("tenant_id = ?", DefaultTenantID)).Find(&grants).Error)
	if err := probeTenantGuard(second.db()).Where("key_id = ?", 2).Find(&grants).Error; err != nil || len(grants) != 1 || grants[0].DeploymentID != 2 {
		t.Fatalf("the second tenant's grants = %v (%v), want its one grant on deployment 2", grants, err)
	}

	refused(t, "grants of another tenant's key", h.Where("key_id = ?", 2).Find(&grants).Error)
	refused(t, "grants on another tenant's deployment", h.Where("deployment_id = ?", 2).Find(&grants).Error)
	refused(t, "grants by the handle's key on another tenant's deployment", h.Where("key_id = ? AND deployment_id = ?", 1, 2).Find(&grants).Error)
	refused(t, "a subquery on the wrong parent of a key", h.Where("key_id IN (?)", h.Model(&fixtureDeployment{}).Select("id").Where("tenant_id = ?", DefaultTenantID)).Find(&grants).Error)
	refused(t, "a join on the wrong key", h.Model(&fixtureGrant{}).
		Joins("JOIN fixture_deployments ON fixture_deployments.id = fixture_grants.key_id").
		Where("fixture_deployments.tenant_id = ?", DefaultTenantID).Find(&grants).Error)
}

// Raw SQL on a child is accepted only from a handle method that bound the
// exact condition it filters the child by and the parent ids that condition
// may take: the condition must stand ANDed at the top of the WHERE of every
// read of the child, with arguments among the bound ids, and the check
// reads the bound parents. Each refused form below reads or changes rows of
// another tenant with the bound ids alone among its arguments, or names the
// child where no binding can scope it.
func TestTenantGuardChecksRawChildSQLByItsBoundCondition(t *testing.T) {
	st, first, _ := openChildFixture(t)
	h := probeTenantGuard(first.db())
	const q = "SELECT * FROM fixture_events WHERE deployment_id = ? ORDER BY id DESC"
	one := markParentIDs(h, "fixture_events", "deployment_id = ?", 1)
	var evs []fixtureEvent

	passed(t, "raw SQL with its bound condition", one.Raw(q, 1).Scan(&evs).Error)
	if len(evs) != 1 || evs[0].DeploymentID != 1 {
		t.Fatalf("raw read = %v, want the event of deployment 1", evs)
	}
	passed(t, "raw SQL bound to a deleted deployment", markParentIDs(h, "fixture_events", "deployment_id = ?", 3).Raw(q, 3).Scan(&evs).Error)
	passed(t, "raw SQL with a bound IN list", markParentIDs(h, "fixture_events", "deployment_id IN ?", 1, 3).
		Raw("SELECT * FROM fixture_events WHERE deployment_id IN ?", []uint{1, 3}).Scan(&evs).Error)
	passed(t, "raw SQL with part of a bound IN list", markParentIDs(h, "fixture_events", "deployment_id IN ?", 1, 3).
		Raw("SELECT * FROM fixture_events WHERE deployment_id IN ?", []uint{3}).Scan(&evs).Error)
	passed(t, "raw SQL that ANDs more conditions, a literal with OR and parentheses included", one.
		Raw("SELECT * FROM fixture_events WHERE kind <> 'x OR (1 = 1)' AND deployment_id = ? AND (id > ? OR id < ?)", 1, 0, 0).Scan(&evs).Error)
	passed(t, "raw SQL with its own qualified columns and an alias-free nested window", one.Raw(`SELECT id, deployment_id FROM (
		SELECT fixture_events.id, fixture_events.deployment_id, LEAD(kind) OVER (ORDER BY id) AS next_kind
		FROM fixture_events WHERE deployment_id = ?
	) WHERE (next_kind IS NULL OR next_kind <> 'z') AND (? = 0 OR id < ?) ORDER BY id DESC LIMIT ?`, 1, 0, 0, 10).Scan(&evs).Error)
	passed(t, "raw SQL with a BETWEEN in parentheses beside the condition", one.
		Raw("SELECT * FROM fixture_events WHERE deployment_id = ? AND (id BETWEEN ? AND ?)", 1, 0, 9).Scan(&evs).Error)
	passed(t, "raw SQL with every arm of a UNION scoped", one.
		Raw("SELECT * FROM fixture_events WHERE deployment_id = ? UNION ALL SELECT * FROM fixture_events WHERE deployment_id = ?", 1, 1).Scan(&evs).Error)
	passed(t, "raw SQL with quoted names", one.Raw(`SELECT * FROM "fixture_events" WHERE "deployment_id" = ?`, 1).Scan(&evs).Error)
	passed(t, "a raw update with its bound condition", one.Exec("UPDATE fixture_events SET kind = ? WHERE deployment_id = ?", "r", 1).Error)
	passed(t, "a raw delete with its bound condition", markParentIDs(h, "fixture_events", "deployment_id = ?", 3).Exec("DELETE FROM fixture_events WHERE deployment_id = ?", 3).Error)

	// The bound ids among the arguments are not enough: the condition must
	// be the one bound, ANDed at the top.
	refused(t, "an OR of the bound condition and another id", one.Raw("SELECT * FROM fixture_events WHERE deployment_id = ? OR deployment_id = ?", 1, 2).Scan(&evs).Error)
	refused(t, "an OR that undoes the bound condition", one.Raw("SELECT * FROM fixture_events WHERE deployment_id = ? OR 1 = 1", 1).Scan(&evs).Error)
	refused(t, "an OR after the bound condition and another", one.Raw("SELECT * FROM fixture_events WHERE deployment_id = ? AND kind = 'a' OR 1 = 1", 1).Scan(&evs).Error)
	refused(t, "a negated key", one.Raw("SELECT * FROM fixture_events WHERE deployment_id <> ?", 1).Scan(&evs).Error)
	refused(t, "a NOT before the bound condition", one.Raw("SELECT * FROM fixture_events WHERE NOT deployment_id = ?", 1).Scan(&evs).Error)
	refused(t, "the bound condition inside parentheses with an OR", one.Raw("SELECT * FROM fixture_events WHERE (deployment_id = ? OR kind = 'a')", 1).Scan(&evs).Error)
	refused(t, "another comparison on the key", one.Raw("SELECT * FROM fixture_events WHERE deployment_id > ?", 1).Scan(&evs).Error)
	refused(t, "no WHERE", one.Raw("SELECT * FROM fixture_events ORDER BY id", 1).Scan(&evs).Error)
	refused(t, "the condition only in another query level", one.Raw("SELECT * FROM fixture_events WHERE id IN (SELECT id FROM nodes WHERE deployment_id = ?)", 1).Scan(&evs).Error)
	refused(t, "a second read of the child without the condition", one.
		Raw("SELECT * FROM fixture_events WHERE deployment_id = ? UNION SELECT * FROM fixture_events WHERE id > ?", 1, 0).Scan(&evs).Error)
	refused(t, "the bound condition as the end of a BETWEEN", one.
		Raw("SELECT * FROM fixture_events WHERE id BETWEEN 0 AND deployment_id = ?", 1).Scan(&evs).Error)
	refused(t, "the bound condition inside a CASE", one.
		Raw("SELECT * FROM fixture_events WHERE CASE WHEN 1 AND deployment_id = ? AND 1 THEN 1 ELSE 1 END", 1).Scan(&evs).Error)
	refused(t, "a first arm of a UNION without the condition", one.
		Raw("SELECT * FROM fixture_events UNION SELECT * FROM fixture_events WHERE deployment_id = ?", 1).Scan(&evs).Error)
	refused(t, "a first arm of an EXCEPT without the condition", one.
		Raw("SELECT * FROM fixture_events EXCEPT SELECT * FROM fixture_events WHERE deployment_id = ?", 1).Scan(&evs).Error)
	refused(t, "an unscoped arm of a UNION in a subquery", one.Exec("UPDATE fixture_events SET kind = 'u' WHERE id IN "+
		"(SELECT id FROM fixture_events UNION SELECT id FROM fixture_events WHERE deployment_id = ?) AND deployment_id = ?", 1, 1).Error)
	refused(t, "a second statement", one.Exec("DELETE FROM fixture_events; SELECT 1 FROM fixture_events WHERE deployment_id = ?", 1).Error)
	refused(t, "a self-join scoped on one side", one.
		Raw("SELECT f.* FROM fixture_events JOIN fixture_events f ON f.id > 0 WHERE deployment_id = ?", 1).Scan(&evs).Error)
	refused(t, "a binding on an alias", markParentIDs(h, "fixture_events", "e.deployment_id = ?", 1).
		Raw("SELECT f.* FROM fixture_events e JOIN fixture_events f ON f.id > 0 WHERE e.deployment_id = ?", 1).Scan(&evs).Error)
	refused(t, "numbered parameters that move the bound argument", one.
		Raw("SELECT * FROM fixture_events WHERE ?2 IS NOT NULL AND deployment_id = ? AND ?1 IS NOT NULL", 0, 1, 2).Scan(&evs).Error)
	refused(t, "a named parameter", one.Raw("SELECT * FROM fixture_events WHERE deployment_id = ? AND id > $x", 1).Scan(&evs).Error)
	refused(t, "a numbered parameter written with $", one.
		Raw("SELECT * FROM fixture_events WHERE $1 = $1 AND deployment_id = ?", 1, 2).Scan(&evs).Error)
	refused(t, "a WHERE that is only a quoted name", one.
		Raw(`SELECT fixture_events.* FROM fixture_events LEFT JOIN tenants AS "where" ON 1 AND deployment_id = ?`, 1).Scan(&evs).Error)
	refused(t, "a WHERE that is only a bracketed name", one.
		Raw(`SELECT fixture_events.* FROM fixture_events LEFT JOIN tenants AS [where] ON 1 AND deployment_id = ?`, 1).Scan(&evs).Error)
	refused(t, "a clause end that is only a quoted name", one.
		Raw(`SELECT * FROM fixture_events WHERE deployment_id = ? AND kind <> "limit" OR 1 = 1`, 1).Scan(&evs).Error)
	refused(t, "an arm end that is only a quoted name", one.
		Raw("SELECT * FROM fixture_events WHERE deployment_id = ? AND kind <> `union` OR 1 = 1", 1).Scan(&evs).Error)
	refused(t, "an apostrophe in a quoted name that hides an OR", one.
		Raw(`SELECT * FROM fixture_events WHERE deployment_id = ? AND "a'" = 1 OR 1 = 1 OR 'x' = "'"`, 1).Scan(&evs).Error)
	refused(t, "an apostrophe in a bracketed name that hides an OR", one.
		Raw(`SELECT * FROM fixture_events WHERE deployment_id = ? AND kind <> [a'] OR 1 = 1 OR kind = ']'`, 1).Scan(&evs).Error)
	refused(t, "an argument the handle did not bind", one.Raw(q, 2).Scan(&evs).Error)
	refused(t, "an IN list with an id the handle did not bind", markParentIDs(h, "fixture_events", "deployment_id IN ?", 1, 3).
		Raw("SELECT * FROM fixture_events WHERE deployment_id IN ?", []uint{1, 2}).Scan(&evs).Error)
	refused(t, "a text argument at the bound condition", one.Raw(q, "1").Scan(&evs).Error)
	refused(t, "a binding of another tenant's deployment", markParentIDs(h, "fixture_events", "deployment_id = ?", 2).Raw(q, 2).Scan(&evs).Error)
	refused(t, "a binding of no ids", markParentIDs(h, "fixture_events", "deployment_id = ?").Raw(q, 1).Scan(&evs).Error)
	refused(t, "a binding on a column that is not a key", markParentIDs(h, "fixture_events", "kind = ?", 1).Raw("SELECT * FROM fixture_events WHERE kind = ?", 1).Scan(&evs).Error)
	refused(t, "a binding that is not = or IN", markParentIDs(h, "fixture_events", "deployment_id <> ?", 1).Raw("SELECT * FROM fixture_events WHERE deployment_id <> ?", 1).Scan(&evs).Error)
	refused(t, "a binding for another child", markParentIDs(h, "fixture_grants", "deployment_id = ?", 1).Raw(q, 1).Scan(&evs).Error)
	refused(t, "no binding", h.Raw(q, 1).Scan(&evs).Error)
	refused(t, "a raw delete without a binding", h.Exec("DELETE FROM fixture_events WHERE deployment_id = ?", 1).Error)

	// Places a binding cannot scope.
	refused(t, "the child after a comma", one.Raw("SELECT fixture_events.* FROM nodes, fixture_events WHERE deployment_id = ?", 1).Scan(&evs).Error)
	refused(t, "the child named by its schema", one.Raw("SELECT * FROM main.fixture_events WHERE deployment_id = ?", 1).Scan(&evs).Error)
	refused(t, "a comment that hides an OR from the scan", one.Raw("SELECT * FROM fixture_events WHERE deployment_id = ? AND id > 0 -- '\nOR 1 = 1", 1).Scan(&evs).Error)
	refused(t, "a raw insert", one.Exec("INSERT INTO fixture_events (deployment_id, kind) VALUES (?, 'i')", 1).Error)
	refused(t, "raw SQL outside a handle", markParentIDs(probeTenantGuard(st.db), "fixture_events", "deployment_id = ?", 1).Raw(q, 1).Scan(&evs).Error)
	refused(t, "raw SQL on a child and users", one.Raw("SELECT fixture_events.* FROM fixture_events, users WHERE deployment_id = ?", 1).Scan(&evs).Error)
	refused(t, "raw SQL on two children with one bound", one.
		Raw("SELECT fixture_events.* FROM fixture_events JOIN fixture_grants USING (deployment_id) WHERE deployment_id = ?", 1).Scan(&evs).Error)

	var kinds []string
	if err := st.DB().Model(&fixtureEvent{}).Order("deployment_id").Pluck("kind", &kinds).Error; err != nil || strings.Join(kinds, ",") != "r,a,a" {
		t.Fatalf("events after the raw writes = %v (%v), want r,a,a: deployment 1's renamed, 3's deleted, the second tenant's untouched", kinds, err)
	}
}

// The mapping is checked when the check starts: a child is not tenant-owned
// itself and names tenant-owned parents through distinct keys. The real
// mapping passes; it holds no tables until they move onto the handles
// (ADR 0099, implementation step 3).
func TestTenantChildTablesAreCheckedWhenTheCheckStarts(t *testing.T) {
	if _, err := newGuardTables(tenantOwnedTables, tenantChildTables); err != nil {
		t.Fatalf("the store's mapping: %v", err)
	}
	owned := []string{"users", "fixture_deployments"}
	key := func(column string, parents ...string) tenantParentKey {
		return tenantParentKey{column: column, parents: parents}
	}
	for what, children := range map[string][]tenantChildTable{
		"a child that is tenant-owned":   {{table: "fixture_deployments", keys: []tenantParentKey{key("deployment_id", "users")}}},
		"a child without a name":         {{keys: []tenantParentKey{key("deployment_id", "fixture_deployments")}}},
		"a child with no key":            {{table: "fixture_events"}},
		"a key with no parent":           {{table: "fixture_events", keys: []tenantParentKey{key("deployment_id")}}},
		"a key with no column":           {{table: "fixture_events", keys: []tenantParentKey{key("", "fixture_deployments")}}},
		"a parent that is not owned":     {{table: "fixture_events", keys: []tenantParentKey{key("deployment_id", "nodes")}}},
		"a parent that is another child": {{table: "fixture_events", keys: []tenantParentKey{key("deployment_id", "fixture_deployments")}}, {table: "fixture_points", keys: []tenantParentKey{key("event_id", "fixture_events")}}},
		"a parent named twice":           {{table: "fixture_events", keys: []tenantParentKey{key("deployment_id", "fixture_deployments", "fixture_deployments")}}},
		"a key named twice":              {{table: "fixture_events", keys: []tenantParentKey{key("deployment_id", "fixture_deployments"), key("deployment_id", "users")}}},
		"a child mapped twice":           {{table: "fixture_events", keys: []tenantParentKey{key("deployment_id", "fixture_deployments")}}, {table: "fixture_events", keys: []tenantParentKey{key("user_id", "users")}}},
	} {
		if _, err := newGuardTables(owned, children); err == nil {
			t.Errorf("%s was accepted", what)
		}
	}
	if _, err := newGuardTables(owned, []tenantChildTable{{table: "fixture_events", keys: []tenantParentKey{key("deployment_id", "fixture_deployments"), key("user_id", "users")}}}); err != nil {
		t.Errorf("a child of two parents: %v", err)
	}
}

// An upsert that turns a conflict into an update could overwrite a row of
// another tenant: the conflicting row is not the inserted one, and nothing
// above reads it. From a tenant handle such an upsert is accepted only when
// its conflict target pins the tenant: tenant_id on a tenant-owned table,
// every key column on a child. DO NOTHING changes no row and stays allowed.
func TestTenantGuardRefusesUpsertsThatCouldOverwriteAnotherTenant(t *testing.T) {
	st, first, second := openChildFixture(t)
	h := probeTenantGuard(first.db())
	carol, _, err := second.CreateExternalUser("carol", "acme", "corp:9")
	if err != nil {
		t.Fatal(err)
	}
	var theirs fixtureEvent
	if err := st.DB().Where("deployment_id = ?", 2).First(&theirs).Error; err != nil {
		t.Fatal(err)
	}
	byID := []clause.Column{{Name: "id"}}

	// A tenant-owned table: a conflict on the primary key alone lands on
	// whichever tenant's row holds that id.
	refused(t, "a user upsert on id with UpdateAll", h.Clauses(clause.OnConflict{Columns: byID, UpdateAll: true}).
		Create(&User{ID: carol.ID, TenantID: DefaultTenantID, Username: "taken", Role: "user"}).Error)
	refused(t, "a user upsert on id with DoUpdates", h.Clauses(clause.OnConflict{Columns: byID, DoUpdates: clause.AssignmentColumns([]string{"username"})}).
		Create(&User{ID: carol.ID, TenantID: DefaultTenantID, Username: "taken", Role: "user"}).Error)
	refused(t, "a user upsert with UpdateAll and no target", h.Clauses(clause.OnConflict{UpdateAll: true}).
		Create(&User{ID: carol.ID, TenantID: DefaultTenantID, Username: "taken", Role: "user"}).Error)
	refused(t, "a user upsert on a named constraint", h.Clauses(clause.OnConflict{OnConstraint: "idx_users_tenant_username", UpdateAll: true}).
		Create(&User{TenantID: DefaultTenantID, Username: "admin", Role: "user"}).Error)
	passed(t, "a user upsert on (tenant_id, username)", h.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "tenant_id"}, {Name: "username"}}, DoUpdates: clause.AssignmentColumns([]string{"role"}),
	}).Create(&User{TenantID: DefaultTenantID, Username: "admin", Role: "admin"}).Error)
	passed(t, "a user insert that does nothing on conflict", h.Clauses(clause.OnConflict{Columns: byID, DoNothing: true}).
		Create(&User{ID: carol.ID, TenantID: DefaultTenantID, Username: "ignored", Role: "user"}).Error)

	// A child: a conflict on its own id lands on another tenant's event.
	refused(t, "an event upsert on id", h.Clauses(clause.OnConflict{Columns: byID, UpdateAll: true}).
		Create(&fixtureEvent{ID: theirs.ID, DeploymentID: 1, Kind: "x"}).Error)
	passed(t, "an event insert that does nothing on conflict", h.Clauses(clause.OnConflict{Columns: byID, DoNothing: true}).
		Create(&fixtureEvent{ID: theirs.ID, DeploymentID: 1, Kind: "x"}).Error)
	// A grant's primary key is both its keys, so its default target pins
	// both parents.
	passed(t, "a grant upsert on its primary key", h.Clauses(clause.OnConflict{UpdateAll: true}).
		Create(&fixtureGrant{KeyID: 1, DeploymentID: 1}).Error)
	refused(t, "a grant upsert on one key", h.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "key_id"}}, DoUpdates: clause.AssignmentColumns([]string{"deployment_id"})}).
		Create(&fixtureGrant{KeyID: 1, DeploymentID: 1}).Error)

	var after User
	if err := st.DB().First(&after, carol.ID).Error; err != nil || after.TenantID != 2 || after.Username != "carol" {
		t.Fatalf("carol after the upserts = %+v (%v), want her row unchanged", after, err)
	}
	if err := st.DB().First(&theirs, theirs.ID).Error; err != nil || theirs.DeploymentID != 2 || theirs.Kind != "a" {
		t.Fatalf("the second tenant's event after the upserts = %+v (%v), want it unchanged", theirs, err)
	}
}

// A guarded table reached anywhere in a statement, not only in its WHERE
// and one subquery deep, is refused: in a subquery nested in a subquery, in
// the selected columns, the FROM clause, GROUP BY and HAVING, and ORDER BY,
// on statements of other tables, of tenant-owned tables and of children.
// Each would read rows the statement's own scope does not cover.
func TestTenantGuardRefusesGuardedTablesAnywhereInAStatement(t *testing.T) {
	_, first, _ := openChildFixture(t)
	h := probeTenantGuard(first.db())
	users := func() *gorm.DB { return h.Model(&User{}).Select("id") }
	events := func() *gorm.DB { return h.Model(&fixtureEvent{}).Select("deployment_id") }
	nodes := func(inner *gorm.DB) *gorm.DB { return h.Model(&Node{}).Select("id").Where("id IN (?)", inner) }
	var n int64

	for _, inner := range []struct {
		name string
		db   func() *gorm.DB
	}{{"users", users}, {"a child", events}} {
		// Nested subqueries, two and three levels down.
		refused(t, "a subquery on "+inner.name+" two levels down", h.Model(&Node{}).Where("id IN (?)", nodes(inner.db())).Count(&n).Error)
		refused(t, "a subquery on "+inner.name+" three levels down", h.Model(&Node{}).Where("id IN (?)", nodes(nodes(inner.db()))).Count(&n).Error)
		refused(t, "a subquery on "+inner.name+" in a subquery's join", h.Model(&Node{}).Where("id IN (?)",
			h.Model(&Node{}).Select("nodes.id").Joins("JOIN (?) AS x ON x.id = nodes.id", inner.db())).Count(&n).Error)
		refused(t, "a subquery on "+inner.name+" in a subquery's table expression", h.Model(&Node{}).Where("id IN (?)",
			h.Table("(?) AS x", nodes(inner.db())).Select("id")).Count(&n).Error)
		refused(t, "a subquery on "+inner.name+" in a join's subquery", h.Model(&Node{}).
			Joins("JOIN (?) AS x ON x.id = nodes.id", nodes(inner.db())).Count(&n).Error)
		refused(t, "a subquery on "+inner.name+" under a parent subquery", h.Where("deployment_id IN (?)",
			h.Model(&fixtureDeployment{}).Select("id").Where("tenant_id = ?", DefaultTenantID).Where("id IN (?)", nodes(inner.db()))).Find(&[]fixtureEvent{}).Error)
		refused(t, "a subquery on "+inner.name+" in a selected column", h.Model(&Node{}).Select("id, (?) AS x", inner.db()).Find(&[]Node{}).Error)
		refused(t, "a subquery on "+inner.name+" in ORDER BY", h.Model(&Node{}).Order(clause.OrderBy{Expression: clause.Expr{SQL: "(?)", Vars: []any{inner.db()}}}).Find(&[]Node{}).Error)
		refused(t, "a subquery on "+inner.name+" in HAVING", h.Model(&Node{}).Group("id").Having("count(*) > (?)", inner.db()).Find(&[]Node{}).Error)
	}

	// Table names in text in the other clauses.
	for what, q := range map[string]*gorm.DB{
		"a selected column naming users":   h.Model(&Node{}).Select("id, (SELECT count(*) FROM users) AS n"),
		"a selected column naming a child": h.Model(&Node{}).Select("id, (SELECT count(*) FROM fixture_events) AS n"),
		"ORDER BY naming users":            h.Model(&Node{}).Order("(SELECT max(id) FROM users)"),
		"GROUP BY naming a child":          h.Model(&Node{}).Group("(SELECT max(id) FROM fixture_events)"),
		"HAVING naming users":              h.Model(&Node{}).Group("id").Having("count(*) > (SELECT count(*) FROM users)"),
		"a FROM clause naming users":       h.Model(&Node{}).Clauses(clause.From{Tables: []clause.Table{{Name: "nodes"}, {Name: "users"}}}),
		"a FROM clause joining a child": h.Model(&Node{}).Clauses(clause.From{Tables: []clause.Table{{Name: "nodes"}},
			Joins: []clause.Join{{Table: clause.Table{Name: "fixture_events"}}}}),
		"a scoped users read selecting from users":         first.users(h).Select("id, (SELECT count(*) FROM users) AS n"),
		"a scoped users read ordered by another tenant's":  first.users(h).Order("(SELECT max(id) FROM users)"),
		"a child read selecting from users":                h.Model(&fixtureEvent{}).Where("deployment_id = ?", 1).Select("id, (SELECT count(*) FROM users) AS n"),
		"a child read ordered by another child":            h.Model(&fixtureEvent{}).Where("deployment_id = ?", 1).Order("(SELECT max(key_id) FROM fixture_grants)"),
		"a child read grouped by a parent it did not join": h.Model(&fixtureEvent{}).Where("deployment_id = ?", 1).Group("(SELECT max(id) FROM fixture_deployments)"),
	} {
		refused(t, what, q.Find(&[]map[string]any{}).Error)
	}

	// Columns of the statement's own table, or of a joined parent, are
	// not another table.
	passed(t, "a users read ordered by its own column", first.users(h).Order("users.id").Find(&[]User{}).Error)
	passed(t, "a child read selecting its own and its joined parent's columns", h.Model(&fixtureEvent{}).
		Joins("JOIN fixture_deployments ON fixture_deployments.id = fixture_events.deployment_id").
		Where("fixture_deployments.tenant_id = ?", DefaultTenantID).
		Select("fixture_events.id, fixture_deployments.state").Order("fixture_deployments.state").Find(&[]map[string]any{}).Error)
	passed(t, "a node read with subqueries on nodes", h.Model(&Node{}).Where("id IN (?)", nodes(h.Model(&Node{}).Select("id"))).Order("id").Count(&n).Error)
}
