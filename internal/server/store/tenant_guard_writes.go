//go:build tenantguard

package store

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

// What an insert or update writes, for the tenant check (ADR 0094 decision
// 5, ADR 0099 decision 2): the values it puts into its SQL, the table and
// rows its clauses write, the value it gives a column, and what an upsert
// changes on conflict.

// writtenValues is what an insert or update writes that GORM puts into the
// SQL as it is rather than binding: every value of a map row or of the map
// an update sets, of a SET or VALUES clause, and of the assignments an
// upsert makes on conflict. A value that is an expression or a subquery
// among them is read like a condition's argument (reacher.vars); a struct
// row's fields are typed columns and write none. columns is the columns it
// names: the map keys, and the columns of those clauses and of an upsert's
// conflict target.
func writtenValues(st *gorm.Statement, update bool) (values []any, columns []clause.Column) {
	addMap := func(rv reflect.Value) {
		rv = reflect.Indirect(rv)
		if rv.Kind() != reflect.Map {
			return
		}
		for it := rv.MapRange(); it.Next(); {
			values = append(values, it.Value().Interface())
			if it.Key().Kind() == reflect.String {
				columns = append(columns, clause.Column{Name: it.Key().String()})
			} else {
				columns = append(columns, clause.Column{Raw: true})
			}
		}
	}
	if update {
		addMap(reflect.ValueOf(st.Dest))
	} else {
		for _, row := range createdRows(st) {
			addMap(row)
		}
	}
	for _, c := range st.Clauses {
		switch x := c.Expression.(type) {
		case clause.Set:
			for _, a := range x {
				values, columns = append(values, a.Value), append(columns, a.Column)
			}
		case clause.Values:
			columns = append(columns, x.Columns...)
			for _, row := range x.Values {
				values = append(values, row...)
			}
		case clause.OnConflict:
			columns = append(columns, x.Columns...)
			for _, a := range x.DoUpdates {
				values, columns = append(values, a.Value), append(columns, a.Column)
			}
			values = append(values, exprValues(x.Where.Exprs)...)
			values = append(values, exprValues(x.TargetWhere.Exprs)...)
		}
	}
	return values, columns
}

// exprValues wraps conditions as values for reacher.vars.
func exprValues(exprs []clause.Expression) []any {
	out := make([]any, len(exprs))
	for i, e := range exprs {
		out[i] = e
	}
	return out
}

// writtenValuesReach names a value an insert or update writes that reaches
// a guarded table other than as a column of the statement's own table, or
// whose SQL could take the statement elsewhere, or a column it writes that
// is not a plain name (GORM writes a raw one, or one with a backtick, into
// the SQL as it is).
func writtenValuesReach(st *gorm.Statement, table string, update bool) string {
	values, columns := writtenValues(st, update)
	if reason := (reacher{g: guarded(), own: []string{table}}).vars(values); reason != "" {
		return "a written value with " + reason
	}
	// GORM writes a value's SQL into the statement before its WHERE; one
	// that comments out the rest, ends the statement or closes a
	// parenthesis would write every tenant's rows.
	if !inlinesContained(values, false) {
		return "a written value whose SQL is not self-contained or that the check cannot read"
	}
	for _, c := range columns {
		if !plainColumn(c) {
			return fmt.Sprintf("a written column that is not a plain name: %q", c.Name)
		}
	}
	return ""
}

// sqliteModifiers are the modifiers an INSERT or UPDATE clause may carry:
// SQLite's conflict resolutions, written as GORM writes them.
var sqliteModifiers = map[string]bool{"": true, "OR ABORT": true, "OR FAIL": true, "OR IGNORE": true, "OR ROLLBACK": true, "OR REPLACE": true}

// writeClauseReach names an INSERT, UPDATE or DELETE clause that takes a
// statement away from table: one that names another table to write (GORM
// writes the clause's table, not the statement's), a modifier that is not
// a conflict resolution (DELETE's modifier is written into the SQL as it
// is), or OR REPLACE on a guarded table, which deletes the conflicting row
// whatever tenant it is in and inserts the new one in its place.
func writeClauseReach(st *gorm.Statement, table string) string {
	g := guarded()
	for _, name := range []string{"INSERT", "UPDATE", "DELETE"} {
		c, ok := st.Clauses[name]
		if !ok || c.Expression == nil {
			continue
		}
		var target clause.Table
		var modifier string
		switch x := c.Expression.(type) {
		case clause.Insert:
			target, modifier = x.Table, x.Modifier
		case clause.Update:
			target, modifier = x.Table, x.Modifier
		case clause.Delete:
			if x.Modifier != "" {
				return "a DELETE clause with the modifier " + x.Modifier
			}
			continue
		default:
			return "a " + name + " clause the check cannot read"
		}
		modifier = strings.ToUpper(strings.Join(strings.Fields(modifier), " "))
		if !sqliteModifiers[modifier] {
			return "an " + name + " clause with the modifier " + modifier
		}
		into := table
		if target.Name != "" {
			into = strings.Trim(target.Name, "`\"[]")
			if into != table && (target.Raw || g.anyName.MatchString(target.Name)) {
				return "an " + name + " clause writing " + target.Name + " from a statement on " + table
			}
		}
		if modifier == "OR REPLACE" && g.guards(into) {
			return name + " OR REPLACE on " + into + ", which replaces a conflicting row of any tenant"
		}
	}
	return ""
}

// updatedValues is every value an update writes to column: from a map
// (Update, UpdateColumn, Updates with a map) under any key that names the
// column or its field, in any case (SQLite reads column names so); from a
// struct (Updates, Save) when the field is selected or not zero; and from
// a SET clause given with Clauses, which GORM writes instead of either.
func updatedValues(st *gorm.Statement, column string) []any {
	var field *schema.Field
	if st.Schema != nil {
		field = st.Schema.LookUpField(column)
	}
	names := func(k string) bool {
		return strings.EqualFold(k, column) || (field != nil && strings.EqualFold(k, field.Name))
	}
	out := setValues(st, column)
	rv := reflect.Indirect(reflect.ValueOf(st.Dest))
	if rv.IsValid() && rv.Kind() == reflect.Struct && field != nil {
		v, zero := field.ValueOf(st.Context, rv)
		selected := slices.Contains(st.Selects, "*") || slices.ContainsFunc(st.Selects, names)
		if !slices.ContainsFunc(st.Omits, names) && (!zero || selected) {
			out = append(out, v)
		}
	}
	return out
}

// setValues are the values an update sets column to by name: as a key of
// its map (Update, UpdateColumn, Updates with a map) or in a SET clause
// given with Clauses, not as a field of a struct it saves.
func setValues(st *gorm.Statement, column string) []any {
	var field *schema.Field
	if st.Schema != nil {
		field = st.Schema.LookUpField(column)
	}
	names := func(k string) bool {
		return strings.EqualFold(k, column) || (field != nil && strings.EqualFold(k, field.Name))
	}
	var out []any
	if c, ok := st.Clauses["SET"]; ok {
		if set, ok := c.Expression.(clause.Set); ok {
			for _, a := range set {
				if names(a.Column.Name) {
					out = append(out, a.Value)
				}
			}
		}
	}
	rv := reflect.Indirect(reflect.ValueOf(st.Dest))
	if rv.IsValid() && rv.Kind() == reflect.Map && rv.Type().Key().Kind() == reflect.String {
		for it := rv.MapRange(); it.Next(); {
			if names(it.Key().String()) {
				out = append(out, it.Value().Interface())
			}
		}
	}
	return out
}

// upsertReason refuses an insert whose conflict turns into an update that
// could land on another tenant's row: the conflicting row is not the one
// inserted, and nothing reads it before it changes. The conflict target must
// pin the tenant: tenant_id on a tenant-owned table, every key column on a
// child (whose parents checkChildCreate reads). DO NOTHING changes no row.
// With UpdateAll and no target GORM conflicts on the primary key.
func upsertReason(st *gorm.Statement, table string, child tenantChildTable, isChild bool) string {
	c, ok := st.Clauses["ON CONFLICT"]
	if !ok {
		return ""
	}
	oc, ok := c.Expression.(clause.OnConflict)
	if !ok {
		return "an insert into " + table + " with an ON CONFLICT the check cannot read"
	}
	if oc.DoNothing || (!oc.UpdateAll && len(oc.DoUpdates) == 0) {
		return ""
	}
	if oc.OnConstraint != "" {
		return "an upsert into " + table + " on the constraint " + oc.OnConstraint + ", which does not show its columns"
	}
	var target []string
	for _, col := range oc.Columns {
		target = append(target, col.Name)
	}
	if len(target) == 0 && oc.UpdateAll && st.Schema != nil {
		for _, f := range st.Schema.PrimaryFields {
			target = append(target, f.DBName)
		}
	}
	need := []string{"tenant_id"}
	if isChild {
		need = need[:0]
		for _, k := range child.keys {
			need = append(need, k.column)
		}
	}
	for _, col := range need {
		if !slices.Contains(target, col) {
			return fmt.Sprintf("an upsert into %s whose conflict target (%s) lacks %s: it could update another tenant's row", table, strings.Join(target, ", "), col)
		}
	}
	// The conflicting row is the handle's; on conflict it may take the
	// inserted row's tenant or parents, which the check read, and nothing
	// else.
	for _, a := range oc.DoUpdates {
		for _, col := range need {
			if !strings.EqualFold(a.Column.Name, col) {
				continue
			}
			if v, ok := a.Value.(clause.Column); !ok || v.Table != "excluded" || !strings.EqualFold(v.Name, col) {
				return fmt.Sprintf("an upsert into %s that sets %s on conflict to something other than the inserted row's", table, col)
			}
		}
	}
	return ""
}

// rowOwnerReason checks what a new row of a tenant-owned table copies from
// another row (ADR 0099 decisions 1 and 3), or is empty:
//
//   - a deployment names its owner, the account that asked for it: never
//     0, which only migration 265 writes for the rows from before owners,
//     and never an account of another tenant;
//   - an instance is in its deployment's tenant, which it copies;
//   - an API key is in its owner's tenant, which it copies, and a key
//     without an owner (the default key) is the default tenant's;
//   - a benchmark run is in its creator's tenant, which it copies; a run
//     no account created (created_by 0) is let through;
//   - a batch or a batch file is in the tenant of its account (user_id)
//     and of its key (api_key_id), each 0 when it has none;
//   - a management session, platform token or sign-in ticket is in its
//     account's tenant (ADR 0094 decision 6), which it copies.
//
// An owner with no account row is let through: accounts are never deleted,
// and the tests' fixtures name owner 1 without making the account.
func rowOwnerReason(tx *gorm.DB, table string, row reflect.Value, want TenantID) string {
	read := func(sql string, id any) (TenantID, bool, error) {
		var tenants []TenantID
		err := uncheckedDB(tx.Session(&gorm.Session{NewDB: true})).Raw(sql, id).Scan(&tenants).Error
		if err != nil || len(tenants) == 0 {
			return 0, false, err
		}
		return tenants[0], true, nil
	}
	switch table {
	case "deployments":
		owner, _ := rowValue(tx.Statement, row, "OwnerAccountID", "owner_account_id")
		ids, ok := idValues(owner)
		if !ok || len(ids) != 1 || ids[0] == 0 {
			return "an insert into deployments of a row without its owner account (ADR 0099 decision 3)"
		}
		tenant, found, err := read("SELECT tenant_id FROM users WHERE id = ?", ids[0])
		if err != nil {
			return "reading a new deployment's owner: " + err.Error()
		}
		if found && tenant != want {
			return fmt.Sprintf("an insert into deployments in tenant %d owned by account %d of tenant %d", want, ids[0], tenant)
		}
	case "api_keys":
		owner, _ := rowValue(tx.Statement, row, "UserID", "user_id")
		ids, ok := idValues(owner)
		if !ok || len(ids) != 1 {
			return "an insert into api_keys of a row whose owner cannot be read"
		}
		if ids[0] == 0 {
			if want != DefaultTenantID {
				return fmt.Sprintf("an insert into api_keys in tenant %d of a key without an owner, which is the default tenant's", want)
			}
			return ""
		}
		tenant, found, err := read("SELECT tenant_id FROM users WHERE id = ?", ids[0])
		if err != nil {
			return "reading a new API key's owner: " + err.Error()
		}
		if found && tenant != want {
			return fmt.Sprintf("an insert into api_keys in tenant %d owned by account %d of tenant %d", want, ids[0], tenant)
		}
	case "benchmark_runs":
		creator, _ := rowValue(tx.Statement, row, "CreatedBy", "created_by")
		ids, ok := idValues(creator)
		if !ok || len(ids) != 1 {
			return "an insert into benchmark_runs of a row whose creator cannot be read"
		}
		if ids[0] == 0 {
			return ""
		}
		tenant, found, err := read("SELECT tenant_id FROM users WHERE id = ?", ids[0])
		if err != nil {
			return "reading a new benchmark run's creator: " + err.Error()
		}
		if found && tenant != want {
			return fmt.Sprintf("an insert into benchmark_runs in tenant %d created by account %d of tenant %d", want, ids[0], tenant)
		}
	case "batches", "batch_files":
		for _, owner := range []struct{ field, column, table, what string }{
			{"UserID", "user_id", "users", "account"},
			{"APIKeyID", "api_key_id", "api_keys", "key"},
		} {
			value, _ := rowValue(tx.Statement, row, owner.field, owner.column)
			ids, ok := idValues(value)
			if !ok || len(ids) != 1 {
				return fmt.Sprintf("an insert into %s of a row whose %s cannot be read", table, owner.what)
			}
			if ids[0] == 0 {
				continue
			}
			tenant, found, err := read("SELECT tenant_id FROM "+owner.table+" WHERE id = ?", ids[0])
			if err != nil {
				return fmt.Sprintf("reading the %s of a new row of %s: %s", owner.what, table, err)
			}
			if found && tenant != want {
				return fmt.Sprintf("an insert into %s in tenant %d by %s %d of tenant %d", table, want, owner.what, ids[0], tenant)
			}
		}
	case "instances":
		dep, _ := rowValue(tx.Statement, row, "DeploymentID", "deployment_id")
		tenant, found, err := read("SELECT tenant_id FROM deployments WHERE id = ?", dep)
		if err != nil {
			return "reading a new instance's deployment: " + err.Error()
		}
		if !found || tenant != want {
			return fmt.Sprintf("an insert into instances in tenant %d of deployment %v, which is not a deployment of that tenant", want, dep)
		}
	case "mfa_totp_factors":
		factor, _ := rowValue(tx.Statement, row, "FactorID", "factor_id")
		tenant, found, err := read("SELECT tenant_id FROM mfa_factors WHERE id = ?", factor)
		if err != nil {
			return "reading a new TOTP factor's factor: " + err.Error()
		}
		if !found || tenant != want {
			return fmt.Sprintf("an insert into mfa_totp_factors in tenant %d for factor %v, which is not a factor of that tenant", want, factor)
		}
	case "management_sessions", "platform_tokens", "sign_in_tickets", "mfa_factors", "mfa_challenges":
		account, _ := rowValue(tx.Statement, row, "UserID", "user_id")
		tenant, found, err := read("SELECT tenant_id FROM users WHERE id = ?", account)
		if err != nil {
			return "reading a new credential's account: " + err.Error()
		}
		if found && tenant != want {
			return fmt.Sprintf("an insert into %s in tenant %d for account %v of tenant %d", table, want, account, tenant)
		}
	}
	return ""
}
