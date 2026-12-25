package logstore

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"
)

// wholeID is an instance id of the form the server mints.
func wholeID(n int) string { return fmt.Sprintf("%032x", n) }

// skewedDays fills a store the way a fleet does, not in time order: steady
// lines from three nodes, one of them with its clock three minutes behind;
// bursts of lines stamped with one millisecond; a backlog an agent sends
// after a reconnect, twenty minutes late (ADR 0064), some of it on
// milliseconds other lines already hold; lines either side of midnight in
// one batch; and a late batch for the day before, stored after the next
// day's lines. Agent, node and server lines stand beside instance lines.
func skewedDays(t *testing.T, s Store) {
	t.Helper()
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	noon := day + 12*3600_000
	levels := []string{LevelInfo, LevelInfo, LevelWarn, LevelError, "", LevelDebug, LevelFatal}
	nodes := []string{"node-1", "node-2", "node-3"}
	var batch []Entry
	flush := func() {
		t.Helper()
		if len(batch) == 0 {
			return
		}
		if err := s.Append(batch); err != nil {
			t.Fatal(err)
		}
		batch = nil
	}
	n := 0
	add := func(instance int, ts int64, source string) {
		n++
		e := Entry{Node: nodes[instance%3], Level: levels[n%len(levels)], Source: source, TimeMS: ts, Line: fmt.Sprintf("line %d of %d", n, instance)}
		if e.Node == "node-2" {
			e.TimeMS -= 180_000 // this node's clock is behind
		}
		switch source {
		case SourceInstance:
			e.Instance = wholeID(instance)
		case SourceServer:
			e.Node = ""
		}
		if n%50 == 0 {
			e.Line = "CUDA out of memory " + e.Line
		}
		batch = append(batch, e)
		if len(batch) == 64 {
			flush()
		}
	}
	for i := range 600 {
		add(1+i%6, noon+int64(i)*37, SourceInstance)
		if i%9 == 0 {
			add(i, noon+int64(i)*37, []string{SourceAgent, SourceNode, SourceServer}[i%3])
		}
	}
	for i := range 40 { // one millisecond, three instances
		add(1+i%3, noon+5_000, SourceInstance)
	}
	for range 30 { // one millisecond, one instance
		add(4, noon+9_001, SourceInstance)
	}
	flush()
	for i := range 80 { // the backlog of a reconnect
		add(1+i%2, noon-20*60_000+int64(i/2)*37, SourceInstance)
	}
	for i := range 20 {
		add(3, noon+int64(i)*37, SourceInstance) // milliseconds already held
	}
	midnight := day + 24*3600_000
	for i := range 60 { // either side of midnight, one batch
		add(1+i%6, midnight-30+int64(i), SourceInstance)
	}
	flush()
	for i := range 120 {
		add(1+i%6, midnight+3600_000+int64(i)*11, SourceInstance)
	}
	flush()
	for i := range 40 { // late lines for the day before
		add(1+i%6, midnight-3600_000+int64(i)*5, SourceInstance)
	}
	// Ids that are not whole: a short one, and one that goes on past a
	// whole id.
	batch = append(batch,
		Entry{Instance: "ABCD1234", Node: "node-1", Level: LevelInfo, Source: SourceInstance, TimeMS: noon + 77, Line: "short id"},
		Entry{Instance: wholeID(1) + "-sidecar", Node: "node-1", Level: LevelInfo, Source: SourceInstance, TimeMS: noon + 78, Line: "longer id"})
	flush()
}

// storedLines reads every line of every day straight from the tables.
func storedLines(t *testing.T, s *sqliteStore) []Entry {
	t.Helper()
	days, err := listPartitions(s.reader)
	if err != nil {
		t.Fatal(err)
	}
	var all []Entry
	for _, day := range days {
		rows, err := scanEntries(s.reader.Query("SELECT " + rowSelect + " FROM " + partitionPrefix + day + " m"))
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, rows...)
	}
	return all
}

// selects is the filter's meaning, written without SQL.
func selects(f Filter, e Entry) bool {
	if f.Instance != "" {
		if completeInstanceID(f.Instance) {
			if e.Instance != f.Instance {
				return false
			}
		} else if !strings.HasPrefix(strings.ToLower(e.Instance), strings.ToLower(f.Instance)) {
			return false
		}
	}
	if len(f.Instances) > 0 {
		found := false
		for _, inst := range f.Instances {
			found = found || inst == e.Instance
		}
		if !found {
			return false
		}
	}
	if f.Node != "" && e.Node != f.Node {
		return false
	}
	if f.Source != "" && e.Source != f.Source {
		return false
	}
	if f.Level != "" {
		if rank, known := levelRank[e.Level]; !known || rank < rankOf(f.Level) {
			return false
		}
	}
	if f.FromMS > 0 && e.TimeMS < f.FromMS {
		return false
	}
	if f.ToMS > 0 && e.TimeMS > f.ToMS {
		return false
	}
	return true
}

// before says a comes before b on a page: newer time first, and within a
// millisecond (which is within a day's table) the later row first.
func before(a, b Entry) bool {
	if a.TimeMS != b.TimeMS {
		return a.TimeMS > b.TimeMS
	}
	return a.ID > b.ID
}

// byTime is the lines the filter selects, in page order.
func byTime(all []Entry, f Filter) []Entry {
	var out []Entry
	for _, e := range all {
		if selects(f, e) {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return before(out[i], out[j]) })
	return out
}

// walk pages through the filter with the last line of each page as the next
// page's cursor, as every caller does.
func walk(t *testing.T, s Store, f Filter, pageSize int) []Entry {
	t.Helper()
	f.Limit = pageSize
	var all []Entry
	for range 100_000 {
		page, err := s.Search(f)
		if err != nil {
			t.Fatalf("%+v: %v", f, err)
		}
		all = append(all, page.Entries...)
		if !page.Truncated {
			return all
		}
		if len(page.Entries) != pageSize {
			t.Fatalf("%+v: a page of %d lines says more follow", f, len(page.Entries))
		}
		last := page.Entries[len(page.Entries)-1]
		f.CursorTS, f.CursorID = last.TimeMS, last.ID
	}
	t.Fatalf("%+v: the walk did not end", f)
	return nil
}

func sameLines(t *testing.T, what string, got, want []Entry) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d lines, want %d", what, len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: line %d is (ts %d, id %d, %s), want (ts %d, id %d, %s)", what, i,
				got[i].TimeMS, got[i].ID, got[i].Instance, want[i].TimeMS, want[i].ID, want[i].Instance)
		}
	}
}

// scopedFilters is every scope a page has, with and without the terms no
// index holds, over the two days of skewedDays.
func scopedFilters() map[string]Filter {
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	noon := day + 12*3600_000
	six := []string{wholeID(1), wholeID(2), wholeID(3), wholeID(4), wholeID(5), wholeID(6)}
	return map[string]Filter{
		"everything":                        {},
		"source":                            {Source: SourceInstance},
		"rare source":                       {Source: SourceAgent},
		"level":                             {Level: LevelWarn},
		"node":                              {Node: "node-2"},
		"node and source":                   {Node: "node-1", Source: SourceInstance},
		"node, level, window":               {Node: "node-3", Level: LevelError, FromMS: noon, ToMS: noon + 10_000},
		"one instance":                      {Instance: wholeID(4)},
		"one instance, source and level":    {Instance: wholeID(1), Source: SourceInstance, Level: LevelInfo},
		"instance prefix":                   {Instance: "0000000000000000000000000000000"},
		"short id in another case":          {Instance: "abcd"},
		"instances":                         {Instances: six},
		"instances named twice":             {Instances: []string{wholeID(2), wholeID(5), wholeID(2)}},
		"instances and a window":            {Instances: six, FromMS: noon + 4_000, ToMS: noon + 9_500},
		"instances from":                    {Instances: six[:3], FromMS: noon + 5_000},
		"instances to":                      {Instances: six[:3], ToMS: noon + 5_000},
		"instances, node, source and level": {Instances: six, Node: "node-2", Source: SourceInstance, Level: LevelWarn},
		"window on one millisecond":         {FromMS: noon + 5_000, ToMS: noon + 5_000},
		"window across midnight":            {Source: SourceInstance, FromMS: day + 24*3600_000 - 20, ToMS: day + 24*3600_000 + 20},
		"window before every line":          {Instances: six, FromMS: 1, ToMS: day - 1},
	}
}

// GWKS-849: whatever the page size, the pages of a filter put end to end are
// one whole read of it, and both are the selected lines in the order of the
// time stamped on them: lines stored late, lines of a node whose clock is
// off and lines sharing a millisecond included, across the day tables.
func TestPagesPutEndToEndAreOneWholeReadInTimeOrder(t *testing.T) {
	s := newStore(t).(*sqliteStore)
	skewedDays(t, s)
	stored := storedLines(t, s)
	for name, f := range scopedFilters() {
		want := byTime(stored, f)
		if name != "window before every line" && len(want) == 0 {
			t.Fatalf("%s: the fixture holds no such line", name)
		}
		whole := f
		whole.Limit = MaxLimit
		res, err := s.Search(whole)
		if err != nil || res.Truncated {
			t.Fatalf("%s: whole read: truncated %v, %v", name, res.Truncated, err)
		}
		sameLines(t, name+": one whole read", res.Entries, want)
		for _, pageSize := range []int{1, 7, 200} {
			sameLines(t, fmt.Sprintf("%s: pages of %d", name, pageSize), walk(t, s, f, pageSize), want)
		}
	}
}

// A cursor is one line's time and row, and stays one after the order
// changed: a client that got its cursor from a page in the earlier order
// (by row, the order lines were stored in) reads on from that line in time
// order, without an error. Every line of the fixture is tried as a cursor.
func TestACursorFromAPageInTheEarlierOrderReadsOnByTime(t *testing.T) {
	s := newStore(t).(*sqliteStore)
	skewedDays(t, s)
	stored := storedLines(t, s)
	six := []string{wholeID(1), wholeID(2), wholeID(3), wholeID(4), wholeID(5), wholeID(6)}
	for name, f := range map[string]Filter{"everything": {}, "instances": {Instances: six}, "node": {Node: "node-2", Source: SourceInstance}} {
		selected := byTime(stored, f)
		// The earlier order: newest day first, then by row.
		earlier := append([]Entry(nil), selected...)
		sort.SliceStable(earlier, func(i, j int) bool {
			di, dj := partitionDay(earlier[i].TimeMS), partitionDay(earlier[j].TimeMS)
			if di != dj {
				return di > dj
			}
			return earlier[i].ID > earlier[j].ID
		})
		for at := 0; at < len(earlier); at += 13 {
			cursor := earlier[at]
			var want []Entry
			for _, e := range selected {
				if before(cursor, e) {
					want = append(want, e)
				}
			}
			f.CursorTS, f.CursorID, f.Limit = cursor.TimeMS, cursor.ID, MaxLimit
			res, err := s.Search(f)
			if err != nil {
				t.Fatalf("%s: cursor (%d, %d): %v", name, cursor.TimeMS, cursor.ID, err)
			}
			sameLines(t, fmt.Sprintf("%s: after cursor (%d, %d)", name, cursor.TimeMS, cursor.ID), res.Entries, want)
		}
	}
}

// A text search keeps the order its index gives: by row within a day, days
// newest first. Its pages are still one whole read, and a count with a
// cursor is what the pages after the cursor hold, in either order.
func TestATextSearchPagesByRowAndCountsMatchThePages(t *testing.T) {
	s := newStore(t).(*sqliteStore)
	skewedDays(t, s)
	f := Filter{Query: "CUDA", Source: SourceInstance}
	whole := f
	whole.Limit = MaxLimit
	res, err := s.Search(whole)
	if err != nil || len(res.Entries) < 10 {
		t.Fatalf("whole read: %d lines, %v", len(res.Entries), err)
	}
	byRow := sort.SliceIsSorted(res.Entries, func(i, j int) bool {
		di, dj := partitionDay(res.Entries[i].TimeMS), partitionDay(res.Entries[j].TimeMS)
		if di != dj {
			return di > dj
		}
		return res.Entries[i].ID > res.Entries[j].ID
	})
	if !byRow {
		t.Fatal("a text search's page is not by row within a day")
	}
	sameLines(t, "text search pages of 3", walk(t, s, f, 3), res.Entries)

	for name, f := range map[string]Filter{"text": f, "by time": {Node: "node-2"}} {
		all := walk(t, s, f, MaxLimit)
		cursor := all[len(all)/3]
		f.CursorTS, f.CursorID, f.Limit, f.WithTotal = cursor.TimeMS, cursor.ID, MaxLimit, true
		res, err := s.Search(f)
		if err != nil {
			t.Fatal(err)
		}
		if want := len(all) - len(all)/3 - 1; len(res.Entries) != want || res.Total != int64(want) {
			t.Fatalf("%s: after the cursor %d lines and a total of %d, want %d", name, len(res.Entries), res.Total, want)
		}
	}
}

// A whole instance id is read by equality, a shorter one as a prefix in any
// case: the console sends whole ids, a person types the short id it shows.
func TestAWholeInstanceIDIsReadByEqualityAShorterOneAsAPrefix(t *testing.T) {
	s := newStore(t).(*sqliteStore)
	skewedDays(t, s)
	count := func(f Filter) (n, longer int) {
		f.Limit = MaxLimit
		res, err := s.Search(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range res.Entries {
			if e.Instance == wholeID(1)+"-sidecar" {
				longer++
			}
		}
		return len(res.Entries), longer
	}
	whole, longer := count(Filter{Instance: wholeID(1)})
	if whole == 0 || longer != 0 {
		t.Fatalf("a whole id gave %d lines, %d of a longer id", whole, longer)
	}
	// One character short of whole: the prefix, which the longer id has too.
	prefix, longer := count(Filter{Instance: wholeID(1)[:31]})
	if prefix < whole+1 || longer != 1 {
		t.Fatalf("a prefix gave %d lines (%d of the longer id), the whole id %d", prefix, longer, whole)
	}
	if n, _ := count(Filter{Instance: "abcd1234"}); n != 1 {
		t.Fatalf("a short id typed in lower case found %d lines, want the one stored as ABCD1234", n)
	}
	// The same meaning wherever the filter is compiled: a count and a
	// histogram select what the page does.
	res, err := s.Search(Filter{Instance: wholeID(1), WithTotal: true, Limit: 1})
	if err != nil || res.Total != int64(whole) {
		t.Fatalf("total %d, want %d (%v)", res.Total, whole, err)
	}
	buckets, err := s.Histogram(Filter{Instance: wholeID(1)}, 24*3600_000)
	if err != nil {
		t.Fatal(err)
	}
	var counted int64
	for _, b := range buckets {
		for _, n := range b.Counts {
			counted += n
		}
	}
	if counted != int64(whole) {
		t.Fatalf("histogram counts %d lines, want %d", counted, whole)
	}
}
