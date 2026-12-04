//go:build tenantguard

package store

import (
	"database/sql"
	"fmt"
	"testing"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Run with the tag that compiles the check in, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestTenantGuardReadsWhatAConditionWrites' ./internal/server/store/

// A condition beside the tenant or parent predicate counts as ANDed with it
// only when what GORM writes for it stays inside the AND: an expression or
// a raw subquery given as an argument is written in place of its
// placeholder with no parentheses, and a condition's text is written as it
// is, so either could also comment out the conditions after it. Each refused form below returns the rows of every tenant (or reads a
// tenant table through an argument) if the rule that refuses it is removed.
func TestTenantGuardReadsWhatAConditionWrites(t *testing.T) {
	_, first, second := openChildFixture(t)
	if _, _, err := second.CreateExternalUser("carol", "acme", "corp:9"); err != nil {
		t.Fatal(err)
	}
	h := probeTenantGuard(first.db())
	events := func() *gorm.DB { return h.Model(&fixtureEvent{}).Where("deployment_id = ?", 1) }
	users := func() *gorm.DB { return first.users(h) }
	nodes := func() *gorm.DB { return h.Model(&Node{}).Select("id") }

	for what, q := range map[string]*gorm.DB{
		"a child read with an OR in an expression argument":        h.Model(&fixtureEvent{}).Where("deployment_id = ? AND ?", 1, gorm.Expr("1 = 1 OR 1 = 1")),
		"a child read with an OR in a second condition's argument": events().Where("kind = ?", gorm.Expr("kind OR 1 = 1")),
		"a child read with an OR in a raw subquery argument":       events().Where("?", h.Raw("1 = 1 OR 1 = 1")),
		"a child read with an OR in an argument's argument":        events().Where("kind = ?", gorm.Expr("kind AND ?", gorm.Expr("1 = 1 OR 1 = 1"))),
		"a child read with a condition that closes the wrapping":   events().Where("1 = 1) OR (1 = 1"),
		"a child read with an argument that closes the wrapping":   events().Where("kind = ? AND id > 0", gorm.Expr("kind) OR (1 = 1")),
		"a child read with a literal left open":                    events().Where("kind = 'a").Where("' OR 1 = 1 OR kind = ''"),
		"a child read with an argument that comments out the rest": h.Model(&fixtureEvent{}).Where("kind = ?", gorm.Expr("kind --")).Where("deployment_id = ?", 1),
		"a child read with a condition that comments out the rest": h.Model(&fixtureEvent{}).Where("kind = kind /*").Where("deployment_id = ?", 1),
		"a users read with an argument that comments out the rest": h.Model(&User{}).Where("username = ?", gorm.Expr("username --")).Where("tenant_id = ?", DefaultTenantID),
		"a child read with a negated bare OR":                      events().Not("1 = 2\nOR 1 = 1"),
		"a child read with a subquery that closes the wrapping": events().Where("id IN (?)",
			nodes().Where("1 = 1) OR (1 = 1")),
		"a child read with an argument naming users": events().Where("kind <> ?", gorm.Expr("(SELECT username FROM users LIMIT 1)")),
		"a child read with a comparison on a users subquery": events().Where(clause.Gt{Column: clause.Column{Name: "id"},
			Value: h.Model(&User{}).Select("max(id)")}),
		"a users read with an OR in an argument":                 users().Where("username = ?", gorm.Expr("username OR 1 = 1")),
		"a users read with a condition that closes the wrapping": users().Where("1 = 1) OR (1 = 1"),
		"a users read with a negated bare OR":                    users().Not("1 = 2\nOR 1 = 1"),
		"a users read with an OR in a group of one": users().Clauses(clause.Where{Exprs: []clause.Expression{
			clause.AndConditions{Exprs: []clause.Expression{clause.Expr{SQL: "1 = 2\nOR 1 = 1"}}}}}),
		"a users read with an OR in a slice element":           users().Where("username IN ?", []any{gorm.Expr("username) OR (1 = 1")}),
		"a child read with an OR in a slice element":           events().Where("kind IN ?", []any{"a", gorm.Expr("kind OR 1 = 1")}),
		"a users read with a raw column argument":              users().Where("id > ?", clause.Column{Name: "0 OR 1 = 1", Raw: true}),
		"a child read with a quoted column argument":           events().Where("id > ?", clause.Column{Name: "id` OR 1 = 1 OR `id"}),
		"a users read with a raw column in a map":              users().Where(map[string]any{"username": clause.Column{Name: "username OR 1 = 1", Raw: true}}),
		"a users read with a raw compared column":              users().Where(clause.Eq{Column: clause.Column{Name: "1 = 1 OR 1", Raw: true}, Value: 1}),
		"a users read with a map key that is not a name":       users().Where(map[string]any{"username` OR 1 = 1 OR `username": "x"}),
		"a users read with a table argument":                   users().Where("id IN (SELECT id FROM ?)", clause.Table{Name: "users"}),
		"a node read with a table argument naming users":       nodes().Where("id IN (SELECT tenant_id FROM ? WHERE username = 'carol')", clause.Table{Name: "users"}),
		"a node read with a FROM clause argument":              nodes().Where("id IN (SELECT tenant_id ?)", clause.From{Tables: []clause.Table{{Name: "users"}}}),
		"a node read with a FROM clause in another case":       nodes().Clauses(clause.From{Tables: []clause.Table{{Name: "nodes"}, {Name: "USERS"}}}),
		"a child read with an OR in a named argument's map":    events().Where("kind = @k", map[string]any{"k": gorm.Expr("kind OR 1 = 1")}),
		"a child read with an OR in a sql.Named argument":      events().Where("kind = @k", sql.Named("k", gorm.Expr("kind OR 1 = 1"))),
		"a child read with an OR in a named argument's struct": events().Where("kind = @K", struct{ K clause.Expr }{gorm.Expr("kind OR 1 = 1")}),
		"a node read with a slice of subqueries on users":      nodes().Where("id IN ?", []any{h.Model(&User{}).Select("id")}),
		"a node read with an expression the check cannot read": nodes().Where("id > ?", clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "1"}}}),
	} {
		refused(t, what, q.Find(&[]map[string]any{}).Error)
	}

	// What stays inside the AND passes, and reads only the handle's rows.
	for what, q := range map[string]*gorm.DB{
		"a child read with an expression argument":                 events().Where("kind = ?", gorm.Expr("lower(kind)")),
		"a child read with an OR inside an argument's parentheses": events().Where("kind = ? OR kind = ?", "a", gorm.Expr("(CASE WHEN 1 = 1 OR 1 = 2 THEN 'a' END)")),
		"a child read with a subquery holding an OR":               events().Where("id IN (?)", nodes().Where("id > ? OR id < ?", 0, 0)),
		"a child read with an OR literal":                          events().Where("kind <> ?", "x OR 1 = 1").Where("kind <> ') OR ('"),
		"a users read with a grouped OR":                           users().Where(h.Where("username = ?", "admin").Or("username = ?", "carol")),
		"a users read by its primary key":                          users().Where("id > ?", 0).Where(map[string]any{"role": []string{"admin", "user"}}),
		"a child read with a plain column argument":                events().Where("id >= ?", clause.Column{Table: "fixture_events", Name: "id"}),
		"a child read with a slice of ids":                         events().Where("id IN ?", []uint{1, 2, 3}),
		"a child read with a named argument":                       events().Where("kind = @k", sql.Named("k", "a")),
		"a users read with a negated group":                        users().Not(map[string]any{"username": "nobody"}),
	} {
		var rows []map[string]any
		passed(t, what, q.Find(&rows).Error)
		for _, row := range rows {
			if d, ok := row["deployment_id"]; ok && fmt.Sprint(d) != "1" {
				t.Fatalf("%s read %v, want only deployment 1's events", what, rows)
			}
			if tenant, ok := row["tenant_id"]; ok && fmt.Sprint(tenant) != fmt.Sprint(DefaultTenantID) {
				t.Fatalf("%s read %v, want only the first tenant's users", what, rows)
			}
		}
	}
}
