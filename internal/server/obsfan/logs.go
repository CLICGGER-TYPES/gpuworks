package obsfan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/logstore"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/obsreplica"
)

// Entry is a log line and the member that keeps it. Its ID is a row of
// that member's logs.db: an entry is named by the pair.
type Entry struct {
	logstore.Entry
	// Member names the member (memberdata.Member.Name); empty on a single
	// server.
	Member string
}

// SearchResult is a page of a log search across the members, newest first.
type SearchResult struct {
	memberdata.Coverage
	Entries []Entry
	// More says a member that answered holds lines behind the page.
	More bool
	// Cursor is where the next page starts (memberdata.Cursor.Encode);
	// empty when there is no next page to ask for.
	Cursor      string
	Total       int64
	TotalCapped bool
}

// logPosition is a member's position in its log: logstore's keyset cursor,
// the time and row of the last line a page took.
type logPosition struct {
	TS int64 `json:"ts"`
	ID int64 `json:"id"`
}

// logsQuestion is a question to another member's logs.
type logsQuestion struct {
	Op     string          `json:"op"`
	Filter logstore.Filter `json:"filter"`
	// search: the page's size and the member's position.
	Limit int          `json:"limit,omitempty"`
	After *logPosition `json:"after,omitempty"`
	// histogram: the bucket and where the previous round stopped.
	BucketMS int64           `json:"bucket_ms,omitempty"`
	Before   json.RawMessage `json:"before,omitempty"`
	// context: the anchor row and the window.
	Anchor *LogAnchor `json:"anchor,omitempty"`
}

const (
	opSearch    = "search"
	opHistogram = "histogram"
	opContext   = "context"
)

// ErrCursorInvalid: the cursor is not one a search page gave.
var ErrCursorInvalid = memberdata.ErrCursorInvalid

// SearchLogs reads a page of lines across the members from cursor (""
// is the first page). A member's page is ordered by the time stamped on
// each line (logstore.Search), the order the merge takes the members'
// lines in; a text search's member pages are by row within a day, so its
// merged page is in time order only as far as each member's lines are. f's own CursorTS/CursorID, read when cursor is
// empty, start every member at that position: exact on a single server,
// where it is the client's last line.
func (r *Reader) SearchLogs(ctx context.Context, f logstore.Filter, cursor string) (SearchResult, error) {
	start, err := memberdata.ParseCursor(cursor)
	if err != nil {
		return SearchResult{}, err
	}
	if cursor == "" && f.CursorTS > 0 {
		position, _ := json.Marshal(logPosition{TS: f.CursorTS, ID: f.CursorID})
		start = memberdata.StartingAt(position)
	}
	limit := f.Limit
	if limit <= 0 {
		limit = logstore.DefaultLimit
	}
	if limit > logstore.MaxLimit {
		limit = logstore.MaxLimit
	}
	f.CursorTS, f.CursorID, f.Limit = 0, 0, 0
	members, plan := r.membersWithReplicas(obsreplica.StoreLogs)
	readReplica := func(originID uint64, position *logPosition, lim int) (memberdata.MemberPage[logstore.Entry], bool, error) {
		var page memberdata.MemberPage[logstore.Entry]
		found, err := r.Replicas.WithLogs(originID, func(st logstore.Store) error {
			var qErr error
			page, qErr = searchStore(st, f, position, lim)
			return qErr
		})
		return page, found, err
	}
	pages := memberdata.Pages[logstore.Entry]{
		Members: members,
		Ask: func(ctx context.Context, m memberdata.Member, after json.RawMessage, limit int) (memberdata.MemberPage[logstore.Entry], error) {
			var position *logPosition
			if after != nil {
				position = &logPosition{}
				if err := json.Unmarshal(after, position); err != nil {
					return memberdata.MemberPage[logstore.Entry]{}, memberdata.ErrCursorInvalid
				}
			}
			if m.Self {
				return r.searchOwn(f, position, limit)
			}
			if originID, ok := plan.directOrigin(m.ID); ok {
				page, _, err := readReplica(originID, position, limit)
				return page, err
			}
			var page memberdata.MemberPage[logstore.Entry]
			err := r.ask(ctx, m, LogsModule, logsQuestion{Op: opSearch, Filter: f, Limit: limit, After: position}, &page)
			if err != nil && r.Replicas != nil && plan.allowFallback(m.ID) {
				if fallback, found, fbErr := readReplica(m.ID, position, limit); found {
					return fallback, fbErr
				}
			}
			return page, err
		},
		Before: func(a, b logstore.Entry) bool { return a.TimeMS > b.TimeMS },
		Position: func(e logstore.Entry) (json.RawMessage, error) {
			return json.Marshal(logPosition{TS: e.TimeMS, ID: e.ID})
		},
	}
	page, err := pages.Next(ctx, start, limit)
	if err != nil {
		return SearchResult{}, err
	}
	out := SearchResult{Coverage: page.Coverage, More: page.More, Entries: make([]Entry, 0, len(page.Items))}
	for _, item := range page.Items {
		out.Entries = append(out.Entries, Entry{Entry: item.Item, Member: item.Member.Name})
	}
	if page.More || page.Partial {
		out.Cursor = page.Next.Encode()
	}
	if page.Total != nil {
		out.Total, out.TotalCapped = page.Total.N, page.Total.Capped
	}
	return out, nil
}

// searchOwn is this member's page.
func (r *Reader) searchOwn(f logstore.Filter, after *logPosition, limit int) (memberdata.MemberPage[logstore.Entry], error) {
	return searchStore(r.Logs, f, after, limit)
}

func searchStore(st logstore.Store, f logstore.Filter, after *logPosition, limit int) (memberdata.MemberPage[logstore.Entry], error) {
	if after != nil {
		f.CursorTS, f.CursorID = after.TS, after.ID
	}
	f.Limit = limit
	res, err := st.Search(f)
	if err != nil {
		return memberdata.MemberPage[logstore.Entry]{}, err
	}
	page := memberdata.MemberPage[logstore.Entry]{Items: res.Entries, More: res.Truncated}
	if f.WithTotal {
		page.Total = &memberdata.Total{N: res.Total, Capped: res.TotalCapped}
	}
	return page, nil
}

// lineKept is how much of a line an answer keeps when the line alone does
// not fit in it.
const lineKept = 8 << 10

// answerSearch is this member's page for another member, cut to limit
// bytes: the newest lines that fit, and More when any are left out.
func (r *Reader) answerSearch(q logsQuestion, limit int) ([]byte, error) {
	page, err := r.searchOwn(q.Filter, q.After, q.Limit)
	if err != nil {
		return nil, err
	}
	encode := func(items []logstore.Entry) ([]byte, error) {
		return json.Marshal(memberdata.MemberPage[logstore.Entry]{Items: items, More: true, Total: page.Total})
	}
	n, raw, err := memberdata.FitPrefix(page.Items, limit, encode)
	if err != nil {
		return nil, err
	}
	if n == len(page.Items) {
		return json.Marshal(page)
	}
	if n == 0 && len(page.Items) > 0 {
		// One line larger than an answer: its start, so the reader moves on.
		first := page.Items[0]
		first.Line = cutLine(first.Line, lineKept)
		if raw, err = encode([]logstore.Entry{first}); err != nil || len(raw) > limit {
			return nil, errors.New("a log line does not fit in an answer")
		}
	}
	return raw, nil
}

// cutLine keeps the start of line, at most n bytes, and marks the cut.
func cutLine(line string, n int) string {
	if len(line) <= n {
		return line
	}
	return strings.ToValidUTF8(line[:n], "") + "…"
}

// HistogramResult is the line counts per bucket and level across the
// members, newest bucket first.
type HistogramResult struct {
	memberdata.Coverage
	Buckets []logstore.Bucket
}

// bucketWire is a bucket in an answer, in short keys: an answer holds as
// many as fit in AnswerLimit.
type bucketWire struct {
	Start  int64            `json:"s"`
	Counts map[string]int64 `json:"c"`
}

// histogramBefore is where a histogram's next round starts: buckets that
// begin before Start.
type histogramBefore struct {
	Start int64 `json:"start"`
}

// HistogramLogs counts the lines per bucket and level on every member and
// adds the counts up. A member answers its buckets in rounds, newest first,
// each round within AnswerLimit.
func (r *Reader) HistogramLogs(ctx context.Context, f logstore.Filter, bucketMS int64) (HistogramResult, error) {
	members, plan := r.membersWithReplicas(obsreplica.StoreLogs)
	readReplica := func(originID uint64) (memberdata.Chunk[[]bucketWire], bool, error) {
		var out []bucketWire
		found, err := r.Replicas.WithLogs(originID, func(st logstore.Store) error {
			buckets, qErr := st.Histogram(f, bucketMS)
			if qErr != nil {
				return qErr
			}
			out = bucketsWire(buckets)
			return nil
		})
		return memberdata.Chunk[[]bucketWire]{Value: out}, found, err
	}
	collect := memberdata.Collect[[]bucketWire]{
		Members: members,
		Ask: func(ctx context.Context, m memberdata.Member, before json.RawMessage) (memberdata.Chunk[[]bucketWire], error) {
			if m.Self {
				buckets, err := r.Logs.Histogram(f, bucketMS)
				return memberdata.Chunk[[]bucketWire]{Value: bucketsWire(buckets)}, err
			}
			if originID, ok := plan.directOrigin(m.ID); ok {
				chunk, _, err := readReplica(originID)
				return chunk, err
			}
			var chunk memberdata.Chunk[[]bucketWire]
			err := r.ask(ctx, m, LogsModule, logsQuestion{Op: opHistogram, Filter: f, BucketMS: bucketMS, Before: before}, &chunk)
			if err != nil && len(before) == 0 && r.Replicas != nil && plan.allowFallback(m.ID) {
				if fallback, found, fbErr := readReplica(m.ID); found {
					return fallback, fbErr
				}
			}
			return chunk, err
		},
		Merge: func(into *[]bucketWire, round []bucketWire) { *into = append(*into, round...) },
	}
	gathered, err := collect.Gather(ctx)
	if err != nil {
		return HistogramResult{}, err
	}
	sums := map[int64]map[string]int64{}
	for _, part := range gathered.Parts {
		for _, b := range part.Value {
			if sums[b.Start] == nil {
				sums[b.Start] = map[string]int64{}
			}
			for level, n := range b.Counts {
				sums[b.Start][level] += n
			}
		}
	}
	out := HistogramResult{Coverage: gathered.Coverage, Buckets: make([]logstore.Bucket, 0, len(sums))}
	for start, counts := range sums {
		out.Buckets = append(out.Buckets, logstore.Bucket{StartMS: start, Counts: counts})
	}
	sort.Slice(out.Buckets, func(i, j int) bool { return out.Buckets[i].StartMS > out.Buckets[j].StartMS })
	return out, nil
}

func bucketsWire(buckets []logstore.Bucket) []bucketWire {
	out := make([]bucketWire, 0, len(buckets))
	for _, b := range buckets {
		out = append(out, bucketWire{Start: b.StartMS, Counts: b.Counts})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start > out[j].Start })
	return out
}

// answerHistogram is a round of this member's buckets for another member:
// the newest that fit, from before the previous round's oldest. Each round
// reads only the time before the previous one.
func (r *Reader) answerHistogram(q logsQuestion, limit int) ([]byte, error) {
	f := q.Filter
	if len(q.Before) > 0 {
		var before histogramBefore
		if err := json.Unmarshal(q.Before, &before); err != nil {
			return nil, fmt.Errorf("the histogram's round is not readable: %w", err)
		}
		if f.ToMS <= 0 || before.Start-1 < f.ToMS {
			f.ToMS = before.Start - 1
		}
		if f.FromMS > 0 && f.ToMS < f.FromMS {
			return json.Marshal(memberdata.Chunk[[]bucketWire]{Value: []bucketWire{}})
		}
	}
	buckets, err := r.Logs.Histogram(f, q.BucketMS)
	if err != nil {
		return nil, err
	}
	wire := bucketsWire(buckets)
	n, raw, err := memberdata.FitPrefix(wire, limit-len(`,"next":{"start":-9223372036854775808}`), func(items []bucketWire) ([]byte, error) {
		return json.Marshal(memberdata.Chunk[[]bucketWire]{Value: items})
	})
	if err != nil {
		return nil, err
	}
	if n == len(wire) {
		return raw, nil
	}
	if n == 0 {
		return nil, errors.New("a histogram bucket does not fit in an answer")
	}
	next, _ := json.Marshal(histogramBefore{Start: wire[n-1].Start})
	return json.Marshal(memberdata.Chunk[[]bucketWire]{Value: wire[:n], Next: next})
}

// WindowResult is the lines around one line, oldest first, from the member
// that keeps it.
type WindowResult struct {
	memberdata.Coverage
	Entries    []Entry
	MatchIndex int
}

// LogAnchor is the line a context window is around (its instance or node,
// time and row) and how many lines the window takes on each side.
type LogAnchor struct {
	Instance string `json:"instance,omitempty"`
	Node     string `json:"node,omitempty"`
	TS       int64  `json:"ts"`
	ID       int64  `json:"id"`
	Before   int    `json:"before"`
	After    int    `json:"after"`
}

// windowWire is a context window in an answer.
type windowWire struct {
	Entries    []logstore.Entry `json:"entries"`
	MatchIndex int              `json:"match_index"`
}

// ContextLogs reads the lines around a line on member, the member a search
// named it with ("" or this member's name: this member). A member that
// does not answer, or is no longer a member, gives an empty window named in
// Coverage.
func (r *Reader) ContextLogs(ctx context.Context, member string, a LogAnchor) (WindowResult, error) {
	own := func() (WindowResult, error) {
		rows, idx, err := r.Logs.Context(a.Instance, a.Node, a.TS, a.ID, a.Before, a.After)
		if err != nil {
			return WindowResult{}, err
		}
		return WindowResult{Entries: entriesOf(rows, member), MatchIndex: idx}, nil
	}
	replicaContext := func(originID uint64) (WindowResult, bool, error) {
		if r.Replicas == nil || originID == 0 {
			return WindowResult{}, false, nil
		}
		var rows []logstore.Entry
		var idx int
		found, err := r.Replicas.WithLogs(originID, func(st logstore.Store) error {
			var qErr error
			rows, idx, qErr = st.Context(a.Instance, a.Node, a.TS, a.ID, a.Before, a.After)
			return qErr
		})
		if !found || err != nil {
			return WindowResult{}, found, err
		}
		return WindowResult{Entries: entriesOf(rows, member), MatchIndex: idx}, true, nil
	}
	if member == "" || (r.Members == nil && r.Replicas == nil) {
		return own()
	}
	if r.Members != nil {
		members, err := r.Members(ctx)
		if err != nil {
			return WindowResult{Coverage: memberdata.Coverage{Partial: true, Unavailable: []string{member}}, MatchIndex: -1, Entries: []Entry{}}, nil
		}
		for _, m := range members {
			if m.Name != member {
				continue
			}
			if m.Self {
				return own()
			}
			askCtx, cancel := context.WithTimeout(ctx, memberdata.DefaultWait)
			defer cancel()
			var window windowWire
			if err := r.ask(askCtx, m, LogsModule, logsQuestion{Op: opContext, Anchor: &a}, &window); err == nil {
				return WindowResult{Entries: entriesOf(window.Entries, member), MatchIndex: window.MatchIndex}, nil
			}
			if r.Replicas != nil && !obsreplica.IsRestoredOrigin(r.Replicas.DataDir(), m.ID) {
				if res, found, fbErr := replicaContext(m.ID); found {
					return res, fbErr
				}
			}
			return WindowResult{Coverage: memberdata.Coverage{Partial: true, Unavailable: []string{member}}, MatchIndex: -1, Entries: []Entry{}}, nil
		}
	}
	if originID, ok := parseReplicaMemberName(member); ok {
		if res, found, fbErr := replicaContext(originID); found {
			return res, fbErr
		}
	}
	if r.Members == nil {
		return own()
	}
	return WindowResult{Coverage: memberdata.Coverage{Partial: true, Unavailable: []string{member}}, MatchIndex: -1, Entries: []Entry{}}, nil
}

func entriesOf(rows []logstore.Entry, member string) []Entry {
	out := make([]Entry, 0, len(rows))
	for _, e := range rows {
		out = append(out, Entry{Entry: e, Member: member})
	}
	return out
}

// answerContext is this member's window for another member, cut to limit
// bytes: the lines farthest from the anchor are left out first.
func (r *Reader) answerContext(q logsQuestion, limit int) ([]byte, error) {
	if q.Anchor == nil {
		return nil, errors.New("a context question names no line")
	}
	a := *q.Anchor
	rows, idx, err := r.Logs.Context(a.Instance, a.Node, a.TS, a.ID, a.Before, a.After)
	if err != nil {
		return nil, err
	}
	for {
		raw, err := json.Marshal(windowWire{Entries: rows, MatchIndex: idx})
		if err != nil || len(raw) <= limit {
			return raw, err
		}
		if len(rows) <= 1 {
			if len(rows) == 1 {
				rows[0].Line = cutLine(rows[0].Line, lineKept)
				if raw, err := json.Marshal(windowWire{Entries: rows, MatchIndex: idx}); err == nil && len(raw) <= limit {
					return raw, nil
				}
			}
			return nil, errors.New("a context window does not fit in an answer")
		}
		// Leave out the lines farthest from the anchor, a tenth at a time.
		drop := max(1, len(rows)/10)
		center := idx
		if center < 0 {
			center = len(rows) / 2
		}
		if center >= len(rows)-1-center {
			drop = min(drop, max(1, center))
			rows = rows[drop:]
			if idx >= 0 {
				idx -= drop
			}
		} else {
			drop = min(drop, len(rows)-1-center)
			rows = rows[:len(rows)-drop]
		}
	}
}

// answerLogs answers another member's question about its logs.
func (r *Reader) answerLogs(q logsQuestion, limit int) ([]byte, error) {
	switch q.Op {
	case opSearch:
		return r.answerSearch(q, limit)
	case opHistogram:
		return r.answerHistogram(q, limit)
	case opContext:
		return r.answerContext(q, limit)
	}
	return nil, fmt.Errorf("no logs question %q", q.Op)
}
