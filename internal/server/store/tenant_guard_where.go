//go:build tenantguard

package store

import (
	"database/sql"
	"database/sql/driver"
	"reflect"
	"regexp"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// Whether a WHERE condition stays inside the AND that joins it to the
// tenant or parent predicate once GORM writes it (ADR 0094 decision 5).
// GORM writes a condition's text as it is, wrapping it in parentheses only
// in some cases (orOutsideParentheses), and writes an argument that is an
// expression or a raw subquery into the text in place of its placeholder,
// with no parentheses of its own: an expression, a raw subquery, a name
// (clause.Column, clause.Table), each element of a slice, and for a named
// expression the values of a map or a struct. So a condition stays inside
// its AND only when neither its text nor any argument it writes inline puts
// an OR at the top, none of them closes a parenthesis it did not open
// (`1 = 1) OR (1 = 1` written inside the wrapping GORM adds), none comments
// out what follows, every name it writes is a plain name, and the check
// can read every argument (anything else is refused).

// escapes reports whether e, written as one of n conditions that GORM ANDs
// at one level, could stand beside them under an OR.
func escapes(e clause.Expression, n int) bool {
	switch x := e.(type) {
	case clause.OrConditions:
		return true
	case clause.AndConditions, clause.NotConditions:
		group := groupExprs(x)
		if len(group) == 1 {
			// GORM wraps a group of one only in some cases; read it as
			// written bare.
			return escapes(group[0], 1)
		}
		return !contained(group)
	}
	if sql, vars, named, ok := exprText(e); ok {
		return !selfContained(sql) || orOutsideParentheses(sql, n) || inlinesEscape(vars, named)
	}
	column, values, known := comparison(e)
	return !known || !plainColumn(column) || inlinesEscape(values, false)
}

// contained reports whether conditions GORM writes inside one pair of
// parentheses stay inside them: none closes a parenthesis it did not open.
func contained(exprs []clause.Expression) bool {
	for _, e := range exprs {
		switch x := e.(type) {
		case clause.AndConditions, clause.OrConditions, clause.NotConditions:
			if !contained(groupExprs(x)) {
				return false
			}
			continue
		}
		if sql, vars, named, ok := exprText(e); ok {
			if !selfContained(sql) || !inlinesContained(vars, named) {
				return false
			}
			continue
		}
		column, values, known := comparison(e)
		if !known || !plainColumn(column) || !inlinesContained(values, false) {
			return false
		}
	}
	return true
}

// groupExprs is the conditions of a group.
func groupExprs(e clause.Expression) []clause.Expression {
	switch x := e.(type) {
	case clause.AndConditions:
		return x.Exprs
	case clause.OrConditions:
		return x.Exprs
	case clause.NotConditions:
		return x.Exprs
	}
	return nil
}

// exprText is the SQL text and arguments of a condition given as text,
// positional (clause.Expr) or named (clause.NamedExpr, whose arguments
// GORM reads by name); ok is false for any other value.
func exprText(v any) (sql string, vars []any, named, ok bool) {
	switch x := v.(type) {
	case clause.Expr:
		return x.SQL, x.Vars, false, true
	case clause.NamedExpr:
		return x.SQL, x.Vars, true, true
	}
	return "", nil, false, false
}

// comparison is the column and values of a comparison GORM builds from a
// struct or map condition, or of one given as a clause; known is false for
// any other expression, whose SQL the check does not read.
func comparison(e clause.Expression) (column any, values []any, known bool) {
	switch x := e.(type) {
	case clause.Eq:
		return x.Column, []any{x.Value}, true
	case clause.Neq:
		return x.Column, []any{x.Value}, true
	case clause.Gt:
		return x.Column, []any{x.Value}, true
	case clause.Gte:
		return x.Column, []any{x.Value}, true
	case clause.Lt:
		return x.Column, []any{x.Value}, true
	case clause.Lte:
		return x.Column, []any{x.Value}, true
	case clause.Like:
		return x.Column, []any{x.Value}, true
	case clause.IN:
		return x.Column, x.Values, true
	}
	return nil, nil, false
}

var plainName = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// plainColumn reports whether a column GORM writes is a plain name (or the
// primary key, which GORM writes as one), alone or qualified by a plain
// table name: raw or not, GORM writes any other text into the SQL (its
// quoting does not escape a backtick in a name).
func plainColumn(column any) bool {
	switch c := column.(type) {
	case string:
		table, name, qualified := strings.Cut(c, ".")
		if !qualified {
			return plainName.MatchString(c)
		}
		return plainName.MatchString(table) && plainName.MatchString(name)
	case clause.Column:
		return (c.Name == clause.PrimaryKey || plainName.MatchString(c.Name)) && c.Alias == "" &&
			(c.Table == "" || c.Table == clause.CurrentTable || plainName.MatchString(c.Table))
	case []clause.Column:
		for _, col := range c {
			if !plainColumn(col) {
				return false
			}
		}
		return len(c) > 0
	}
	return false
}

// plainTable reports whether a table GORM writes is a plain name with a
// plain alias or none.
func plainTable(t clause.Table) bool {
	return (t.Name == clause.CurrentTable || plainName.MatchString(t.Name)) && (t.Alias == "" || plainName.MatchString(t.Alias))
}

// inlinesEscape reports whether an argument writes SQL inline that puts an
// OR at the top of the condition around it or closes a parenthesis.
func inlinesEscape(vars []any, named bool) bool {
	for _, v := range writtenArgs(vars, named) {
		sql, args, argsNamed, inline, known := inlineSQL(v)
		switch {
		case !known:
			return true
		case !inline:
			continue
		case !selfContained(sql) || orWord.MatchString(topLevel(maskWords(sql))) || inlinesEscape(args, argsNamed):
			return true
		}
	}
	return false
}

// inlinesContained reports whether every argument's inline SQL closes no
// parenthesis it did not open, for a condition that GORM wraps.
func inlinesContained(vars []any, named bool) bool {
	for _, v := range writtenArgs(vars, named) {
		sql, args, argsNamed, inline, known := inlineSQL(v)
		switch {
		case !known:
			return false
		case !inline:
			continue
		case !selfContained(sql) || !inlinesContained(args, argsNamed):
			return false
		}
	}
	return true
}

// writtenArgs is the arguments GORM writes one by one for vars
// (Statement.AddVar): each element of a slice or array, all the way down,
// and for a named expression the value of a sql.NamedArg, the values of a
// map and the exported fields of a struct. A value the driver binds
// (driver.Valuer, []byte) stays whole.
func writtenArgs(vars []any, named bool) []any {
	var out []any
	var add func(v any, depth int)
	add = func(v any, depth int) {
		if depth > 8 {
			out = append(out, unreadable{})
			return
		}
		switch x := v.(type) {
		case nil, []byte, driver.Valuer, clause.Expression, gorm.Valuer, *gorm.DB, clause.Column, clause.Table:
			out = append(out, v)
			return
		case sql.NamedArg:
			if named {
				add(x.Value, depth+1)
			} else {
				out = append(out, v)
			}
			return
		}
		rv := reflect.ValueOf(v)
		switch rv.Kind() {
		case reflect.Slice, reflect.Array:
			for i := 0; i < rv.Len(); i++ {
				add(rv.Index(i).Interface(), depth+1)
			}
			return
		case reflect.Map:
			if named {
				for it := rv.MapRange(); it.Next(); {
					add(it.Value().Interface(), depth+1)
				}
				return
			}
		case reflect.Pointer, reflect.Struct:
			if s := reflect.Indirect(rv); named && s.Kind() == reflect.Struct {
				for i := 0; i < s.NumField(); i++ {
					if s.Type().Field(i).IsExported() {
						add(s.Field(i).Interface(), depth+1)
					}
				}
				return
			}
		}
		out = append(out, v)
	}
	for _, v := range vars {
		add(v, 0)
	}
	return out
}

// unreadable stands for an argument nested too deep to read.
type unreadable struct{}

// inlineSQL is the SQL GORM writes for one argument (writtenArgs) in place
// of its placeholder: an expression's, a raw subquery's, and a built
// subquery's as GORM builds it (its own arguments are bound, and an OR in
// it stands inside the parentheses the text around it must write); a
// comparison writes its values. inline is false for a value GORM binds or a
// plain name it quotes; known is false for an argument that writes SQL the
// check does not read: a gorm.Valuer, a clause other than a text or a
// comparison, a name that is not plain.
func inlineSQL(v any) (sql string, args []any, named, inline, known bool) {
	if sql, vars, named, ok := exprText(v); ok {
		return sql, vars, named, true, true
	}
	switch x := v.(type) {
	case unreadable, gorm.Valuer, clause.Interface:
		return "", nil, false, true, false
	case clause.Column:
		return "", nil, false, false, plainColumn(x)
	case clause.Table:
		return "", nil, false, false, plainTable(x)
	case *gorm.DB:
		if x == nil || x.Statement == nil {
			return "", nil, false, false, true
		}
		if x.Statement.SQL.Len() > 0 {
			return x.Statement.SQL.String(), x.Statement.Vars, false, true, true
		}
		built := x.Session(&gorm.Session{DryRun: true, Logger: logger.Discard}).Set(tenantGuardSkip, true).
			Find(&[]map[string]any{})
		if built.Error != nil {
			return "", nil, false, true, false
		}
		// The text around a subquery writes its parentheses, or the
		// statement does not parse: an OR inside it stays there, and only a
		// parenthesis it closes early, or a literal it leaves open, gets out.
		if sql = built.Statement.SQL.String(); selfContained(sql) {
			sql = "(" + sql + ")"
		}
		return sql, nil, false, true, true
	case clause.Expression:
		column, values, isComparison := comparison(x)
		if !isComparison || !plainColumn(column) {
			return "", nil, false, true, false
		}
		return "", values, false, true, true
	}
	return "", nil, false, false, true
}

// selfContained reports whether sql closes every literal and quoted name it
// opens and, outside them, holds no comment and no `;` (either would cut off
// the SQL GORM writes after it, the tenant predicate included), never closes
// a parenthesis it did not open and closes every one it opens.
func selfContained(sql string) bool {
	masked, closed := maskSQLClosed(sql, false)
	if !closed || strings.Contains(masked, ";") || sqlComment.MatchString(masked) {
		return false
	}
	depth := 0
	for _, c := range []byte(masked) {
		switch c {
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return false
			}
			depth--
		}
	}
	return depth == 0
}
