//go:build tenantguard

package store

import (
	"fmt"
	"slices"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The tenant check's walk through a statement (ADR 0094 decision 5): every
// part of it, and every subquery among their arguments however deep, is
// looked through for a tenant-owned or child table that the statement's own
// scope would not cover.

// reachesTenantTable names a join, a subquery or any other part of the
// statement that reaches a tenant-owned table or a tenant child table: none
// of them can be scoped by the outer statement's predicate.
func reachesTenantTable(st *gorm.Statement) string {
	g := guarded()
	r := reacher{g: g, own: []string{st.Table}}
	for _, j := range st.Joins {
		if isTenantTable(st.Table) || g.anyName.MatchString(j.Name) {
			return "a join on " + st.Table + " reaching a tenant-owned table"
		}
		// Joins("User") names an association, not a table, and
		// Joins("Note.User") a chain of them, each joined in turn.
		for s, names := st.Schema, strings.Split(j.Name, "."); s != nil && len(names) > 0; names = names[1:] {
			rel, ok := s.Relationships.Relations[names[0]]
			if !ok || rel.FieldSchema == nil {
				break
			}
			if g.guards(rel.FieldSchema.Table) {
				return "a join of the association " + j.Name + " on " + rel.FieldSchema.Table
			}
			s = rel.FieldSchema
		}
		if reason := r.vars(j.Conds); reason != "" {
			return "a join with " + reason
		}
		if j.On != nil {
			if reason := r.exprs(j.On.Exprs); reason != "" {
				return "a join with " + reason
			}
		}
	}
	if reason := r.clauses(st); reason != "" {
		return reason
	}
	return r.exprs(whereExprs(st))
}

func whereExprs(st *gorm.Statement) []clause.Expression {
	if c, ok := st.Clauses["WHERE"]; ok {
		if w, ok := c.Expression.(clause.Where); ok {
			return w.Exprs
		}
	}
	return nil
}

func varsReachTenantTable(vars []any) string {
	return reacher{g: guarded()}.vars(vars)
}

// reacher looks through the parts of a statement for a guarded table: one
// named in SQL text, other than as a qualified column of a table in own (the
// statement's own table, and the parents a child statement joined with
// their tenant), or one a subquery reads, however deep it is nested.
type reacher struct {
	g   *guardTables
	own []string
}

func (r reacher) text(sql string) bool { return r.g.mentions(sql, r.own) }

// exprs names a condition that reaches a guarded table.
func (r reacher) exprs(exprs []clause.Expression) string {
	for _, e := range exprs {
		if reason := r.expr(e); reason != "" {
			return reason
		}
	}
	return ""
}

func (r reacher) expr(e clause.Expression) string {
	if sql, vars, named, ok := exprText(e); ok {
		if r.text(sql) {
			return "an expression naming a tenant-owned table: " + sql
		}
		return r.args(vars, named)
	}
	switch e := e.(type) {
	case clause.AndConditions:
		return r.exprs(e.Exprs)
	case clause.OrConditions:
		return r.exprs(e.Exprs)
	case clause.NotConditions:
		return r.exprs(e.Exprs)
	}
	if column, values, ok := comparison(e); ok {
		if r.columnAny(column) {
			return fmt.Sprintf("a comparison on a column of a tenant-owned table: %v", column)
		}
		return r.vars(values)
	}
	return fmt.Sprintf("an expression the check cannot read: %T", e)
}

// vars names an argument among vars that reaches a guarded table (args).
func (r reacher) vars(vars []any) string { return r.args(vars, false) }

// args names an argument GORM writes (writtenArgs) that reaches a guarded
// table: an expression whose SQL names one, a name of one, or a subquery
// that reads one, or any part of which does, all the way down; or one the
// check cannot read. A subquery is read as given, before its Scopes run;
// when GORM builds it into the statement it runs it through the query
// callbacks with the outer statement's marks, so the check reads it again,
// scopes applied, and refuses it there (in probe mode that refusal stays
// on the subquery and the outer statement does not see it).
func (r reacher) args(vars []any, named bool) string {
	for _, v := range writtenArgs(vars, named) {
		switch x := v.(type) {
		case unreadable, gorm.Valuer, clause.Interface:
			return fmt.Sprintf("an argument that writes SQL the check does not read: %T", v)
		case clause.Column:
			if r.column(x) {
				return "an argument naming a column of a tenant-owned table: " + x.Table + "." + x.Name
			}
			continue
		case clause.Table:
			if r.g.namesGuarded(x.Name) {
				return "an argument naming the table " + x.Name
			}
			continue
		case clause.Expression:
			// An expression argument is written into the SQL as it is.
			if reason := r.expr(x); reason != "" {
				return reason
			}
			continue
		}
		sub, ok := v.(*gorm.DB)
		if !ok || sub == nil || sub.Statement == nil {
			continue
		}
		st := sub.Statement
		if st.SQL.Len() > 0 {
			if r.g.anyName.MatchString(st.SQL.String()) {
				return "a raw subquery on a tenant-owned table: " + st.SQL.String()
			}
			continue
		}
		table := subqueryTable(sub)
		if r.g.namesGuarded(table) {
			return "a subquery on " + table
		}
		if _, reason := statementTable(st); reason != "" {
			return "a subquery with " + reason
		}
		if reason := reachesTenantTable(st); reason != "" {
			return "a subquery with " + reason
		}
	}
	return ""
}

// clauses names a part of st other than its table, joins and WHERE that
// reaches a guarded table: the selected columns, a FROM clause, GROUP BY
// and HAVING, ORDER BY and RETURNING; or a clause the check does not know.
func (r reacher) clauses(st *gorm.Statement) string {
	for _, col := range st.Selects {
		if r.text(col) {
			return "a selected column naming a tenant-owned table: " + col
		}
	}
	for name, c := range st.Clauses {
		var reason string
		switch x := c.Expression.(type) {
		case clause.Select:
			for _, col := range x.Columns {
				if r.column(col) {
					return "a selected column naming a tenant-owned table: " + col.Name
				}
			}
			if x.Expression != nil {
				reason = r.expr(x.Expression)
			}
		case clause.From:
			for _, t := range x.Tables {
				if r.g.namesGuarded(t.Name) || (t.Raw && r.text(t.Name)) {
					return "a FROM clause naming " + t.Name
				}
			}
			for _, j := range x.Joins {
				if r.g.namesGuarded(j.Table.Name) || (j.Table.Raw && r.text(j.Table.Name)) {
					return "a FROM clause joining " + j.Table.Name
				}
				if reason = r.exprs(j.ON.Exprs); reason == "" && j.Expression != nil {
					reason = r.expr(j.Expression)
				}
				if reason != "" {
					break
				}
			}
		case clause.GroupBy:
			for _, col := range x.Columns {
				if r.column(col) {
					return "GROUP BY naming a tenant-owned table: " + col.Name
				}
			}
			reason = r.exprs(x.Having)
		case clause.OrderBy:
			for _, col := range x.Columns {
				if r.column(col.Column) {
					return "ORDER BY naming a tenant-owned table: " + col.Column.Name
				}
			}
			if x.Expression != nil {
				reason = r.expr(x.Expression)
			}
		case clause.Returning:
			for _, col := range x.Columns {
				if r.column(col) {
					return "RETURNING naming a tenant-owned table: " + col.Name
				}
			}
		case nil, clause.Where, clause.Limit, clause.Insert, clause.Update, clause.Delete,
			clause.Values, clause.Set, clause.OnConflict:
			// The WHERE, and what a write writes (tenant_guard_writes.go),
			// are read elsewhere; a LIMIT holds numbers.
		default:
			// Select with arguments keeps its expression as the SELECT
			// clause's own; any other clause (a lock, one of the caller's
			// making) is SQL the check does not read.
			if name != "SELECT" {
				return fmt.Sprintf("a %s clause the check cannot read: %T", name, c.Expression)
			}
			reason = r.expr(c.Expression)
		}
		if reason != "" {
			return name + " " + reason
		}
	}
	return ""
}

// column reports whether a column names a guarded table: by its table, or,
// when it is raw SQL, in its text.
func (r reacher) column(col clause.Column) bool {
	if col.Table != "" && col.Table != clause.CurrentTable && r.g.namesGuarded(col.Table) &&
		!slices.ContainsFunc(r.own, func(t string) bool { return strings.EqualFold(t, col.Table) }) {
		return true
	}
	return col.Raw && r.text(col.Name)
}

// columnAny is column for the column of a comparison, which GORM takes as
// a clause.Column, a list of them, or a name.
func (r reacher) columnAny(column any) bool {
	switch c := column.(type) {
	case clause.Column:
		return r.column(c)
	case []clause.Column:
		return slices.ContainsFunc(c, r.column)
	case string:
		table, _, qualified := strings.Cut(c, ".")
		return qualified && r.column(clause.Column{Table: table})
	}
	return false
}

// subqueryTable is the table a subquery reads, parsing its model when GORM
// has not yet.
func subqueryTable(sub *gorm.DB) string {
	table := sub.Statement.Table
	if table == "" && sub.Statement.Model != nil {
		if err := sub.Statement.Parse(sub.Statement.Model); err == nil {
			table = sub.Statement.Table
		}
	}
	return table
}
