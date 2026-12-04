//go:build tenantguard

package store

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"gorm.io/gorm"
)

// Raw SQL on tenant child tables (ADR 0099 decision 2). The check cannot
// read arbitrary SQL, so a handle method that needs it binds, with
// markParentIDs, the one condition it filters the child by and the parent
// ids that condition may take. The check then accepts the SQL only when:
//
//   - it is one statement (no `;`), not an insert into a child nor an
//     update that sets one of its keys (which would move rows to a parent
//     the binding does not scope), has no comment, and its parameters are
//     plain `?` (no `?2`, `$1`, `:name`, `@name` or `$name`, which would
//     move an argument away from its placeholder);
//   - every place the SQL names the child is a table reference after FROM,
//     JOIN or UPDATE, or a column qualified by the child's name;
//   - every such reference has, in the WHERE of its own SELECT (the same
//     query level, and the same arm of a UNION, EXCEPT or INTERSECT), at
//     its top and joined by AND only (no OR beside it, and no BETWEEN or
//     CASE, whose AND does not join conditions), the bound condition
//     exactly as bound: a negation, a comparison other than = or IN, or
//     the key under an OR is another condition and does not count;
//   - no two references to the child share one WHERE (a self-join would
//     scope only one of them), and the bound condition names the key
//     unqualified or qualified by the child's own name, not by an alias;
//   - the arguments at that condition's placeholders are among the bound
//     ids, and every bound id is a parent of the handle's tenant.
//
// So `deployment_id = ? OR deployment_id = ?`, `deployment_id = ? OR 1 = 1`
// and `deployment_id <> ?` are refused, whatever ids are bound.

var (
	sqlComment       = regexp.MustCompile(`--|/\*`)
	rawSpaces        = regexp.MustCompile(`\s+`)
	rawPlaceholders  = regexp.MustCompile(`\(\s*\?(?:\s*,\s*\?)*\s*\)`)
	rawCompound      = regexp.MustCompile(`\b(union|except|intersect)\b`)
	rawClauseEnd     = regexp.MustCompile(`\b(group\s+by|order\s+by|limit|having|window|returning)\b`)
	rawWhere         = regexp.MustCompile(`\bwhere\b`)
	rawAnd           = regexp.MustCompile(`\band\b`)
	rawOr            = regexp.MustCompile(`\bor\b`)
	rawParameter     = regexp.MustCompile(`\?[0-9]|[:@$#][0-9a-z_]`)
	rawConditionForm = regexp.MustCompile(`^(?:([a-z0-9_]+)\.)?([a-z0-9_]+) (?:=|in) \?$`)
)

// maskSQL lowercases sql and blanks the text inside its string literals,
// keeping every position, so the scans below see neither a parenthesis, a
// keyword nor a placeholder written inside a literal. Inside a quoted
// identifier ("x", `x` or [x]) it keeps only letters, digits and
// underscores: a quote of another kind there does not open a literal, and a
// name written that way is still a name, which the scans for the child's
// name must find.
func maskSQL(sql string) string {
	masked, _ := maskSQLClosed(sql, true)
	return masked
}

// maskWords is maskSQL with quoted identifiers blanked too, for the scans
// for keywords, OR and placeholders: `AS "where"` names no WHERE.
func maskWords(sql string) string {
	masked, _ := maskSQLClosed(sql, false)
	return masked
}

// maskSQLClosed masks sql as maskSQL does, or as maskWords when keepNames
// is false, and reports whether sql closes every literal and quoted name it
// opens.
func maskSQLClosed(sql string, keepNames bool) (string, bool) {
	b := []byte(strings.ToLower(sql))
	var closing byte
	for i, c := range b {
		switch {
		case closing == 0:
			switch c {
			case '\'', '"', '`':
				closing = c
			case '[':
				closing = ']'
			}
		case c == closing:
			closing = 0
		case closing == '\'' || !keepNames || !isWordByte(c):
			b[i] = ' '
		}
	}
	return string(b), closing == 0
}

func isWordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_'
}

// normalizeCondition writes a condition as a binding is compared: no
// quotes, single spaces, lowercase, and an expanded IN list `(?,?)` as `?`.
func normalizeCondition(c string) string {
	c = strings.NewReplacer("`", "", `"`, "").Replace(strings.ToLower(c))
	c = rawPlaceholders.ReplaceAllString(c, "?")
	return strings.TrimSpace(rawSpaces.ReplaceAllString(c, " "))
}

// tableRefs finds the places masked names the child as a table after FROM,
// JOIN or UPDATE, as the offsets just past the name.
func (g *guardTables) tableRefs(masked, table string) []int {
	var out []int
	for _, m := range g.childRef[table].FindAllStringSubmatchIndex(masked, -1) {
		out = append(out, m[3])
	}
	return out
}

// bareNames counts the places masked names the child other than in a
// column qualified by its name.
func (g *guardTables) bareNames(masked, table string) int {
	return len(g.childBare[table].FindAllStringIndex(g.qualified[table].ReplaceAllString(masked, "$1"), -1))
}

// levelEnd is the offset where the query level that contains from ends:
// the parenthesis that closes it, or the end of the SQL.
func levelEnd(masked string, from int) int {
	depth := 0
	for i := from; i < len(masked); i++ {
		switch masked[i] {
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return i
			}
			depth--
		}
	}
	return len(masked)
}

// topLevel blanks every parenthesised part of s, keeping positions, so a
// scan sees only what is at its own level.
func topLevel(s string) string {
	b := []byte(s)
	depth := 0
	for i, c := range b {
		switch {
		case c == '(':
			depth++
			b[i] = ' '
		case c == ')':
			depth--
			b[i] = ' '
		case depth > 0:
			b[i] = ' '
		}
	}
	return string(b)
}

// whereConditions is the WHERE of the SELECT, UPDATE or DELETE of the
// table reference ending at ref: the query level that holds it, up to the
// UNION, EXCEPT or INTERSECT that starts the next arm, whose WHERE scopes
// only that arm. It reads words (maskWords) and gives the conditions ANDed
// at the WHERE's top, each as offsets into the SQL, and where the WHERE
// starts. ok is false when there is no WHERE, an OR stands at its top, or
// BETWEEN or CASE does, whose AND does not join two conditions (ownedAnd).
func whereConditions(words string, ref int) (conds [][2]int, where int, ok bool) {
	end := levelEnd(words, ref)
	flat := topLevel(words[ref:end])
	if c := rawCompound.FindStringIndex(flat); c != nil {
		end, flat = ref+c[0], flat[:c[0]]
	}
	w := rawWhere.FindStringIndex(flat)
	if w == nil {
		return nil, 0, false
	}
	start := w[1]
	if e := rawClauseEnd.FindStringIndex(flat[start:]); e != nil {
		end = ref + start + e[0]
	}
	body := flat[start : end-ref]
	if rawOr.MatchString(body) || ownedAnd.MatchString(body) {
		return nil, 0, false
	}
	at := 0
	for _, a := range rawAnd.FindAllStringIndex(body, -1) {
		conds = append(conds, [2]int{ref + start + at, ref + start + a[0]})
		at = a[1]
	}
	return append(conds, [2]int{ref + start + at, end}), ref + w[0], true
}

var rawSet = regexp.MustCompile(`\bset\b`)

// rawKeyUpdate names a raw UPDATE of child that sets one of its keys: a
// binding scopes the rows it reads, not the parent it moves them to (a
// GORM update has childMove for that).
func rawKeyUpdate(g *guardTables, masked, words string, child tenantChildTable) string {
	for _, m := range g.childRef[child.table].FindAllStringSubmatchIndex(masked, -1) {
		if !strings.HasPrefix(masked[m[0]:], "update") {
			continue
		}
		end := levelEnd(words, m[3])
		flat := topLevel(words[m[3]:end])
		set := rawSet.FindStringIndex(flat)
		if set == nil {
			continue
		}
		body := masked[m[3]+set[1] : end]
		if w := rawWhere.FindStringIndex(flat[set[1]:]); w != nil {
			body = masked[m[3]+set[1] : m[3]+set[1]+w[0]]
		}
		for _, k := range child.keys {
			if g.keyColumn[child.table][k.column].MatchString(body) {
				return "a raw update that sets " + child.table + "." + k.column
			}
		}
	}
	return ""
}

// placeholdersBefore counts the placeholders in masked before offset.
func placeholdersBefore(masked string, offset int) int {
	return strings.Count(masked[:offset], "?")
}

func checkChildRaw(tx *gorm.DB, sql string, children []tenantChildTable) {
	want, ok := handleTenant(tx)
	if !ok {
		refuseStatement(tx, "raw SQL on a tenant child table outside a tenant handle: "+sql)
		return
	}
	if reason := childRawReason(tx, sql, children, want); reason != "" {
		refuseStatement(tx, reason)
	}
}

func childRawReason(tx *gorm.DB, sql string, children []tenantChildTable, want TenantID) string {
	if sqlComment.MatchString(sql) {
		return "raw SQL on a tenant child table with a comment: " + sql
	}
	masked, words := maskSQL(sql), maskWords(sql)
	if strings.Contains(words, ";") {
		return "raw SQL on a tenant child table with more than one statement: " + sql
	}
	if rawParameter.MatchString(words) {
		return "raw SQL on a tenant child table with a numbered or named parameter: " + sql
	}
	var bound []parentBinding
	if v, ok := tx.Get(tenantGuardParents); ok {
		bound, _ = v.([]parentBinding)
	}
	vars := tx.Statement.Vars
	g := guarded()
	for _, child := range children {
		if g.childInsert[child.table].MatchString(masked) {
			return "a raw insert into " + child.table + ": " + sql
		}
		if r := rawKeyUpdate(g, masked, words, child); r != "" {
			return r + ": " + sql
		}
		refs := g.tableRefs(masked, child.table)
		if g.bareNames(masked, child.table) != len(refs) {
			return fmt.Sprintf("raw SQL naming %s other than after FROM, JOIN or UPDATE: %s", child.table, sql)
		}
		var mine []parentBinding
		for _, b := range bound {
			if b.table == child.table {
				mine = append(mine, b)
			}
		}
		if len(mine) == 0 {
			return "raw SQL on " + child.table + " without the condition and parent ids it filters by (markParentIDs): " + sql
		}
		used, scoped := map[int]bool{}, map[int]bool{}
		for _, ref := range refs {
			conds, where, ok := whereConditions(words, ref)
			if !ok {
				return fmt.Sprintf("raw SQL reading %s without a WHERE that ANDs its bound condition at the top: %s", child.table, sql)
			}
			if scoped[where] {
				return fmt.Sprintf("raw SQL reading %s twice under one WHERE, which scopes only one of them: %s", child.table, sql)
			}
			scoped[where] = true
			found := false
			for _, c := range conds {
				text := normalizeCondition(masked[c[0]:c[1]])
				for i, b := range mine {
					if text != normalizeCondition(b.condition) {
						continue
					}
					first, n := placeholdersBefore(masked, c[0]), strings.Count(masked[c[0]:c[1]], "?")
					if first+n > len(vars) {
						return "raw SQL on " + child.table + " with fewer arguments than placeholders: " + sql
					}
					for _, v := range vars[first : first+n] {
						ids, isID := idValues(v)
						if !isID {
							return fmt.Sprintf("raw SQL on %s with %T at its bound condition, not a parent id: %s", child.table, v, sql)
						}
						for _, id := range ids {
							if !slices.ContainsFunc(b.ids, func(x uint) bool { return uint64(x) == id }) {
								return fmt.Sprintf("raw SQL on %s with %s.%s = %d, which the handle did not bind: %s", child.table, child.table, conditionKey(b.condition), id, sql)
							}
						}
					}
					used[i], found = true, true
				}
			}
			if !found {
				return fmt.Sprintf("raw SQL reading %s whose WHERE does not AND a bound condition at its top: %s", child.table, sql)
			}
		}
		for i, b := range mine {
			m := rawConditionForm.FindStringSubmatch(normalizeCondition(b.condition))
			key, isKey := tenantParentKey{}, false
			if m != nil && (m[1] == "" || m[1] == child.table) {
				key, isKey = child.key(m[2])
			}
			if !isKey {
				return fmt.Sprintf("a binding on %s of %q, which is not `<key> = ?` or `<key> IN ?` on a key column of %s itself", child.table, b.condition, child.table)
			}
			if !used[i] || len(b.ids) == 0 {
				continue
			}
			ids := make([]uint64, len(b.ids))
			for j, id := range b.ids {
				ids[j] = uint64(id)
			}
			if r := verifyParents(tx, child, key, ids, want); r != "" {
				return "raw SQL: " + r
			}
		}
	}
	return ""
}

// conditionKey is the column of a bound condition, for a refusal.
func conditionKey(condition string) string {
	if m := rawConditionForm.FindStringSubmatch(normalizeCondition(condition)); m != nil {
		return m[2]
	}
	return condition
}
