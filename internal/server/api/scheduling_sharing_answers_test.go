package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

// sharingAnswers asks the timeline route over a rig's store, the scheduling
// activity replayed once from its events, and the gateway's series of held
// requests. reads lists the tables read, asked the series queries; the read
// numbered brokenRead (from 1, 0 for none) fails and so does a query whose
// text is in brokenQueries.
type sharingAnswers struct {
	*timelineRig
	h             *apiHandlers
	reads         []string
	brokenRead    int
	asked         []string
	brokenQueries []string
	queryCtx      []error
}

// heldQueries are the queries of the held requests over a six hour window:
// the count from five minutes before it, then the two quantiles.
var heldQueries = []string{
	"gpuworks_proxy_wake_hold_wait_ms_count map[] over 6h5m0s by 5m0s",
	"gpuworks_proxy_wake_hold_wait_ms map[quantile:0.5] over 6h0m0s by 5m0s",
	"gpuworks_proxy_wake_hold_wait_ms map[quantile:0.95] over 6h0m0s by 5m0s",
}

// sharingReads are the tables a cold read of the fleet's stats goes over: who
// shares cards (by policy, then by card), their names (the deleted ones too),
// their instances' cards and those cards' nodes.
var sharingReads = []string{"deployments", "instances", "deployments", "deleted_deployments", "instances", "nodes"}

func newSharingAnswers(t *testing.T) *sharingAnswers {
	t.Helper()
	r := newTimelineRig(t)
	r.event("inst-shared", r.shared.ID, "state", "INSTANCE_STATUS_UPDATED", 0, `{"state":"running","phase":""}`)
	f := &sharingAnswers{timelineRig: r}
	f.h = &apiHandlers{d: Deps{Store: r.st, SchedulingActivity: replayActivity{r.st}.service(), MetricsQuery: f.series}}
	const name = "test:sharing_answers"
	if err := r.st.DB().Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		f.reads = append(f.reads, tx.Statement.Table)
		if len(f.reads) == f.brokenRead {
			_ = tx.AddError(errors.New("injected read failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.st.DB().Callback().Query().Remove(name) })
	return f
}

// series answers the held requests of the shared deployment: 10 counted
// before the window, 4 more ten minutes in, then the server restarted and
// counted 2 at an hour and 7 at two.
func (f *sharingAnswers) series(ctx context.Context, metric string, matchers map[string]string, startMS, endMS, stepMS int64) (MetricsAnswer, error) {
	query := fmt.Sprintf("%s %v over %v by %v", metric, matchers, time.Duration(endMS-startMS)*time.Millisecond, time.Duration(stepMS)*time.Millisecond)
	f.asked = append(f.asked, query)
	f.queryCtx = append(f.queryCtx, ctx.Err())
	if slices.Contains(f.brokenQueries, query) {
		return MetricsAnswer{}, errors.New("injected query failure")
	}
	from := startMS
	if matchers == nil {
		from += (5 * time.Minute).Milliseconds()
	}
	at := func(minutes int, value float64) dto.Point {
		return dto.Point{float64(from + (time.Duration(minutes) * time.Minute).Milliseconds()), value}
	}
	points := map[string][]dto.Point{
		"":     {at(-5, 10), at(10, 14), at(60, 2), at(120, 7)},
		"0.5":  {at(10, 1000), at(60, 2000), at(120, 3000)},
		"0.95": {at(10, 4000), at(60, 8000), at(120, 30000)},
	}[matchers["quantile"]]
	of := func(deployment uint) dto.MonitorSeries {
		return dto.MonitorSeries{Labels: map[string]string{"deployment": fmt.Sprint(deployment)}, Points: points}
	}
	return MetricsAnswer{Series: []dto.MonitorSeries{of(f.shared.ID), of(f.res.ID)}}, nil
}

func (f *sharingAnswers) ask(query string) (int, string) {
	rec := callHandler(f.h.schedulingTimeline, "/api/v1/scheduling/timeline"+query)
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

// forget drops what was recorded of the reads and queries so far.
func (f *sharingAnswers) forget() { f.reads, f.asked, f.queryCtx = nil, nil, nil }

// want is the whole answer for the shared deployment, awake since its
// instance was created, with held as its fields of the held requests.
func (f *sharingAnswers) want(t *testing.T, body, held string) {
	t.Helper()
	var got dto.SchedulingTimeline
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	from, to := got.Window.From, got.Window.To
	if to.Sub(from) != 6*time.Hour {
		t.Errorf("the window is %v long", to.Sub(from))
	}
	since := int64(to.Sub(f.t0) / time.Second)
	want := fmt.Sprintf(`{"scope":"fleet","window":{"from":%q,"to":%q,"hours":6,"key":"6h","seconds":21600,"custom":false},`+
		`"windows":[{"key":"15m","seconds":900},{"key":"1h","seconds":3600},{"key":"6h","seconds":21600},{"key":"24h","seconds":86400}],"nodes":[],`+
		`"deployments":[{"deployment_id":%d,"deployment":"night-batch","yield_policy":"timeslice","awake_seconds":%d,"awake_share":1,"present_seconds":%d,`+
		`"switches":0,"yielded":0,"yielded_to":0,"wakes":0,%s,"cards":[{"node_id":%d,"node_uuid":%q,"node":"tl-node","gpus":[0]}]}],"switches_available":false}`,
		from.Format(time.RFC3339), to.Format(time.RFC3339), f.shared.ID, since, since, held, f.node.ID, f.node.UUID)
	if body != want {
		t.Errorf("sharing stats\n got  %s\n want %s", body, want)
	}
}

// The whole answer, what it reads in which order, and the three queries that
// serve the held requests of every deployment. A second asker within the
// time it is kept gets the same bytes and reads nothing, whatever changed
// meanwhile; another window is read for itself.
func TestSharingStatsAnswerAndAreKept(t *testing.T) {
	f := newSharingAnswers(t)
	status, body := f.ask("?sharing=1")
	if status != http.StatusOK {
		t.Fatalf("sharing = %d %s", status, body)
	}
	f.want(t, body, `"held_requests":11,"wait_p50_ms":2000,"wait_p95_ms":30000`)
	if !slices.Equal(f.reads, sharingReads) {
		t.Errorf("read %q, want %q", f.reads, sharingReads)
	}
	if !slices.Equal(f.asked, heldQueries) {
		t.Errorf("asked %q, want %q", f.asked, heldQueries)
	}

	if err := f.st.DB().Exec("UPDATE deployments SET name = 'renamed' WHERE id = ?", f.shared.ID).Error; err != nil {
		t.Fatal(err)
	}
	f.forget()
	for _, query := range []string{"?sharing=1", "?sharing=1&window=6h", "?sharing=1&hours=6"} {
		if status, again := f.ask(query); status != http.StatusOK || again != body {
			t.Errorf("%s = %d %s, want the answer kept", query, status, again)
		}
	}
	if len(f.reads) != 0 || len(f.asked) != 0 {
		t.Errorf("a kept answer read %q and asked %q", f.reads, f.asked)
	}
	if status, other := f.ask("?sharing=1&window=1h"); status != http.StatusOK || !strings.Contains(other, `"deployment":"renamed"`) || !strings.Contains(other, `"key":"1h"`) {
		t.Errorf("another window = %d %s", status, other)
	}
	if !slices.Equal(f.reads, sharingReads) {
		t.Errorf("another window read %q, want %q", f.reads, sharingReads)
	}
}

// Any read that fails is the server's failure, stops the reads after it and
// asks for no series; it is not kept, so the next asker is answered.
func TestSharingStatsReadFailures(t *testing.T) {
	for i, table := range sharingReads {
		t.Run(fmt.Sprintf("%d %s", i+1, table), func(t *testing.T) {
			f := newSharingAnswers(t)
			f.brokenRead = i + 1
			status, body := f.ask("?sharing=1")
			if want := `{"code":"INTERNAL_ERROR","error":"injected read failure"}`; status != http.StatusInternalServerError || body != want {
				t.Errorf("sharing = %d %s, want 500 %s", status, body, want)
			}
			if !slices.Equal(f.reads, sharingReads[:i+1]) || len(f.asked) != 0 {
				t.Errorf("read %q and asked %q", f.reads, f.asked)
			}
			f.brokenRead = 0
			f.forget()
			status, body = f.ask("?sharing=1")
			if status != http.StatusOK || !slices.Equal(f.reads, sharingReads) {
				t.Fatalf("the next asker = %d %s, read %q", status, body, f.reads)
			}
			f.want(t, body, `"held_requests":11,"wait_p50_ms":2000,"wait_p95_ms":30000`)
		})
	}
}

// Series that cannot be read leave their figures out and fail nothing:
// without the count nothing else is asked, without a quantile the rest
// stands, and a server that keeps no series counts none held.
func TestSharingStatsWithoutSomeSeries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		broken []string
		asked  []string
		held   string
	}{
		{"count", heldQueries[:1], heldQueries[:1], `"held_requests":0`},
		{"median", heldQueries[1:2], heldQueries, `"held_requests":11,"wait_p95_ms":30000`},
		{"95th percentile", heldQueries[2:], heldQueries, `"held_requests":11,"wait_p50_ms":2000`},
		{"both quantiles", heldQueries[1:], heldQueries, `"held_requests":11`},
		{"no series kept", nil, nil, `"held_requests":0`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSharingAnswers(t)
			f.brokenQueries = tc.broken
			if tc.asked == nil {
				f.h.d.MetricsQuery = nil
			}
			status, body := f.ask("?sharing=1")
			if status != http.StatusOK {
				t.Fatalf("sharing = %d %s", status, body)
			}
			f.want(t, body, tc.held)
			if !slices.Equal(f.asked, tc.asked) {
				t.Errorf("asked %q, want %q", f.asked, tc.asked)
			}
		})
	}
}

// The answer is shared with later askers, so an asker that left does not cut
// its reads short.
func TestSharingStatsOutliveTheirAsker(t *testing.T) {
	f := newSharingAnswers(t)
	ctx, leave := context.WithCancel(t.Context())
	leave()
	rec := httptest.NewRecorder()
	f.h.schedulingTimeline(rec, httptest.NewRequest(http.MethodGet, "/api/v1/scheduling/timeline?sharing=1", nil).WithContext(ctx))
	if rec.Code != http.StatusOK {
		t.Fatalf("sharing = %d %s", rec.Code, rec.Body)
	}
	f.want(t, strings.TrimSpace(rec.Body.String()), `"held_requests":11,"wait_p50_ms":2000,"wait_p95_ms":30000`)
	if len(f.queryCtx) != 3 || errors.Join(f.queryCtx...) != nil {
		t.Errorf("the series were asked under %v", f.queryCtx)
	}
}

// A node's timeline lists the same figures of the held requests, and fails
// the same way when its stats cannot be read.
func TestNodeTimelineCarriesTheHeldRequests(t *testing.T) {
	f := newSharingAnswers(t)
	status, body := f.ask("?node=" + f.node.UUID)
	row, ok := sharingRow(t, body, f.shared.ID)
	if status != http.StatusOK || !ok || row["held_requests"] != 11.0 || row["wait_p50_ms"] != 2000.0 || row["wait_p95_ms"] != 30000.0 {
		t.Fatalf("node = %d %s", status, body)
	}
	if !slices.Equal(f.asked, heldQueries) {
		t.Errorf("asked %q, want %q", f.asked, heldQueries)
	}
	// The stats end with the names, the live cards and the cards' nodes.
	stats := sharingReads[2:]
	if n := len(f.reads) - len(stats); n < 0 || !slices.Equal(f.reads[n:], stats) {
		t.Fatalf("read %q, want it to end with %q", f.reads, stats)
	}
	all := len(f.reads)
	for back := range stats {
		f.forget()
		f.h.overview = overviewCache{} // no lanes kept
		f.brokenRead = all - back
		status, body := f.ask("?node=" + f.node.UUID)
		if want := `{"code":"INTERNAL_ERROR","error":"injected read failure"}`; status != http.StatusInternalServerError || body != want {
			t.Errorf("read %d of %d failing = %d %s, want 500 %s", f.brokenRead, all, status, body, want)
		}
		if len(f.reads) != f.brokenRead || len(f.asked) != 0 {
			t.Errorf("read %d failing: read %q and asked %q", f.brokenRead, f.reads, f.asked)
		}
	}
}

// The whole body of every refusal of sharing=1, in the order they are
// checked: each request below also breaks what is checked after the refusal
// it gets. A refused request reads nothing.
func TestSharingStatsRefusals(t *testing.T) {
	f := newSharingAnswers(t)
	for _, tc := range []struct{ query, field, text string }{
		{"?sharing=2&node=x&hours=12&window=2h&since=x", "hours", "hours is one of 6, 24"},
		{"?sharing=2&node=x&window=2h&since=x", "window", "window is one of 15m, 1h, 6h, 24h"},
		{"?sharing=2&node=x&since=x&until=x", "since", "since is not asked for with sharing"},
		{"?sharing=2&node=x&until=x", "until", "until is not asked for with sharing"},
		{"?sharing=2", "sharing", "sharing is 1, and is asked for without node"},
		{"?sharing=1&node=x", "sharing", "sharing is 1, and is asked for without node"},
	} {
		status, body := f.ask(tc.query)
		if want := fmt.Sprintf(`{"code":"FIELD_INVALID","error":%q,"params":{"field":%q}}`, tc.text, tc.field); status != http.StatusBadRequest || body != want {
			t.Errorf("%s = %d %s, want 400 %s", tc.query, status, body, want)
		}
	}
	f.h.d.SchedulingActivity = nil
	status, body := f.ask("?sharing=2&node=x&window=2h")
	if want := `{"code":"NOT_FOUND","error":"scheduling activity is not available"}`; status != http.StatusNotFound || body != want {
		t.Errorf("without the activity = %d %s, want 404 %s", status, body, want)
	}
	if len(f.reads) != 0 || len(f.asked) != 0 {
		t.Errorf("refused requests read %q and asked %q", f.reads, f.asked)
	}
}
