//go:build tenantguard

package store

import (
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Tenant child tables in the dynamic check (ADR 0099 decision 2). A child
// stores no tenant_id: its rows belong to the tenant of the parent rows its
// foreign keys name, so a statement on it is scoped by naming its parents,
// not by a tenant predicate. From a tenant handle, a read, update or delete
// on a child carries, at the top level of its WHERE and not under an OR, one
// of:
//
//   - `<key> = ?` or `<key> IN ?` with ids (also as a struct or map
//     condition): the check reads the named parent rows with a statement of
//     its own and refuses the statement when one is missing or of another
//     tenant, so an id the handle did not read (another tenant's) does not
//     get through;
//   - `<key> IN (?)` with a subquery on a parent table that selects its id
//     and carries `tenant_id = ?` with the handle's tenant;
//   - a join `JOIN <parent> ON <parent>.id = <child>.<key>` together with
//     `<parent>.tenant_id = ?` with the handle's tenant.
//
// An insert from a tenant handle names, on every row, every key's parent,
// and each is the handle's tenant's; an update that sets a key checks the
// new parent the same way. Raw SQL on a child is accepted only from a
// handle method that bound the exact condition it filters the child by and
// the parent ids it may take (markParentIDs, tenant_guard_raw.go).
// The cross-tenant handle reads, updates and deletes child rows as it does
// tenant-owned ones, and never inserts.

func (c tenantChildTable) key(column string) (tenantParentKey, bool) {
	for _, k := range c.keys {
		if k.column == column {
			return k, true
		}
	}
	return tenantParentKey{}, false
}

// forms names the predicates a statement on c may carry, for a refusal.
func (c tenantChildTable) forms() string {
	var out []string
	for _, k := range c.keys {
		out = append(out, "`"+k.column+" = ?`, `"+k.column+" IN ?`, a subquery on or a join to "+strings.Join(k.parents, " or "))
	}
	return strings.Join(out, "; ")
}

func normalizeSQL(sql string) string {
	sql = strings.NewReplacer("`", "", `"`, "").Replace(sql)
	return strings.ToLower(strings.Join(strings.Fields(sql), " "))
}

var keyPredicateSQL = regexp.MustCompile(`^(?:([a-z0-9_]+)\.)?([a-z0-9_]+) (=|in) (\?|\(\?\))$`)

// keyPredicate reads one top-level condition as a predicate on a key of c:
// ok is false when it is none, reason is set when it is one that the check
// refuses (a key compared with something that is not ids or a subquery).
func (c tenantChildTable) keyPredicate(e clause.Expression) (key tenantParentKey, ids []uint64, sub *gorm.DB, ok bool, reason string) {
	column, values := "", []any(nil)
	op := ""
	switch e := e.(type) {
	case clause.Expr:
		m := keyPredicateSQL.FindStringSubmatch(normalizeSQL(e.SQL))
		if m == nil || (m[1] != "" && m[1] != c.table) || len(e.Vars) != 1 || (m[3] == "=" && m[4] != "?") {
			return key, nil, nil, false, ""
		}
		column, op, values = m[2], m[3], e.Vars
	case clause.Eq:
		column, op, values = conditionColumn(c, e.Column), "=", []any{e.Value}
	case clause.IN:
		column, op, values = conditionColumn(c, e.Column), "in", e.Values
	default:
		return key, nil, nil, false, ""
	}
	key, ok = c.key(column)
	if !ok {
		return key, nil, nil, false, ""
	}
	for _, v := range values {
		if s, isSub := v.(*gorm.DB); isSub {
			if op != "in" || len(values) != 1 {
				return key, nil, nil, true, fmt.Sprintf("%s.%s compared with a subquery other than `IN (?)`", c.table, column)
			}
			return key, nil, s, true, ""
		}
		got, isID := idValues(v)
		if !isID {
			return key, nil, nil, true, fmt.Sprintf("%s.%s compared with %T, not with parent ids", c.table, column, v)
		}
		ids = append(ids, got...)
	}
	return key, ids, nil, true, ""
}

// conditionColumn is the column of a struct or map condition on c, or "".
func conditionColumn(c tenantChildTable, col any) string {
	switch col := col.(type) {
	case clause.Column:
		if col.Table == "" || col.Table == clause.CurrentTable || col.Table == c.table {
			return col.Name
		}
	case string:
		table, name, qualified := strings.Cut(normalizeSQL(col), ".")
		if !qualified {
			return table
		}
		if table == c.table {
			return name
		}
	}
	return ""
}

// idValues reads an id or a list of ids; ok is false for anything else.
func idValues(v any) (ids []uint64, ok bool) {
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Pointer && !rv.IsNil() {
		rv = rv.Elem()
	}
	switch rv.Kind() {
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return []uint64{rv.Uint()}, true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if rv.Int() < 0 {
			return nil, false
		}
		return []uint64{uint64(rv.Int())}, true
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.Type().Elem().Kind() == reflect.Uint8 {
			return nil, false // []byte is text, not ids
		}
		for i := 0; i < rv.Len(); i++ {
			got, ok := idValues(rv.Index(i).Interface())
			if !ok {
				return nil, false
			}
			ids = append(ids, got...)
		}
		return ids, true
	}
	return nil, false
}

var parentJoinSQL = regexp.MustCompile(`^(?:inner |left )?join ([a-z0-9_]+) on ([a-z0-9_]+)\.([a-z0-9_]+) = ([a-z0-9_]+)\.([a-z0-9_]+)$`)

// parentJoin reads a join, given by its name, arguments and ON clause, as
// `JOIN <parent> ON <parent>.id = <child>.<key>` (or the equality the other
// way round), the one join a child statement may make; anything else, an
// association join or a join with arguments included, is not one.
func (c tenantChildTable) parentJoin(name string, conds []any, on *clause.Where) (parent string, ok bool) {
	if len(conds) > 0 || on != nil {
		return "", false
	}
	m := parentJoinSQL.FindStringSubmatch(normalizeSQL(name))
	if m == nil {
		return "", false
	}
	parent = m[1]
	left, right := [2]string{m[2], m[3]}, [2]string{m[4], m[5]}
	if left[0] == c.table {
		left, right = right, left
	}
	if left != [2]string{parent, "id"} || right[0] != c.table {
		return "", false
	}
	key, ok := c.key(right[1])
	if !ok || !slices.Contains(key.parents, parent) {
		return "", false
	}
	return parent, true
}

// topLevelConditions is the statement's WHERE as the conditions ANDed at its
// top; ok is false when an OR stands beside them and could let rows of
// other tenants through (as for whereHasTenant).
func topLevelConditions(st *gorm.Statement) (exprs []clause.Expression, ok bool) {
	c, has := st.Clauses["WHERE"]
	if !has {
		return nil, true
	}
	w, isWhere := c.Expression.(clause.Where)
	if !isWhere {
		return nil, false
	}
	if groupHasOr(w.Exprs) {
		return nil, false
	}
	return w.Exprs, true
}

var (
	andWord = regexp.MustCompile(`(?i)\s+and\s+`)
	// ownedAnd finds the SQL words that take an AND of their own: in
	// `x BETWEEN a AND b` and `CASE WHEN a AND b THEN … END` the AND does
	// not join two conditions.
	ownedAnd = regexp.MustCompile(`(?i)\b(between|case|when)\b`)
)

// splitAnds splits the conditions ANDed at the top of a WHERE into their
// parts, so a key predicate among them is read like one given on its own: a
// condition written as `a = ? AND b = ?`, each part with its own arguments,
// when it has no parenthesis, no quote, no OR and no AND that BETWEEN or
// CASE owns; and a group of conditions (a struct or map with several
// fields, a nested Where) when no OR stands in it.
func splitAnds(exprs []clause.Expression) []clause.Expression {
	var out []clause.Expression
	for _, e := range exprs {
		switch x := e.(type) {
		case clause.AndConditions:
			if groupHasOr(x.Exprs) {
				out = append(out, e)
			} else {
				out = append(out, splitAnds(x.Exprs)...)
			}
		case clause.Expr:
			out = append(out, splitExpr(x)...)
		default:
			out = append(out, e)
		}
	}
	return out
}

// groupHasOr reports whether an OR stands among conditions GORM ANDs at
// one level (a WHERE, or a group it writes in one pair of parentheses), or
// could once written (escapes).
func groupHasOr(exprs []clause.Expression) bool {
	for _, e := range exprs {
		if escapes(e, len(exprs)) {
			return true
		}
	}
	return false
}

func splitExpr(x clause.Expr) []clause.Expression {
	// A quote could hold an AND that is not one, with a key predicate
	// inside a literal, and BETWEEN and CASE own the ANDs they take
	// (`id BETWEEN 0 AND deployment_id = ?`); such a condition is read
	// whole.
	if strings.ContainsAny(x.SQL, "()'\"`[") || orWord.MatchString(x.SQL) || ownedAnd.MatchString(x.SQL) || x.WithoutParentheses {
		return []clause.Expression{x}
	}
	parts := andWord.Split(x.SQL, -1)
	if len(parts) < 2 || strings.Count(x.SQL, "?") != len(x.Vars) {
		return []clause.Expression{x}
	}
	var out []clause.Expression
	vars := x.Vars
	for _, p := range parts {
		n := strings.Count(p, "?")
		out = append(out, clause.Expr{SQL: p, Vars: vars[:n:n]})
		vars = vars[n:]
	}
	return out
}

func checkChildStatement(tx *gorm.DB, g *guardTables, child tenantChildTable, update bool) {
	if flagged(tx, tenantGuardAcross) {
		return
	}
	want, ok := handleTenant(tx)
	if !ok {
		if !issuedByATest(tx) {
			refuseStatement(tx, "a statement on "+child.table+" outside a tenant handle")
		}
		return
	}
	reason := childWhere(tx, child, want)
	if reason == "" && update {
		reason = childMove(tx, child, want)
	}
	if reason != "" {
		refuseStatement(tx, reason)
	}
}

// childWhere checks that a statement on child names its parents, and reads
// the ones it names by id.
func childWhere(tx *gorm.DB, child tenantChildTable, want TenantID) string {
	st := tx.Statement
	joined := map[string]bool{}
	for _, j := range st.Joins {
		parent, ok := child.parentJoin(j.Name, j.Conds, j.On)
		if !ok {
			return fmt.Sprintf("a join on %s other than `JOIN <parent> ON <parent>.id = %s.<key>`: %s", child.table, child.table, j.Name)
		}
		joined[parent] = false
	}
	exprs, ok := topLevelConditions(st)
	if !ok {
		return "a statement on " + child.table + " whose WHERE has an OR beside its parent predicate"
	}
	ids := map[string][]uint64{}
	named := false
	var rest []clause.Expression
	for _, e := range splitAnds(exprs) {
		key, keyIDs, sub, isKey, reason := child.keyPredicate(e)
		switch {
		case reason != "":
			return reason
		case isKey && sub != nil:
			if r := parentSubquery(sub, key, want); r != "" {
				return child.table + "." + key.column + " IN a subquery that " + r
			}
			named = true
		case isKey:
			ids[key.column] = append(ids[key.column], keyIDs...)
			named = true
		default:
			if parent, v, ok := parentTenantPredicate(e, joined); ok {
				if !sameTenant(v, want) {
					return fmt.Sprintf("a join onto %s with %s.tenant_id = %v from the handle of tenant %d", parent, parent, v, want)
				}
				joined[parent] = true
				continue
			}
			rest = append(rest, e)
		}
	}
	for parent, scoped := range joined {
		if !scoped {
			return fmt.Sprintf("a join onto %s without `%s.tenant_id = ?` at the top of the WHERE", parent, parent)
		}
		named = true
	}
	if !named {
		return fmt.Sprintf("a statement on %s without its parent at the top of its WHERE (%s)", child.table, child.forms())
	}
	// The other parts may name columns of the child itself and of a joined
	// parent, which the join's tenant predicate scopes, but read no guarded
	// table.
	r := reacher{g: guarded(), own: append([]string{child.table}, slices.Collect(maps.Keys(joined))...)}
	if reason := r.exprs(rest); reason != "" {
		return reason
	}
	if reason := r.clauses(st); reason != "" {
		return reason
	}
	for _, key := range child.keys {
		if r := verifyParents(tx, child, key, ids[key.column], want); r != "" {
			return r
		}
	}
	return ""
}

// parentTenantPredicate reads e as `<parent>.tenant_id = ?` on a joined
// parent.
func parentTenantPredicate(e clause.Expression, joined map[string]bool) (parent string, value any, ok bool) {
	x, isExpr := e.(clause.Expr)
	if !isExpr || len(x.Vars) != 1 {
		return "", nil, false
	}
	table, rest, qualified := strings.Cut(normalizeSQL(x.SQL), ".")
	if _, isJoined := joined[table]; !qualified || !isJoined || rest != "tenant_id = ?" {
		return "", nil, false
	}
	return table, x.Vars[0], true
}

// parentSubquery checks a subquery a child statement filters a key by: on
// a parent table of the key, selecting its id, with the handle's tenant at
// the top of its WHERE, and reaching no other tenant-owned table. It reads
// the subquery before its Scopes run; GORM's build of the subquery is
// checked again with them (reacher.args).
func parentSubquery(sub *gorm.DB, key tenantParentKey, want TenantID) string {
	st := sub.Statement
	if st == nil || st.SQL.Len() > 0 {
		return "is raw SQL"
	}
	table := subqueryTable(sub)
	if _, reason := statementTable(st); reason != "" {
		return "has " + reason
	}
	if !slices.Contains(key.parents, table) {
		return "reads " + table + ", not " + strings.Join(key.parents, " or ")
	}
	if len(st.Selects) != 1 || !slices.Contains([]string{"id", table + ".id"}, normalizeSQL(st.Selects[0])) {
		return "does not select " + table + ".id alone"
	}
	// GORM writes a SELECT or FROM clause instead of the selected columns
	// and the table.
	for _, name := range []string{"SELECT", "FROM"} {
		if _, ok := st.Clauses[name]; ok {
			return "has a " + name + " clause of its own"
		}
	}
	if !whereHasTenant(st, table, want) {
		return fmt.Sprintf("lacks `tenant_id = %d` at the top of its WHERE", want)
	}
	if len(st.Joins) > 0 {
		return "joins another table"
	}
	r := reacher{g: guarded(), own: []string{table}}
	if reason := r.exprs(whereExprs(st)); reason != "" {
		return "has " + reason
	}
	if reason := r.clauses(st); reason != "" {
		return "has " + reason
	}
	return ""
}

// verifyParents reads the parent rows ids name, with a statement of the
// check's own, and refuses one that is missing or of another tenant. An id
// is found in any of the key's parent tables (an event's deployment, or its
// deleted_deployments row); a zero id names no row.
func verifyParents(tx *gorm.DB, child tenantChildTable, key tenantParentKey, ids []uint64, want TenantID) string {
	if len(ids) == 0 {
		return ""
	}
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	found := map[uint64]bool{}
	for _, parent := range key.parents {
		var rows []struct {
			ID       uint64
			TenantID uint64
		}
		err := uncheckedDB(tx.Session(&gorm.Session{NewDB: true})).
			Raw("SELECT id, tenant_id FROM "+parent+" WHERE id IN ?", ids).Scan(&rows).Error
		if err != nil {
			return fmt.Sprintf("%s.%s: reading its parents in %s: %v", child.table, key.column, parent, err)
		}
		for _, r := range rows {
			if r.TenantID != uint64(want) {
				return fmt.Sprintf("%s.%s = %d names a row of %s in tenant %d, from the handle of tenant %d", child.table, key.column, r.ID, parent, r.TenantID, want)
			}
			found[r.ID] = true
		}
	}
	for _, id := range ids {
		if !found[id] {
			return fmt.Sprintf("%s.%s = %d names no row of %s", child.table, key.column, id, strings.Join(key.parents, " or "))
		}
	}
	return ""
}

// childMove checks the keys an update sets: each new parent is read like a
// parent the WHERE names, so an update cannot move a row under another
// tenant's parent.
func childMove(tx *gorm.DB, child tenantChildTable, want TenantID) string {
	st := tx.Statement
	for _, key := range child.keys {
		for _, v := range updatedValues(st, key.column) {
			ids, ok := idValues(v)
			if !ok || len(ids) != 1 {
				return fmt.Sprintf("an update that sets %s.%s to %T, not to a parent id", child.table, key.column, v)
			}
			if r := verifyParents(tx, child, key, ids, want); r != "" {
				return "an update that moves rows: " + r
			}
		}
	}
	return ""
}

// checkChildCreate checks the rows inserted into a child from a tenant
// handle: every row names every key's parent, of the handle's tenant.
func checkChildCreate(tx *gorm.DB, child tenantChildTable, want TenantID) {
	st := tx.Statement
	ids := map[string][]uint64{}
	for _, row := range createdRows(st) {
		for _, key := range child.keys {
			field := key.column
			if st.Schema != nil {
				if f := st.Schema.LookUpField(key.column); f != nil {
					field = f.Name
				}
			}
			v, ok := rowValue(st, row, field, key.column)
			got, isID := idValues(v)
			if !ok || !isID || len(got) != 1 || got[0] == 0 {
				refuseStatement(tx, fmt.Sprintf("an insert into %s of a row that names no parent in %s", child.table, key.column))
				return
			}
			ids[key.column] = append(ids[key.column], got[0])
		}
	}
	for _, key := range child.keys {
		if r := verifyParents(tx, child, key, ids[key.column], want); r != "" {
			refuseStatement(tx, "an insert: "+r)
			return
		}
	}
}
