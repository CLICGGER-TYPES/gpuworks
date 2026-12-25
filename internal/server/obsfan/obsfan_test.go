package obsfan

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/logstore"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
)

// cluster is three members, each with its own logs.db and metrics.db. A
// member asks another through that member's own Answer, within the member
// route's bound, as the route would; a member in down does not answer.
type cluster struct {
	readers map[uint64]*Reader
	down    map[uint64]bool
	mu      sync.Mutex
	// largest is the largest answer any member gave.
	largest int
	asks    int
}

func (c *cluster) asked() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.asks
}

var names = map[uint64]string{1: "m1:9001", 2: "m2:9001", 3: "m3:9001"}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	c := &cluster{readers: map[uint64]*Reader{}, down: map[uint64]bool{}}
	for id := range names {
		dir := t.TempDir()
		logs, err := logstore.OpenSQLite(filepath.Join(dir, "logs.db"))
		if err != nil {
			t.Fatal(err)
		}
		metrics, err := tsdb.OpenSQLite(filepath.Join(dir, "metrics.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = logs.Close(); _ = metrics.Close() })
		self := id
		c.readers[id] = &Reader{
			Logs: logs, Metrics: metrics,
			Members: func(context.Context) ([]memberdata.Member, error) {
				out := make([]memberdata.Member, 0, len(names))
				for _, m := range []uint64{1, 2, 3} {
					out = append(out, memberdata.Member{ID: m, Name: names[m], Self: m == self})
				}
				return out, nil
			},
			Ask: func(ctx context.Context, m memberdata.Member, module string, question []byte) ([]byte, error) {
				c.mu.Lock()
				c.asks++
				down := c.down[m.ID]
				c.mu.Unlock()
				if down {
					return nil, errors.New("dial: connection refused")
				}
				if len(question) > memberdata.AnswerLimit {
					return nil, errors.New("question too large")
				}
				answer, err := c.readers[m.ID].Answer(ctx, module, question, memberdata.AnswerLimit)
				if err != nil {
					return nil, err
				}
				if len(answer) > memberdata.AnswerLimit {
					return nil, fmt.Errorf("an answer of %d bytes", len(answer))
				}
				c.mu.Lock()
				c.largest = max(c.largest, len(answer))
				c.mu.Unlock()
				return answer, nil
			},
		}
	}
	return c
}

// logLines writes n lines of instance inst from time from on, one per ms,
// on member.
func (c *cluster) logLines(t *testing.T, member uint64, inst string, from int64, n int, line string) {
	t.Helper()
	entries := make([]logstore.Entry, 0, n)
	for i := range n {
		entries = append(entries, logstore.Entry{Instance: inst, Node: "node-1", Level: "info", Source: logstore.SourceInstance, TimeMS: from + int64(i), Line: fmt.Sprintf("%s %d", line, from+int64(i))})
	}
	if err := c.readers[member].Logs.Append(entries); err != nil {
		t.Fatal(err)
	}
}

// page reads every page of a search on member, and the members each page
// named as not answering.
func (c *cluster) searchAll(t *testing.T, on uint64, f logstore.Filter) ([]Entry, [][]string) {
	t.Helper()
	var all []Entry
	var silent [][]string
	cursor := ""
	for range 1000 {
		res, err := c.readers[on].SearchLogs(t.Context(), f, cursor)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, res.Entries...)
		silent = append(silent, res.Unavailable)
		if res.Cursor == "" {
			return all, silent
		}
		cursor = res.Cursor
	}
	t.Fatal("the search did not end")
	return nil, nil
}

// GWKS-849: a member's page is in the order of the time stamped on each
// line, which is the order the merge across members takes them in. So
// whatever the page size, the pages of a search are every member's lines
// once, newest time first, each member's own lines in its own page order:
// with a node whose clock is behind, lines an agent sent late to the member
// that led then, and lines on one millisecond on two members.
func TestAMergedLogSearchIsInTimeOrderWhateverEachMemberStoredFirst(t *testing.T) {
	c := newCluster(t)
	inst := []string{"00000000000000000000000000000001", "00000000000000000000000000000002"}
	const t0 = 7_000_000
	c.logLines(t, 1, inst[0], t0+400, 60, "steady")
	c.logLines(t, 1, inst[1], t0+100, 60, "clock behind")
	c.logLines(t, 1, inst[0], t0, 40, "sent late")
	c.logLines(t, 2, inst[0], t0+430, 50, "after the leader changed")
	c.logLines(t, 2, inst[1], t0+20, 30, "sent late to the new leader")
	c.logLines(t, 3, inst[1], t0+430, 10, "same milliseconds, third member")
	c.logLines(t, 3, "another", t0+430, 10, "not asked for")

	for name, f := range map[string]logstore.Filter{
		"instances":    {Instances: inst},
		"one instance": {Instance: inst[1]},
		"node, window": {Node: "node-1", FromMS: t0 + 110, ToMS: t0 + 440},
	} {
		own := map[string][]logstore.Entry{}
		total := 0
		for id, name := range names {
			whole := f
			whole.Limit = logstore.MaxLimit
			res, err := c.readers[id].Logs.Search(whole)
			if err != nil {
				t.Fatal(err)
			}
			own[name], total = res.Entries, total+len(res.Entries)
		}
		for _, limit := range []int{1, 7, 100} {
			f.Limit = limit
			all, _ := c.searchAll(t, 2, f)
			if len(all) != total {
				t.Fatalf("%s, pages of %d: %d lines, the members hold %d", name, limit, len(all), total)
			}
			given := map[string][]logstore.Entry{}
			for i, e := range all {
				if i > 0 && e.TimeMS > all[i-1].TimeMS {
					t.Fatalf("%s, pages of %d: line %d (ts %d on %s) is newer than the line before it (ts %d)", name, limit, i, e.TimeMS, e.Member, all[i-1].TimeMS)
				}
				given[e.Member] = append(given[e.Member], e.Entry)
			}
			for member, lines := range own {
				if !slices.Equal(given[member], lines) {
					t.Fatalf("%s, pages of %d: the lines of %s are not its own page order (%d of %d)", name, limit, member, len(given[member]), len(lines))
				}
			}
		}
	}
}

// GWKS-797 b: lines received by an earlier leader stay on it. A search on
// the new leader reads every member's, newest first, each named with its
// member; the pages, each answer within the member route's 64 KiB, give
// every line once.
func TestALogSearchReadsTheLinesEveryMemberReceived(t *testing.T) {
	c := newCluster(t)
	long := strings.Repeat("x", 900)
	c.logLines(t, 1, "inst-a", 1_000_000, 300, "before the leader change "+long)
	c.logLines(t, 2, "inst-a", 1_000_300, 200, "after the leader change "+long)
	c.logLines(t, 3, "inst-b", 1_000_100, 50, "another instance")

	got, silent := c.searchAll(t, 2, logstore.Filter{Instance: "inst-a", Limit: 5000})
	if len(got) != 500 {
		t.Fatalf("lines = %d, want 500", len(got))
	}
	for i, e := range got {
		if want := int64(1_000_499 - i); e.TimeMS != want {
			t.Fatalf("line %d at %d, want %d", i, e.TimeMS, want)
		}
		want := names[2]
		if e.TimeMS < 1_000_300 {
			want = names[1]
		}
		if e.Member != want {
			t.Fatalf("line at %d named %q, want %q", e.TimeMS, e.Member, want)
		}
	}
	for _, s := range silent {
		if len(s) != 0 {
			t.Fatalf("a member was named silent: %v", s)
		}
	}
	if c.largest == 0 || c.largest > memberdata.AnswerLimit {
		t.Fatalf("largest answer %d", c.largest)
	}

	// The total counts every member's lines.
	res, err := c.readers[3].SearchLogs(t.Context(), logstore.Filter{Instance: "inst-a", Limit: 10, WithTotal: true}, "")
	if err != nil || res.Total != 500 || len(res.Entries) != 10 || !res.More || res.Cursor == "" {
		t.Fatalf("first page on member 3 = %d lines, total %d, more %v, %v", len(res.Entries), res.Total, res.More, err)
	}
}

// A member that does not answer is named and its lines are not passed off
// as none; its position stays in the cursor, and once it is back the next
// pages read on from there: every line once.
func TestALogSearchNamesASilentMemberAndResumesIt(t *testing.T) {
	c := newCluster(t)
	c.logLines(t, 1, "inst-a", 2_000_000, 120, "one")
	c.logLines(t, 2, "inst-a", 2_000_120, 120, "two")
	c.logLines(t, 3, "inst-a", 2_000_240, 120, "three")
	f := logstore.Filter{Instance: "inst-a", Limit: 50}

	first, err := c.readers[2].SearchLogs(t.Context(), f, "")
	if err != nil || len(first.Entries) != 50 || first.Partial {
		t.Fatalf("first page = %d %v %v", len(first.Entries), first.Coverage, err)
	}
	c.down[3] = true
	second, err := c.readers[2].SearchLogs(t.Context(), f, first.Cursor)
	if err != nil || !second.Partial || strings.Join(second.Unavailable, ",") != names[3] || second.Cursor == "" {
		t.Fatalf("page with member 3 down = %+v %v", second.Coverage, err)
	}
	for _, e := range second.Entries {
		if e.Member == names[3] {
			t.Fatal("a line of the silent member")
		}
	}
	c.down[3] = false
	seen := map[string]bool{}
	for _, e := range append(append([]Entry{}, first.Entries...), second.Entries...) {
		seen[e.Member+e.Line] = true
	}
	cursor := second.Cursor
	for cursor != "" {
		res, err := c.readers[2].SearchLogs(t.Context(), f, cursor)
		if err != nil || res.Partial {
			t.Fatalf("page after member 3 is back: %v %v", res.Coverage, err)
		}
		for _, e := range res.Entries {
			if seen[e.Member+e.Line] {
				t.Fatalf("%s given twice", e.Line)
			}
			seen[e.Member+e.Line] = true
		}
		cursor = res.Cursor
	}
	if len(seen) != 360 {
		t.Fatalf("lines = %d, want 360", len(seen))
	}
	if _, err := c.readers[2].SearchLogs(t.Context(), f, "not-a-cursor"); !errors.Is(err, ErrCursorInvalid) {
		t.Fatalf("a cursor no page gave = %v", err)
	}
}

// A single line larger than an answer comes cut, so the read moves on.
func TestALineLargerThanAnAnswerIsCut(t *testing.T) {
	c := newCluster(t)
	c.logLines(t, 1, "inst-a", 3_000_000, 1, strings.Repeat("y", 100<<10))
	c.logLines(t, 2, "inst-a", 3_000_001, 1, "small")
	got, _ := c.searchAll(t, 2, logstore.Filter{Instance: "inst-a", Limit: 100})
	if len(got) != 2 || got[1].Member != names[1] || len(got[1].Line) > lineKept+len("…") || !strings.HasSuffix(got[1].Line, "…") {
		t.Fatalf("lines = %d, last %d bytes", len(got), len(got[len(got)-1].Line))
	}
}

// The histogram adds every member's counts per bucket; a member that does
// not answer is named, its counts absent rather than zero.
func TestTheLogHistogramAddsEveryMembersCounts(t *testing.T) {
	c := newCluster(t)
	c.logLines(t, 1, "inst-a", 4_000_000, 30, "one")
	c.logLines(t, 2, "inst-a", 4_000_000, 20, "two")
	c.logLines(t, 3, "inst-a", 4_001_000, 5, "three")
	res, err := c.readers[2].HistogramLogs(t.Context(), logstore.Filter{Instance: "inst-a"}, 1000)
	if err != nil || res.Partial || len(res.Buckets) != 2 || res.Buckets[0].StartMS != 4_001_000 || res.Buckets[0].Counts["info"] != 5 || res.Buckets[1].Counts["info"] != 50 {
		t.Fatalf("histogram = %+v %v", res, err)
	}
	c.down[1] = true
	res, err = c.readers[2].HistogramLogs(t.Context(), logstore.Filter{Instance: "inst-a"}, 1000)
	if err != nil || !res.Partial || strings.Join(res.Unavailable, ",") != names[1] || res.Buckets[1].Counts["info"] != 20 {
		t.Fatalf("histogram with member 1 down = %+v %v", res, err)
	}
}

// Many buckets come in rounds, each within the bound, and add up the same.
func TestALargeHistogramComesInRounds(t *testing.T) {
	c := newCluster(t)
	entries := make([]logstore.Entry, 0, 6000)
	for i := range 6000 {
		entries = append(entries, logstore.Entry{Instance: "inst-a", Level: []string{"info", "warn", "error"}[i%3], Source: logstore.SourceInstance, TimeMS: 5_000_000 + int64(i)*1000, Line: "l"})
	}
	if err := c.readers[1].Logs.Append(entries); err != nil {
		t.Fatal(err)
	}
	asks := c.asked()
	res, err := c.readers[2].HistogramLogs(t.Context(), logstore.Filter{Instance: "inst-a"}, 1000)
	if err != nil || res.Partial || len(res.Buckets) != 6000 {
		t.Fatalf("buckets = %d %v %v", len(res.Buckets), res.Coverage, err)
	}
	if c.asked()-asks < 3 {
		t.Fatalf("asked %d times; the buckets fit one answer", c.asked()-asks)
	}
	for i, b := range res.Buckets {
		if b.StartMS != 5_000_000+int64(5999-i)*1000 || len(b.Counts) != 1 {
			t.Fatalf("bucket %d = %+v", i, b)
		}
	}
}

// A context window comes from the member the line was named with.
func TestAContextWindowComesFromTheMemberThatKeepsTheLine(t *testing.T) {
	c := newCluster(t)
	c.logLines(t, 1, "inst-a", 6_000_000, 20, "one")
	got, _ := c.searchAll(t, 2, logstore.Filter{Instance: "inst-a", Limit: 100})
	anchor := got[10]
	w, err := c.readers[2].ContextLogs(t.Context(), anchor.Member, LogAnchor{Instance: "inst-a", TS: anchor.TimeMS, ID: anchor.ID, Before: 3, After: 3})
	if err != nil || len(w.Entries) != 7 || w.MatchIndex != 3 || w.Entries[3].Line != anchor.Line || w.Entries[3].Member != names[1] || w.Partial {
		t.Fatalf("window = %+v %v", w, err)
	}
	c.down[1] = true
	w, err = c.readers[2].ContextLogs(t.Context(), anchor.Member, LogAnchor{Instance: "inst-a", TS: anchor.TimeMS, ID: anchor.ID, Before: 3, After: 3})
	if err != nil || len(w.Entries) != 0 || !w.Partial || strings.Join(w.Unavailable, ",") != names[1] || w.MatchIndex != -1 {
		t.Fatalf("window with its member down = %+v %v", w, err)
	}
}

// writeSamples writes metric samples of label set labels at times on member.
func (c *cluster) writeSamples(t *testing.T, member uint64, labels map[string]string, value func(int64) float64, times ...int64) {
	t.Helper()
	samples := make([]tsdb.Sample, 0, len(times))
	for _, ts := range times {
		samples = append(samples, tsdb.Sample{Metric: "gpu_util", Labels: labels, Value: value(ts), TimeMS: ts})
	}
	if err := c.readers[member].Metrics.WriteBatch(samples); err != nil {
		t.Fatal(err)
	}
}

func span(from, to, step int64) []int64 {
	var out []int64
	for ts := from; ts <= to; ts += step {
		out = append(out, ts)
	}
	return out
}

// GWKS-797 b: samples received by an earlier leader stay on it. A range
// query on the new leader reads every member's: one series per label set,
// continuous across the leader change; a member that does not answer is
// named and its stretch is a gap, never zeros.
func TestARangeQueryReadsTheSamplesEveryMemberReceived(t *testing.T) {
	c := newCluster(t)
	gpu := map[string]string{"node": "n1", "gpu": "0"}
	value := func(ts int64) float64 { return float64(ts / 1000) }
	c.writeSamples(t, 1, gpu, value, span(0, 59_000, 1000)...)
	c.writeSamples(t, 2, gpu, value, span(59_000, 119_000, 1000)...) // the change's step on both
	res, err := c.readers[2].QueryRange(t.Context(), "gpu_util", map[string]string{"node": "n1"}, 0, 119_000, 1000)
	if err != nil || res.Partial || len(res.Series) != 1 || len(res.Series[0].Points) != 120 {
		t.Fatalf("series = %+v %v", res, err)
	}
	for i, p := range res.Series[0].Points {
		if p.TimeMS != int64(i)*1000 || p.Value != float64(i) {
			t.Fatalf("point %d = %+v", i, p)
		}
	}
	c.down[1] = true
	res, err = c.readers[2].QueryRange(t.Context(), "gpu_util", map[string]string{"node": "n1"}, 0, 119_000, 1000)
	if err != nil || !res.Partial || strings.Join(res.Unavailable, ",") != names[1] || len(res.Series[0].Points) != 61 || res.Series[0].Points[0].TimeMS != 59_000 {
		t.Fatalf("series with member 1 down = %+v %v", res, err)
	}
}

// A range answer larger than the bound comes in rounds, each within it,
// sliced by time and, within one step, by series; the merged series are
// those of one store holding every sample.
func TestALargeRangeAnswerComesInRoundsAndMergesWhole(t *testing.T) {
	c := newCluster(t)
	whole, err := tsdb.OpenSQLite(filepath.Join(t.TempDir(), "whole.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = whole.Close() })
	var samples []tsdb.Sample
	for card := range 400 {
		labels := map[string]string{"node": fmt.Sprintf("node-%03d", card/8), "gpu": fmt.Sprint(card % 8)}
		for ts := int64(0); ts < 600_000; ts += 5000 {
			samples = append(samples, tsdb.Sample{Metric: "gpu_util", Labels: labels, Value: float64(card) + float64(ts)/1e6, TimeMS: ts})
		}
	}
	if err := c.readers[1].Metrics.WriteBatch(samples); err != nil {
		t.Fatal(err)
	}
	if err := whole.WriteBatch(samples); err != nil {
		t.Fatal(err)
	}
	asks := c.asked()
	res, err := c.readers[2].QueryRange(t.Context(), "gpu_util", nil, 0, 599_999, 5000)
	if err != nil || res.Partial {
		t.Fatalf("query = %v %v", res.Coverage, err)
	}
	if c.asked()-asks < 10 {
		t.Fatalf("asked %d times for %d samples", c.asked()-asks, len(samples))
	}
	want, err := whole.QueryRange("gpu_util", nil, 0, 599_999, 5000)
	if err != nil {
		t.Fatal(err)
	}
	if got, w := seriesText(res.Series), seriesText(want); got != w {
		t.Fatalf("merged series differ from one store's:\n got %.300s\nwant %.300s", got, w)
	}
}

func seriesText(series []tsdb.Series) string {
	lines := make([]string, 0, len(series))
	for _, s := range series {
		lines = append(lines, fmt.Sprint(labelKey(s.Labels), s.Points))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// On a single server every read is this server's, whole.
func TestASingleServerReadsItself(t *testing.T) {
	c := newCluster(t)
	r := c.readers[1]
	r.Members, r.Ask = nil, nil
	c.logLines(t, 1, "inst-a", 7_000_000, 5, "one")
	res, err := r.SearchLogs(t.Context(), logstore.Filter{Instance: "inst-a", Limit: 3, CursorTS: 7_000_004, CursorID: 5}, "")
	if err != nil || res.Partial || len(res.Entries) != 3 || res.Entries[0].TimeMS != 7_000_003 || res.Entries[0].Member != "" || !res.More {
		t.Fatalf("search = %+v %v", res, err)
	}
}
