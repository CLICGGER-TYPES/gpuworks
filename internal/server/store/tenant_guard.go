//go:build tenantguard

package store

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The dynamic check of ADR 0094 decision 5, compiled in only with the
// tenantguard build tag (make test and both CI pipelines pass it; production
// builds never do, so their statements carry no extra cost). SQLite and
// dqlite have no row-level security, so every database the store opens in
// such a build checks a statement before it runs:
//
//   - a read, update or delete on a tenant-owned table comes from a tenant
//     handle (Store.InTenant) and carries, at the top level of its WHERE and
//     not under an OR, `tenant_id = ?` with that handle's tenant, and no
//     condition beside it whose text or inline arguments could write an OR
//     at that level or close a parenthesis early (tenant_guard_where.go), or
//     it comes from the cross-tenant handle (cross_tenant.go);
//   - an insert into a tenant-owned table comes from a tenant handle, and
//     every row's tenant is that handle's; an identity link's tenant is its
//     user's; an upsert that updates on conflict names tenant_id in its
//     conflict target (every key column on a child), or it could update
//     another tenant's row (upsertReason); no insert or update on a guarded
//     table replaces a conflicting row (OR REPLACE), and no INSERT, UPDATE
//     or DELETE clause writes a table other than the statement's
//     (writeClauseReach);
//   - no raw SQL, join (by table or by association), subquery or table
//     expression other than the bare table name (an alias, a list)
//     reaches a tenant-owned table, in any part of the statement (its
//     WHERE, selected columns, FROM clause, GROUP BY, HAVING, ORDER BY or
//     RETURNING, and the values an insert or update writes) and in a
//     subquery however deeply nested; a column qualified by the statement's
//     own table is not a read of it (reacher, writtenValues); a clause or an
//     argument the check cannot read is refused;
//   - a statement on a tenant child table, which stores no tenant, names
//     its parent rows and every one is the handle's tenant's
//     (tenant_guard_child.go, ADR 0099 decision 2).
//
// Outside the check: the migrations, the in-memory schema replay and the
// statements the check issues itself, each marked where it starts
// (uncheckedDB); and a statement a test file issues on the store's raw
// handle (Store.DB()) to set up or inspect rows, recognised because no handle
// marked it and the first frame below GORM is in a _test.go file. Store code
// never gets that exception: a statement from it outside a handle is refused.
//
// A refusal ends the test process with the statement and the stack: a
// refused statement turned into an error could be swallowed by a caller or an
// HTTP handler, and the check is only worth having if no refusal goes unseen.
// The check's own tests ask for the error instead (probeTenantGuard).

const (
	tenantGuardSkip  = "tenant_guard:skip"
	tenantGuardProbe = "tenant_guard:probe"
)

var errTenantRefused = errors.New("statement refused by the tenant check (ADR 0094 decision 5)")

func uncheckedDB(db *gorm.DB) *gorm.DB {
	return db.Set(tenantGuardSkip, true).Session(&gorm.Session{})
}

// probeTenantGuard makes the check answer a refusal with errTenantRefused
// instead of ending the process, and treat the statement as store code even
// when a test file issues it; only the check's own tests use it.
func probeTenantGuard(db *gorm.DB) *gorm.DB {
	return db.Set(tenantGuardProbe, true).Session(&gorm.Session{})
}

func installTenantGuard(db *gorm.DB) {
	if db == nil || db.Callback().Query().Get("tenant_guard:query") != nil {
		return
	}
	cb := db.Callback()
	for _, err := range []error{
		cb.Create().Before("gorm:create").Register("tenant_guard:create", checkTenantCreate),
		cb.Create().After("gorm:create").Register("tenant_guard:link", checkLinkTenant),
		cb.Query().Before("gorm:query").Register("tenant_guard:query", checkTenantStatement),
		cb.Update().Before("gorm:update").Register("tenant_guard:update", checkTenantUpdate),
		cb.Delete().Before("gorm:delete").Register("tenant_guard:delete", checkTenantStatement),
		cb.Row().Before("gorm:row").Register("tenant_guard:row", checkTenantStatement),
		cb.Raw().Before("gorm:raw").Register("tenant_guard:raw", checkTenantStatement),
	} {
		if err != nil {
			panic(err)
		}
	}
}

func flagged(tx *gorm.DB, key string) bool {
	v, ok := tx.Get(key)
	return ok && v == true
}

func handleTenant(tx *gorm.DB) (TenantID, bool) {
	v, ok := tx.Get(tenantGuardTenant)
	if !ok {
		return 0, false
	}
	t, ok := v.(TenantID)
	return t, ok
}

func isTenantTable(name string) bool { return guarded().owned[name] }

func checkTenantStatement(tx *gorm.DB) { checkStatement(tx, false) }

func checkTenantUpdate(tx *gorm.DB) { checkStatement(tx, true) }

func checkStatement(tx *gorm.DB, update bool) {
	if tx.Error != nil || flagged(tx, tenantGuardSkip) {
		return
	}
	g := guarded()
	st := tx.Statement
	if st.SQL.Len() > 0 {
		sql := st.SQL.String()
		if g.ownedName.MatchString(sql) {
			if !issuedByATest(tx) {
				refuseStatement(tx, "raw SQL on a tenant-owned table: "+sql)
			}
		} else if children := g.childrenNamedIn(sql); len(children) > 0 && !issuedByATest(tx) {
			checkChildRaw(tx, sql, children)
		}
		return
	}
	table, reason := statementTable(st)
	if reason == "" {
		reason = writeClauseReach(st, table)
	}
	if reason == "" && update {
		reason = writtenValuesReach(st, table, true)
	}
	if child, ok := g.children[table]; ok && reason == "" {
		checkChildStatement(tx, g, child, update)
		return
	}
	if reason == "" {
		reason = reachesTenantTable(st)
	}
	if reason != "" {
		if _, marked := handleTenant(tx); marked || flagged(tx, tenantGuardAcross) || !issuedByATest(tx) {
			refuseStatement(tx, reason)
		}
		return
	}
	if !isTenantTable(table) || flagged(tx, tenantGuardAcross) {
		return
	}
	want, ok := handleTenant(tx)
	if !ok {
		if !issuedByATest(tx) {
			refuseStatement(tx, "a statement on "+table+" outside a tenant handle")
		}
		return
	}
	if !whereHasTenant(st, table, want) {
		refuseStatement(tx, fmt.Sprintf("a statement on %s without `tenant_id = %d` at the top of its WHERE", table, want))
		return
	}
	// A row's tenant does not change: its children take their tenant from
	// it (ADR 0099 decision 2).
	if update {
		for _, v := range updatedValues(st, "tenant_id") {
			if !sameTenant(v, want) {
				refuseStatement(tx, fmt.Sprintf("an update that moves rows of %s to tenant %v from the handle of tenant %d", table, v, want))
				return
			}
		}
	}
}

// statementTable is the table a statement reads or writes. GORM's
// Statement.Table is not enough: for Table("users AS u") or Table("users u")
// it holds the alias, and for a quoted name it cannot parse, such as
// Table("`users`") without a model, it stays empty. So the table expression
// is read too: a bare name, quoted or not, is that table; any other
// expression that reaches a tenant-owned table (an alias, a list, a
// subquery) cannot be scoped by a predicate on the statement and is named in
// reason.
func statementTable(st *gorm.Statement) (table, reason string) {
	table = st.Table
	if st.Schema != nil && table == "" {
		table = st.Schema.Table
	}
	e := st.TableExpr
	if e == nil {
		return table, ""
	}
	g := guarded()
	if name := strings.Trim(strings.TrimSpace(e.SQL), "`\"[]"); g.guards(name) && len(e.Vars) == 0 {
		return name, ""
	}
	if g.anyName.MatchString(e.SQL) {
		return table, "a table expression reaching a tenant-owned table: " + e.SQL
	}
	if r := varsReachTenantTable(e.Vars); r != "" {
		return table, "a table expression with " + r
	}
	return table, ""
}

// whereHasTenant reports whether the WHERE has, at its top level, the
// expression `tenant_id = ?` with want; a top-level OR would let rows of
// other tenants through, so it fails the check, as does a condition that
// could put one there once written (escapes, tenant_guard_where.go).
func whereHasTenant(st *gorm.Statement, table string, want TenantID) bool {
	c, ok := st.Clauses["WHERE"]
	if !ok {
		return false
	}
	w, ok := c.Expression.(clause.Where)
	if !ok {
		return false
	}
	found := false
	for _, e := range w.Exprs {
		if escapes(e, len(w.Exprs)) {
			return false
		}
		if x, ok := e.(clause.Expr); ok && isTenantPredicate(table, x.SQL) && len(x.Vars) == 1 && sameTenant(x.Vars[0], want) {
			found = true
		}
	}
	return found
}

var orWord = regexp.MustCompile(`(?i)\bor\b`)

// orOutsideParentheses reports whether a condition's OR would stand beside
// the tenant predicate rather than inside parentheses. GORM wraps a condition
// of a WHERE with several in parentheses only when its SQL holds " AND " or
// " OR " with spaces (clause.buildExprs), so an OR next to a newline or a tab
// is written bare and undoes the predicate.
func orOutsideParentheses(sql string, conditions int) bool {
	if !orWord.MatchString(sql) {
		return false
	}
	upper := strings.ToUpper(sql)
	wrapped := conditions > 1 && (strings.Contains(upper, clause.AndWithSpace) || strings.Contains(upper, clause.OrWithSpace))
	return !wrapped
}

func isTenantPredicate(table, sql string) bool {
	s := strings.Join(strings.Fields(strings.ReplaceAll(sql, "`", "")), " ")
	return s == "tenant_id = ?" || s == table+".tenant_id = ?"
}

func sameTenant(v any, want TenantID) bool {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return rv.Uint() == uint64(want)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int() >= 0 && uint64(rv.Int()) == uint64(want)
	}
	return false
}

// checkTenantCreate refuses an insert into a tenant-owned table that does not
// come from a tenant handle, or a row whose tenant is not the handle's. It
// reads the rows before GORM fills anything in: the entities have no default
// for TenantID (ADR 0094 decision 6), so a forgotten tenant is 0 here. Rows
// given as maps (Create(map...), on a Model or a Table) are read by column or
// field name; a map without the tenant is refused like a zero TenantID.
func checkTenantCreate(tx *gorm.DB) {
	st := tx.Statement
	if tx.Error != nil || flagged(tx, tenantGuardSkip) {
		return
	}
	table, reason := statementTable(st)
	if reason == "" {
		reason = writeClauseReach(st, table)
	}
	if reason == "" {
		reason = writtenValuesReach(st, table, false)
	}
	if reason != "" {
		if _, marked := handleTenant(tx); marked || flagged(tx, tenantGuardAcross) || !issuedByATest(tx) {
			refuseStatement(tx, reason)
		}
		return
	}
	g := guarded()
	child, isChild := g.children[table]
	if !isTenantTable(table) && !isChild {
		return
	}
	want, ok := handleTenant(tx)
	if !ok {
		if !issuedByATest(tx) {
			refuseStatement(tx, "an insert into "+table+" outside a tenant handle")
		}
		return
	}
	if r := upsertReason(st, table, child, isChild); r != "" {
		refuseStatement(tx, r)
		return
	}
	if isChild {
		checkChildCreate(tx, child, want)
		return
	}
	for _, row := range createdRows(st) {
		got, ok := rowValue(st, row, "TenantID", "tenant_id")
		if !ok {
			refuseStatement(tx, "an insert into "+table+" of a row that does not name its tenant")
			return
		}
		if !sameTenant(got, want) {
			refuseStatement(tx, fmt.Sprintf("an insert into %s of a row in tenant %v from the handle of tenant %d", table, got, want))
			return
		}
	}
}

// checkLinkTenant refuses an identity link whose tenant is not its user's
// (ADR 0094 decision 4): the column is stored twice only because SQLite
// cannot build a unique key across tables.
func checkLinkTenant(tx *gorm.DB) {
	st := tx.Statement
	if tx.Error != nil || flagged(tx, tenantGuardSkip) {
		return
	}
	if table, _ := statementTable(st); table != "user_identities" {
		return
	}
	for _, row := range createdRows(st) {
		tenant, _ := rowValue(st, row, "TenantID", "tenant_id")
		user, _ := rowValue(st, row, "UserID", "user_id")
		var userTenant TenantID
		err := uncheckedDB(tx.Session(&gorm.Session{NewDB: true})).Raw("SELECT tenant_id FROM users WHERE id = ?", user).Scan(&userTenant).Error
		if err != nil || !sameTenant(tenant, userTenant) {
			refuseStatement(tx, fmt.Sprintf("an identity link in tenant %v to user %v of tenant %d", tenant, user, userTenant))
			return
		}
	}
}

// rowValue reads one column of a row to be inserted: a struct row by its
// field, a map row by the field or the column name in any case (SQLite reads
// column names so). ok is false when the row does not carry it.
func rowValue(st *gorm.Statement, row reflect.Value, field, column string) (any, bool) {
	if row.Kind() == reflect.Map {
		if row.Type().Key().Kind() != reflect.String {
			return nil, false
		}
		var found []reflect.Value
		for it := row.MapRange(); it.Next(); {
			if k := it.Key().String(); strings.EqualFold(k, column) || strings.EqualFold(k, field) {
				found = append(found, it.Value())
			}
		}
		if len(found) == 0 {
			return nil, false
		}
		v := reflect.Indirect(reflect.ValueOf(found[0].Interface()))
		if len(found) > 1 || !v.IsValid() {
			return nil, true // two keys for one column, or a nil value, name no tenant
		}
		return v.Interface(), true
	}
	if st.Schema == nil || row.Kind() != reflect.Struct {
		return nil, false
	}
	f := st.Schema.LookUpField(field)
	if f == nil {
		return nil, false
	}
	v, _ := f.ValueOf(st.Context, row)
	return v, true
}

func createdRows(st *gorm.Statement) []reflect.Value {
	rv := reflect.Indirect(st.ReflectValue)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return []reflect.Value{rv}
	}
	rows := make([]reflect.Value, 0, rv.Len())
	for i := 0; i < rv.Len(); i++ {
		rows = append(rows, reflect.Indirect(rv.Index(i)))
	}
	return rows
}

// issuedByATest reports whether the statement being checked was issued by a
// test file: the first frame below GORM, the SQLite driver and this check is
// in a _test.go file. It never applies to a statement a handle marked.
func issuedByATest(tx *gorm.DB) bool {
	if flagged(tx, tenantGuardProbe) {
		return false
	}
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs)])
	for {
		f, more := frames.Next()
		if !strings.HasPrefix(f.Function, "gorm.io/") && !strings.HasPrefix(f.Function, "github.com/glebarez/") &&
			!strings.HasPrefix(f.Function, "database/sql") && !strings.Contains(f.File, "/tenant_guard.go") {
			return strings.HasSuffix(f.File, "_test.go")
		}
		if !more {
			return false
		}
	}
}

func refuseStatement(tx *gorm.DB, reason string) {
	if flagged(tx, tenantGuardProbe) {
		_ = tx.AddError(fmt.Errorf("%w: %s", errTenantRefused, reason))
		return
	}
	fmt.Fprintf(os.Stderr, "tenant check (ADR 0094 decision 5): %s\n%s", reason, debug.Stack())
	os.Exit(3)
}
