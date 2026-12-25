package logstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// statementLog is a database handle that keeps every statement read through
// it: what a page really runs, not what a test believes it runs.
type statementLog struct {
	path  string
	inner driver.Driver
	mu    sync.Mutex
	ran   []ranStatement
}

type ranStatement struct {
	query string
	args  []any
}

func (l *statementLog) Connect(context.Context) (driver.Conn, error) {
	conn, err := l.inner.Open(l.path)
	if err != nil {
		return nil, err
	}
	return &loggedConn{Conn: conn, log: l}, nil
}

func (l *statementLog) Driver() driver.Driver { return l.inner }

func (l *statementLog) take() []ranStatement {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.ran
	l.ran = nil
	return out
}

type loggedConn struct {
	driver.Conn
	log *statementLog
}

func (c *loggedConn) QueryContext(ctx context.Context, query string, named []driver.NamedValue) (driver.Rows, error) {
	args := make([]any, 0, len(named))
	for _, a := range named {
		args = append(args, a.Value)
	}
	c.log.mu.Lock()
	c.log.ran = append(c.log.ran, ranStatement{query: query, args: args})
	c.log.mu.Unlock()
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, named)
}

// Prepare would let a statement run unseen; the store reads with Query.
func (c *loggedConn) Prepare(query string) (driver.Stmt, error) {
	return nil, fmt.Errorf("statement prepared outside the log: %s", query)
}

// logStatements makes the store read through a statementLog.
func logStatements(t *testing.T, s *sqliteStore, path string) *statementLog {
	t.Helper()
	log := &statementLog{path: path, inner: s.reader.Driver()}
	if err := s.reader.Close(); err != nil {
		t.Fatal(err)
	}
	s.reader = sql.OpenDB(log)
	return log
}

// A search arm of a page plan: the index and the range read on it.
var planSearch = regexp.MustCompile(`^SEARCH m USING INDEX (logs_\d{8})(_\w+) \((.*)\)$`)

// checkPagePlan holds a page statement's plan to the cost a page may have:
// every table access is a range of the scope's (scope, ts, id) index, closed
// on the scope and at both ends of time, in the index's own order. A SCAN
// reads a day whatever the window; a TEMP B-TREE sorts what was read, so the
// read cannot stop at the page.
func checkPagePlan(t *testing.T, what string, plan []string, index, scope string) (cursorRanges int) {
	t.Helper()
	searches := 0
	for _, detail := range plan {
		if strings.HasPrefix(detail, "SCAN") || strings.Contains(detail, "TEMP B-TREE") {
			t.Fatalf("%s: %q in the plan:\n%s", what, detail, strings.Join(plan, "\n"))
		}
		if !strings.HasPrefix(detail, "SEARCH") {
			continue // MERGE (UNION ALL), LEFT, RIGHT
		}
		searches++
		m := planSearch.FindStringSubmatch(detail)
		if m == nil || m[2] != index {
			t.Fatalf("%s: %q is not a search of the %s index", what, detail, index)
		}
		span := strings.TrimPrefix(m[3], scope)
		switch span {
		case "ts>? AND ts<?":
		case "ts=? AND id<?":
			cursorRanges++
		default:
			t.Fatalf("%s: %q is not a range on %q and both ends of time", what, detail, scope)
		}
	}
	if searches == 0 {
		t.Fatalf("%s: no search in the plan:\n%s", what, strings.Join(plan, "\n"))
	}
	return cursorRanges
}

// GWKS-849: the cost of a page, for every scope, window and cursor. Each
// statement the search runs is taken from the connection and explained. The
// statement the merged stream of several instances ran before sorted the
// day's whole match set on every page (USE TEMP B-TREE FOR ORDER BY).
//
// A cursor inside the window is a range of its own on the cursor's
// millisecond (ts=? AND id<?), one per scope value: as a single comparison
// on (ts, id) SQLite seeks on ts alone, and every page then passes the lines
// of that millisecond that the pages before it gave (measured: 265 ms a page
// behind 300,000 lines stamped with one millisecond).
//
// What the plan cannot bound, and this test says so by leaving it out of the
// range: a term no index holds (level; source or node beside an instance; an
// instance prefix) turns lines down after they are read, so such a page
// reads the scope's lines in the window until it is full.
func TestEveryPageStatementIsARangeOfItsScopeIndexInTimeOrder(t *testing.T) {
	path := t.TempDir() + "/logs.db"
	store, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	s := store.(*sqliteStore)
	skewedDays(t, s)
	log := logStatements(t, s, path)

	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	noon := day + 12*3600_000
	sixtyFour := make([]string, 0, MaxInstances)
	for i := range MaxInstances {
		sixtyFour = append(sixtyFour, wholeID(i+1))
	}
	type scoped struct {
		filter       Filter
		index, scope string
	}
	scopes := map[string]scoped{
		"day":                     {Filter{}, "_ts", ""},
		"day, level":              {Filter{Level: LevelError}, "_ts", ""},
		"day, instance prefix":    {Filter{Instance: "0000"}, "_ts", ""},
		"source":                  {Filter{Source: SourceInstance}, "_src", "source=? AND "},
		"source, instance prefix": {Filter{Source: SourceInstance, Instance: "abcd"}, "_src", "source=? AND "},
		"node":                    {Filter{Node: "node-2"}, "_node", "node=? AND "},
		"node, source, level":     {Filter{Node: "node-2", Source: SourceInstance, Level: LevelWarn}, "_node", "node=? AND "},
		"one instance":            {Filter{Instance: wholeID(4)}, "_inst", "instance=? AND "},
		"one instance, source":    {Filter{Instance: wholeID(4), Source: SourceInstance}, "_inst", "instance=? AND "},
		"two instances":           {Filter{Instances: []string{wholeID(1), wholeID(2)}}, "_inst", "instance=? AND "},
		"64 instances":            {Filter{Instances: sixtyFour}, "_inst", "instance=? AND "},
		"64 instances, the lot":   {Filter{Instances: sixtyFour, Node: "node-1", Source: SourceInstance, Level: LevelInfo}, "_inst", "instance=? AND "},
	}
	windows := map[string][2]int64{
		"no window":     {0, 0},
		"from":          {noon, 0},
		"to":            {0, noon + 9_000},
		"from and to":   {noon + 4_000, noon + 9_500},
		"both days":     {noon, day + 25*3600_000},
		"a millisecond": {noon + 5_000, noon + 5_000},
	}
	cursors := map[string][2]int64{
		"first page":                  {0, 0},
		"cursor":                      {noon + 5_000, 700},
		"cursor in the next day":      {day + 25*3600_000, 3},
		"cursor newer than every day": {day + 72*3600_000, 1},
	}
	statements := 0
	for scopeName, sc := range scopes {
		for windowName, w := range windows {
			for cursorName, c := range cursors {
				what := scopeName + ", " + windowName + ", " + cursorName
				f := sc.filter
				f.FromMS, f.ToMS, f.CursorTS, f.CursorID, f.Limit = w[0], w[1], c[0], c[1], 200
				log.take()
				if _, err := s.Search(f); err != nil {
					t.Fatalf("%s: %v", what, err)
				}
				for _, ran := range log.take() {
					if strings.Contains(ran.query, "sqlite_master") {
						continue // the list of day tables
					}
					statements++
					cursorRanges := checkPagePlan(t, what, planDetails(t, s.writer, ran.query, ran.args), sc.index, sc.scope)
					// Every window here holds the first cursor's millisecond.
					values := max(1, len(f.Instances))
					if cursorName == "cursor" && strings.Contains(ran.query, "logs_20260301") && cursorRanges != values {
						t.Fatalf("%s: %d ranges on the cursor's millisecond, want %d", what, cursorRanges, values)
					}
				}
			}
		}
	}
	// Two day tables, so most searches run two statements.
	if want := len(scopes) * len(windows) * len(cursors); statements < want {
		t.Fatalf("%d page statements explained, want at least %d", statements, want)
	}
}
