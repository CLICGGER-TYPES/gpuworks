package logstore

import (
	"fmt"
	"strings"
)

// A page without a text query is ordered by the time stamped on each line,
// newest first, (ts, id) descending. Every scope a page can have owns an
// index in exactly that order - (ts, id), (source, ts, id), (node, ts, id),
// (instance, ts, id) - so the window, the cursor and the order are one range
// on one index, and a page reads what it returns: no sort, and nothing
// outside the window. The statement has one shape whatever the day holds:
// one arm per scope value and cursor part, each an index range, merged by
// SQLite in (ts, id) order under one LIMIT. The index is named in the
// statement (INDEXED BY), so the plan is not the planner's choice.
//
// What a page reads beyond its rows: one line ahead in every arm, and the
// lines of the scope inside the window that a term no index holds turns down
// before the page is full (level; a source or node beside an instance scope;
// a source beside a node scope; an instance prefix, see instanceTerm). Those
// are bounded by the scope's lines in the window, not by the page.

// dayMS is the length of a partition's day.
const dayMS = 24 * 60 * 60 * 1000

// instanceIDLen is the length of an instance id as the server mints it
// (auth.NewUUID: 16 random bytes in lowercase hex).
const instanceIDLen = 32

// completeInstanceID reports whether s has the form of a whole instance id.
// The console's instance filter sends whole ids; a person typing sends the
// first characters of one.
func completeInstanceID(s string) bool {
	if len(s) != instanceIDLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// instanceTerm is the Filter.Instance predicate. A whole instance id is read
// by equality: agents stamp a line with the id the server gave the instance,
// so no stored value continues past one or differs from it in case, and
// equality is what lets the (instance, ts, id) index give the page its range
// and order. Anything else is a prefix, matched the way it always was (LIKE,
// which ignores ASCII case and which no index here serves): the console
// shows 8-character short ids, so a short id typed into the filter must find
// its instance. The escape keeps a user's % and _ literal.
func instanceTerm(instance string) (term string, arg any) {
	if completeInstanceID(instance) {
		return "m.instance = ?", instance
	}
	return `m.instance LIKE ? ESCAPE '\'`, likeEscape(instance) + "%"
}

// pageScope is the index a page's arms range on, and one leading equality
// per arm (none: a single arm over the (ts, id) index).
type pageScope struct {
	index  string // index name suffix
	term   string
	values []any
}

// pageScopeOf picks the scope by what the filter names, in a fixed order:
// whole instance ids, then the node, then the source, then the day itself.
// rest is the filter's other terms, applied to the lines each arm reads.
func pageScopeOf(f Filter) (scope pageScope, rest []string, restArgs []any) {
	instances := f.Instances
	if completeInstanceID(f.Instance) {
		instances = []string{f.Instance}
	}
	switch {
	case len(instances) > 0:
		scope = pageScope{index: "_inst", term: "m.instance = ?"}
		seen := make(map[string]bool, len(instances))
		for _, inst := range instances {
			// A repeated id is one arm: two would give each line twice.
			if !seen[inst] {
				seen[inst] = true
				scope.values = append(scope.values, inst)
			}
		}
	case f.Node != "":
		scope = pageScope{index: "_node", term: "m.node = ?", values: []any{f.Node}}
	case f.Source != "":
		scope = pageScope{index: "_src", term: "m.source = ?", values: []any{f.Source}}
	default:
		scope = pageScope{index: "_ts"}
	}
	if f.Instance != "" && scope.index != "_inst" {
		term, arg := instanceTerm(f.Instance)
		rest, restArgs = append(rest, term), append(restArgs, arg)
	}
	if f.Node != "" && scope.index != "_node" {
		rest, restArgs = append(rest, "m.node = ?"), append(restArgs, f.Node)
	}
	if f.Source != "" && scope.index != "_src" {
		rest, restArgs = append(rest, "m.source = ?"), append(restArgs, f.Source)
	}
	if f.Level != "" {
		rest = append(rest, levelTerm(f.Level))
	}
	return scope, rest, restArgs
}

// pageRange is one index range of a day in (ts, id) order: either the lines
// of one millisecond before a row (the cursor's own millisecond), or a span
// of time.
type pageRange struct {
	term string
	args []any
}

// pageRanges is the part of a day a page may read, newest first. The day's
// own first and last millisecond stand in for a bound the filter leaves
// open, so every arm is a closed range. A cursor inside that span splits it
// in two: the lines stamped with the cursor's millisecond that come before
// it by id, then everything older. Written as one comparison, (ts, id) <
// (?, ?), SQLite seeks on ts alone and passes every line of that
// millisecond again on every page.
func pageRanges(day string, f Filter) ([]pageRange, error) {
	lo, err := partitionStartMS(day)
	if err != nil {
		return nil, err
	}
	hi := lo + dayMS - 1
	if f.FromMS > lo {
		lo = f.FromMS
	}
	if f.ToMS > 0 && f.ToMS < hi {
		hi = f.ToMS
	}
	var out []pageRange
	if f.CursorTS > 0 && f.CursorTS <= hi {
		if f.CursorTS >= lo {
			out = append(out, pageRange{term: "m.ts = ? AND m.id < ?", args: []any{f.CursorTS, f.CursorID}})
		}
		hi = f.CursorTS - 1
	}
	if lo <= hi {
		out = append(out, pageRange{term: "m.ts >= ? AND m.ts <= ?", args: []any{lo, hi}})
	}
	return out, nil
}

// pageSQL is the statement for one day's part of a page without a text
// query; ok is false when the filter leaves nothing of the day to read.
func pageSQL(day string, f Filter, limit int) (query string, args []any, ok bool, err error) {
	ranges, err := pageRanges(day, f)
	if err != nil || len(ranges) == 0 {
		return "", nil, false, err
	}
	scope, rest, restArgs := pageScopeOf(f)
	table := partitionPrefix + day
	head := "SELECT " + rowSelect + " FROM " + table + " m INDEXED BY " + table + scope.index + " WHERE "
	values := scope.values
	if scope.term == "" {
		values = []any{nil} // one arm, no leading equality
	}
	arms := make([]string, 0, len(values)*len(ranges))
	for _, value := range values {
		for _, r := range ranges {
			terms := make([]string, 0, 2+len(rest))
			if scope.term != "" {
				terms = append(terms, scope.term)
				args = append(args, value)
			}
			terms = append(terms, r.term)
			args = append(args, r.args...)
			terms = append(terms, rest...)
			args = append(args, restArgs...)
			arms = append(arms, head+strings.Join(terms, " AND "))
		}
	}
	return fmt.Sprintf("%s ORDER BY ts DESC, id DESC LIMIT %d", strings.Join(arms, " UNION ALL "), limit), args, true, nil
}
