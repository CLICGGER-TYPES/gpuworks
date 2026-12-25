package logstore

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The bound a plan cannot show is how many lines a statement reads. This
// file checks it on the file itself: a day table is written with one line to
// a table page, and before a page is asked for, the table page of every line
// that page has no business reading is destroyed. A statement that reads one
// of those lines gets SQLite's "database disk image is malformed" instead of
// a row.
//
// A line counts as read when its row is fetched from the table. An index
// entry passed over without fetching its row is not seen here; that the
// index range is closed on the scope and on both ends of time is the plan
// test's part (TestEveryPageStatementIsARangeOfItsScopeIndexInTimeOrder).

var lineMark = regexp.MustCompile(`#L(\d{6})#`)

// boundDay writes the fixture day: eight instances on two nodes, a line
// every 250 ms from 10:00 for 500 s (2,000 lines), one in five an agent line
// filed under no instance, levels mixed. Lines are stored out of time order
// (each instance's lines of a minute arrive together). Every line is padded
// past half a database page, so no two share a table page.
func boundDay(t *testing.T, path string) (stored []Entry) {
	t.Helper()
	s, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	pad := strings.Repeat("pad ", 750)
	var lines []Entry
	for i := range 2000 {
		e := Entry{Instance: wholeID(1 + i%8), Node: fmt.Sprintf("node-%d", 1+i%2), Source: SourceInstance,
			Level: []string{LevelInfo, LevelInfo, LevelInfo, LevelError}[i/8%4], TimeMS: start + int64(i)*250}
		if i%5 == 0 {
			e.Instance, e.Source = "", SourceAgent
		}
		if i%100 < 10 {
			e.TimeMS = start + int64(i-i%100)*250 // ten lines on one millisecond
		}
		lines = append(lines, e)
	}
	sort.SliceStable(lines, func(i, j int) bool {
		mi, mj := lines[i].TimeMS/60_000, lines[j].TimeMS/60_000
		if mi != mj {
			return mi < mj
		}
		return lines[i].Instance < lines[j].Instance
	})
	for i := range lines {
		lines[i].Line = fmt.Sprintf("#L%06d# %s", i+1, pad)
		lines[i].ID = int64(i + 1)
	}
	for at := 0; at < len(lines); at += 64 {
		if err := s.Append(lines[at:min(at+64, len(lines))]); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, _, err := s.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if wal, err := os.Stat(path + "-wal"); err == nil && wal.Size() > 0 {
		t.Fatalf("the fixture's lines are still in the write-ahead log (%d bytes)", wal.Size())
	}
	return lines
}

// destroyAllBut copies the fixture to a new file in which only the lines in
// keep can still be read from the table.
func destroyAllBut(t *testing.T, fixture string, keep map[int64]bool) string {
	t.Helper()
	raw, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	pageSize := int(binary.BigEndian.Uint16(raw[16:18]))
	destroyed := 0
	for at := 0; at+pageSize <= len(raw); at += pageSize {
		page := raw[at : at+pageSize]
		marks := lineMark.FindAllSubmatch(page, -1)
		if len(marks) == 0 {
			continue
		}
		if len(marks) != 1 || page[0] != 0x0d {
			t.Fatalf("page %d holds %d lines (page type %#x): the fixture needs one line to a table leaf", at/pageSize+1, len(marks), page[0])
		}
		id, _ := strconv.ParseInt(string(marks[0][1]), 10, 64)
		if !keep[id] {
			copy(page, bytes.Repeat([]byte{0}, pageSize))
			destroyed++
		}
	}
	if destroyed == 0 {
		t.Fatal("nothing was destroyed: the fixture checks nothing")
	}
	path := filepath.Join(t.TempDir(), "logs.db")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// arm is the lines one index range of a page statement holds, in the
// index's order, and the terms applied to a line after it is read.
type arm struct {
	lines []Entry
	keeps func(Entry) bool
}

// mayRead is what a page of limit lines may read from its arms, and the page
// itself: an arm's line is read when the merge needs that arm's next line,
// so beyond the page's own lines each arm is read one line ahead, and past
// the lines a term turned down on the way. Nothing else.
func mayRead(arms []arm, limit int) (read map[int64]bool, page []Entry) {
	read = map[int64]bool{}
	next := make([]int, len(arms)) // the arm's line the merge holds
	advance := func(i, from int) {
		for next[i] = from; next[i] < len(arms[i].lines); next[i]++ {
			e := arms[i].lines[next[i]]
			read[e.ID] = true
			if arms[i].keeps == nil || arms[i].keeps(e) {
				return
			}
		}
	}
	for i := range arms {
		advance(i, 0)
	}
	for len(page) < limit {
		first := -1
		for i := range arms {
			if next[i] < len(arms[i].lines) && (first < 0 || before(arms[i].lines[next[i]], arms[first].lines[next[first]])) {
				first = i
			}
		}
		if first < 0 {
			break
		}
		page = append(page, arms[first].lines[next[first]])
		if len(page) < limit {
			advance(first, next[first]+1)
		}
	}
	return read, page
}

// armsOf is the arms the filter's page statement has over the stored lines:
// one per scope value, and with a cursor two, the cursor's millisecond and
// the time before it.
func armsOf(stored []Entry, f Filter) []arm {
	ordered := append([]Entry(nil), stored...)
	sort.Slice(ordered, func(i, j int) bool { return before(ordered[i], ordered[j]) })
	type span struct{ in func(Entry) bool }
	lo, hi := f.FromMS, f.ToMS
	if hi == 0 {
		hi = 1 << 62
	}
	var spans []span
	if f.CursorTS > 0 && f.CursorTS <= hi {
		ts, id := f.CursorTS, f.CursorID
		if ts >= lo {
			spans = append(spans, span{func(e Entry) bool { return e.TimeMS == ts && e.ID < id }})
		}
		hi = ts - 1
	}
	top := hi
	spans = append(spans, span{func(e Entry) bool { return e.TimeMS >= lo && e.TimeMS <= top }})

	scope := Filter{}
	var scopes []Filter
	switch {
	case len(f.Instances) > 0:
		for _, inst := range f.Instances {
			scopes = append(scopes, Filter{Instance: inst})
		}
	case completeInstanceID(f.Instance):
		scopes = []Filter{{Instance: f.Instance}}
	case f.Node != "":
		scopes = []Filter{{Node: f.Node}}
	case f.Source != "":
		scopes = []Filter{{Source: f.Source}}
	default:
		scopes = []Filter{scope}
	}
	rest := f
	rest.FromMS, rest.ToMS, rest.Instances = 0, 0, nil
	var arms []arm
	for _, sc := range scopes {
		for _, sp := range spans {
			a := arm{keeps: func(e Entry) bool { return selects(rest, e) }}
			for _, e := range ordered {
				if selects(sc, e) && sp.in(e) {
					a.lines = append(a.lines, e)
				}
			}
			arms = append(arms, a)
		}
	}
	return arms
}

// GWKS-849: a page reads its own lines and one line ahead in each arm of its
// statement, wherever the window lies in the day and wherever the cursor
// stands in it, and no line outside the window. Each case destroys every
// other line of the day and then reads the page.
func TestAPageReadsNoLineItDoesNotNeed(t *testing.T) {
	fixture := filepath.Join(t.TempDir(), "logs.db")
	stored := boundDay(t, fixture)
	start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	eight := make([]string, 0, 8)
	for i := range 8 {
		eight = append(eight, wholeID(i+1))
	}
	// A window in the middle of the day's lines, with 800 of them.
	from, to := start+150_000, start+350_000-1
	cases := map[string]Filter{
		"eight instances, window":                    {Instances: eight, FromMS: from, ToMS: to},
		"eight instances, window, cursor":            {Instances: eight, FromMS: from, ToMS: to, CursorTS: start + 300_000, CursorID: 1 << 40},
		"eight instances, cursor on a shared ms":     {Instances: eight, FromMS: from, ToMS: to, CursorID: -1},
		"eight instances, whole day":                 {Instances: eight},
		"eight instances, window at the day's start": {Instances: eight, ToMS: start + 20_000},
		"one instance, window":                       {Instance: wholeID(3), FromMS: from, ToMS: to},
		"node, window":                               {Node: "node-2", FromMS: from, ToMS: to},
		"source, window":                             {Source: SourceAgent, FromMS: from, ToMS: to},
		"day, window":                                {FromMS: from, ToMS: to},
		"day, window, cursor":                        {FromMS: from, ToMS: to, CursorTS: start + 250_000, CursorID: 1 << 40},
		// Terms no index holds: the page also reads the lines they turn down.
		"eight instances, errors, window": {Instances: eight, Level: LevelError, FromMS: from, ToMS: to},
		"node, source, window":            {Node: "node-1", Source: SourceAgent, FromMS: from, ToMS: to},
	}
	const pageSize = 20
	for name, f := range cases {
		t.Run(name, func(t *testing.T) {
			if f.CursorID == -1 { // a cursor inside a run of lines on one millisecond
				var run []Entry
				for _, e := range stored {
					if e.TimeMS == start+1000*250 && selects(Filter{Instances: f.Instances}, e) {
						run = append(run, e)
					}
				}
				sort.Slice(run, func(i, j int) bool { return before(run[i], run[j]) })
				if len(run) < 6 {
					t.Fatalf("%d lines on the shared millisecond", len(run))
				}
				f.CursorTS, f.CursorID = run[2].TimeMS, run[2].ID
			}
			arms := armsOf(stored, f)
			keep, want := mayRead(arms, pageSize+1) // the store asks for one line more, to say whether more follow
			if len(want) != pageSize+1 {
				t.Fatalf("the fixture holds %d lines for this page", len(want))
			}
			inWindow := 0
			for _, a := range arms {
				inWindow += len(a.lines)
			}
			if len(keep) > pageSize+1+len(arms) && f.Level == "" && !(f.Node != "" && f.Source != "") {
				t.Fatalf("the page may read %d lines, more than its %d and one ahead in %d arms", len(keep), pageSize+1, len(arms))
			}
			if inWindow < len(keep)+10 {
				t.Fatalf("the window holds %d of the scope's lines and the page may read %d: none left to destroy inside it", inWindow, len(keep))
			}
			store, err := OpenSQLite(destroyAllBut(t, fixture, keep))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			f.Limit = pageSize
			res, err := store.Search(f)
			if err != nil {
				t.Fatalf("the page read a line it does not need: %v", err)
			}
			if !res.Truncated {
				t.Fatal("the page does not say more lines follow")
			}
			sameLines(t, "page", stripLines(res.Entries), stripLines(want[:pageSize]))

			// The fixture does catch a statement that reads more: the one
			// this replaced, which took the scope's window and sorted it.
			if len(f.Instances) > 0 && f.Level == "" {
				s := store.(*sqliteStore)
				marks := strings.TrimSuffix(strings.Repeat("?,", len(f.Instances)), ",")
				args := []any{}
				for _, inst := range f.Instances {
					args = append(args, inst)
				}
				lo, hi := f.FromMS, f.ToMS
				if hi == 0 {
					hi = 1 << 62
				}
				_, err := scanEntries(s.reader.Query("SELECT "+rowSelect+" FROM logs_20260301 m WHERE m.instance IN ("+marks+
					") AND m.ts >= ? AND m.ts <= ? ORDER BY m.id DESC LIMIT 21", append(args, lo, hi)...))
				if err == nil || !strings.Contains(err.Error(), "malformed") {
					t.Fatalf("the statement that sorts the window read the fixture without an error (%v)", err)
				}
			}
		})
	}
}

// stripLines drops the padded text, which only makes failures unreadable.
func stripLines(entries []Entry) []Entry {
	out := make([]Entry, len(entries))
	for i, e := range entries {
		e.Line = lineMark.FindString(e.Line)
		out[i] = e
	}
	return out
}
