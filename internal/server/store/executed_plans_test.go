package store

import (
	"strings"
	"testing"

	"gorm.io/gorm"
)

// executedPlan is one read a store call ran, with SQLite's plan for it.
type executedPlan struct {
	SQL  string
	Plan []string
	// Rows is how many rows the statement returned (gorm's RowsAffected of
	// the read).
	Rows int64
}

// uses reports whether the plan reads over index.
func (p executedPlan) uses(index string) bool {
	for _, row := range p.Plan {
		if strings.Contains(row, index) {
			return true
		}
	}
	return false
}

// scans reports whether the plan walks the whole of table.
func (p executedPlan) scans(table string) bool {
	for _, row := range p.Plan {
		if row == "SCAN "+table || strings.HasPrefix(row, "SCAN "+table+" ") {
			return true
		}
	}
	return false
}

// executedPlans runs call and explains every read it ran on db with the
// statement's own text and arguments, so a test of a query plan checks the
// statement the code issues rather than a copy of it.
func executedPlans(t *testing.T, db *gorm.DB, call func()) []executedPlan {
	t.Helper()
	type statement struct {
		sql  string
		vars []any
		rows int64
	}
	var ran []statement
	record := func(tx *gorm.DB) {
		if tx.Error == nil && tx.Statement.SQL.Len() > 0 {
			ran = append(ran, statement{tx.Statement.SQL.String(), append([]any(nil), tx.Statement.Vars...), tx.RowsAffected})
		}
	}
	const hook = "test:executed_plans"
	cb := db.Callback()
	if err := cb.Query().After("gorm:query").Register(hook, record); err != nil {
		t.Fatal(err)
	}
	if err := cb.Row().After("gorm:row").Register(hook, record); err != nil {
		_ = cb.Query().Remove(hook)
		t.Fatal(err)
	}
	func() {
		defer func() { _ = cb.Query().Remove(hook); _ = cb.Row().Remove(hook) }()
		call()
	}()
	out := make([]executedPlan, 0, len(ran))
	for _, s := range ran {
		var rows []struct{ Detail string }
		if err := db.Raw("EXPLAIN QUERY PLAN "+s.sql, s.vars...).Scan(&rows).Error; err != nil {
			t.Fatalf("explain %s: %v", s.sql, err)
		}
		p := executedPlan{SQL: s.sql, Rows: s.rows}
		for _, row := range rows {
			p.Plan = append(p.Plan, row.Detail)
		}
		out = append(out, p)
	}
	return out
}
