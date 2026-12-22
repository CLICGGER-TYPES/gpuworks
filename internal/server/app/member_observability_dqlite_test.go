//go:build linux && dqlite

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/logstore"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
	"gpuworks.ai/gpuworks/internal/server/uxstore"
)

// GWKS-797, ADR 0120 decision 4.2 (implementation step 4) on three members
// of a real three-voter database: logs and metric samples stay on the
// member that received them, the leader of the moment. Before, the API read
// the serving member's own stores alone, so after a leader change the old
// leader's history read as nothing: no lines, no histogram counts, no
// points. Now the new leader's log search, log histogram and metric range
// query ask every member over the real mutual-TLS member route and return
// the old leader's part with its own, each line named by the member that
// keeps it. With the old leader's route stopped, each answer is partial and
// names that member, and its stretch is missing: no lines, no histogram
// buckets and no points there, never zeros.
//
// What stands in for production: each member's business App and router are
// assembled by newOpsClusterWith (no enrollment, material proof or admission
// gate), with only the log and metric reads added to the router; the lines
// and samples are written into each member's stores as the ingest pipeline
// writes an agent's reports, rather than sent by an agent. The membership
// is the routes each member holds (the fixture's database confirms none),
// so members are named member-<id>; the test reads the names from the
// answers rather than spelling them. A member stops by closing its member
// route, as the diagnostics test does; its database keeps running, so the
// lead does not move.
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestLogsAndMetricsAnOldLeaderTookInReadOnTheNewLeader$'
func TestLogsAndMetricsAnOldLeaderTookInReadOnTheNewLeader(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	o := newObservedCluster(t, ctx)
	c, old, observed, token := o.cluster, o.old, o.observed, o.token
	const minute = int64(time.Minute / time.Millisecond)
	start := time.Now().Add(-12 * time.Minute).Truncate(time.Minute).UnixMilli()
	changedAt := start + 5*minute
	// The old leader took in the first five minutes.
	observeMember(t, observed[old], start, 5, 5, 50)

	to := o.moveLead(t, ctx)
	// The agents moved to the new leader: it took in the next three
	// minutes of lines and five of samples.
	observeMember(t, observed[to], changedAt, 3, 5, 60)

	window := url.Values{"from": {fmt.Sprint(start - 1000)}, "to": {fmt.Sprint(time.Now().UnixMilli())}}
	public := c.members[to].public.URL

	// Every member answers.
	logs := readLogs(t, public+"/api/v1/logs/search?limit=100&"+window.Encode(), token, to)
	if len(logs.Items) != 8 || logs.Partial || len(logs.Unavailable) != 0 {
		t.Fatalf("search on the new leader = %d lines, partial %v %v; want the old leader's 5 and its own 3", len(logs.Items), logs.Partial, logs.Unavailable)
	}
	oldName := ""
	for _, line := range logs.Items {
		if line.TimeMS < changedAt {
			if line.Member == "" || (oldName != "" && line.Member != oldName) {
				t.Fatalf("the old leader's lines are named %q and %q", oldName, line.Member)
			}
			oldName = line.Member
		}
	}
	for _, line := range logs.Items {
		if line.TimeMS >= changedAt && (line.Member == "" || line.Member == oldName) {
			t.Fatalf("a line the new leader took in is named %q; the old leader's are %q", line.Member, oldName)
		}
	}
	buckets := readBuckets(t, public+"/api/v1/logs/histogram?bucket=60000&"+window.Encode(), token, to)
	if n := buckets.lines(); n != 8 || buckets.Partial {
		t.Fatalf("histogram on the new leader counts %d lines, partial %v; want 8", n, buckets.Partial)
	}
	query := url.Values{"metric": {"gpu_util"}, "node": {"obs-node"}, "start": {fmt.Sprint(start - 30_000)}, "end": {fmt.Sprint(start + 10*minute)}, "step": {"1m"}}
	series := readSeries(t, public+"/api/v1/metrics/query?"+query.Encode(), token, to)
	if series.Partial || len(series.Items) != 1 {
		t.Fatalf("metric query on the new leader = %+v", series)
	}
	if got := series.values(); fmt.Sprint(got) != "[50 50 50 50 50 60 60 60 60 60]" {
		t.Fatalf("points on the new leader = %v; want the old leader's five 50s, then its own five 60s", got)
	}

	// The old leader's route stops.
	if err := c.members[old].runtime.forward.CloseMemberSessions(ctx); err != nil {
		t.Fatal(err)
	}
	logs = readLogs(t, public+"/api/v1/logs/search?limit=100&"+window.Encode(), token, to)
	if !logs.Partial || !slices.Equal(logs.Unavailable, []string{oldName}) || len(logs.Items) != 3 {
		t.Fatalf("search with the old leader stopped = %d lines, partial %v %v; want 3, partial, naming %s", len(logs.Items), logs.Partial, logs.Unavailable, oldName)
	}
	buckets = readBuckets(t, public+"/api/v1/logs/histogram?bucket=60000&"+window.Encode(), token, to)
	if !buckets.Partial || !slices.Equal(buckets.Unavailable, []string{oldName}) || buckets.lines() != 3 {
		t.Fatalf("histogram with the old leader stopped = %d lines, partial %v %v", buckets.lines(), buckets.Partial, buckets.Unavailable)
	}
	for _, b := range buckets.Items {
		if b.StartMS < changedAt {
			t.Fatalf("the histogram has a bucket at %d in the stopped member's stretch: %v", b.StartMS, b.Counts)
		}
	}
	series = readSeries(t, public+"/api/v1/metrics/query?"+query.Encode(), token, to)
	if !series.Partial || !slices.Equal(series.Unavailable, []string{oldName}) || len(series.Items) != 1 {
		t.Fatalf("metric query with the old leader stopped = %+v", series)
	}
	for _, p := range series.Items[0].Points {
		if p[0] < float64(changedAt) {
			t.Fatalf("a point at %v in the stopped member's stretch: %v", p[0], series.Items[0].Points)
		}
	}
	if got := series.values(); fmt.Sprint(got) != "[60 60 60 60 60]" {
		t.Fatalf("points with the old leader stopped = %v; want only the new leader's", got)
	}
	if now := opsLeader(t, ctx, o.databases); now != to {
		t.Fatalf("the lead moved from %d to %d during the reads; they do not say what they should", to, now)
	}
}

// GWKS-797, ADR 0120 decisions 3 and 4.2 on the same three members: request
// records stay on the member whose gateway finished them, and a diagnostics
// collection on the member that made it. Before, after a leader change the
// new leader's request pages read its own ux.db alone and its collection
// list its own directory alone, so the old leader's records and collection
// were gone from both. Now a page on the new leader holds the old leader's
// records with its own, each named by the member that keeps it, and the
// list holds the old leader's collection; with the old leader's route
// stopped, the page is partial, names it and keeps its position in the
// cursor, and the list names it as not answering.
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestRequestsAndBundlesAnOldLeaderKeptReadOnTheNewLeader$'
func TestRequestsAndBundlesAnOldLeaderKeptReadOnTheNewLeader(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	o := newObservedCluster(t, ctx)
	for _, business := range o.business {
		local := diagnostics.NewManager(t.TempDir(), nil, nil, nil, slog.New(slog.DiscardHandler))
		peers := business.memberBundles()
		peers.Local = local
		local.SetBundlePeers(peers)
	}
	start := time.Now().Add(-30 * time.Minute).UnixMilli()
	// The old leader's gateway finished four requests and it made a
	// collection.
	finishRequests(t, o.observed[o.old], "old", start, 4)
	made := time.Now().UTC().Add(-time.Minute)
	writeMemberBundle(t, o.business[o.old].bundles.Local, "bundle-old-leader", made, []byte("old leader's archive"))

	to := o.moveLead(t, ctx)
	finishRequests(t, o.observed[to], "new", start+60_000, 3)
	query := uxstore.RequestQuery{DeploymentID: 7, FromMS: start - 1000, ToMS: time.Now().UnixMilli(), Limit: 50}

	page, err := o.observed[to].fan.RequestPage(ctx, query, "")
	if err != nil || page.Partial || len(page.Requests) != 7 || page.Cursor != "" {
		t.Fatalf("request page on the new leader = %d records, %+v, cursor %q, %v; want the old leader's 4 and its own 3", len(page.Requests), page.Coverage, page.Cursor, err)
	}
	oldName := ""
	for _, r := range page.Requests {
		if strings.HasPrefix(r.ID, "old-") {
			oldName = r.Member
		}
	}
	for _, r := range page.Requests {
		if r.Member == "" || (strings.HasPrefix(r.ID, "old-")) != (r.Member == oldName) {
			t.Fatalf("record %s is named %q; the old leader's are %q", r.ID, r.Member, oldName)
		}
	}
	list := o.business[to].bundles.Local.ListBundles(ctx)
	if len(list.Unavailable) != 0 || len(list.Bundles) != 1 || list.Bundles[0].ID != "bundle-old-leader" || list.Bundles[0].Member != oldName {
		t.Fatalf("collections on the new leader = %+v; want the old leader's, kept by %s", list, oldName)
	}

	// The old leader's route stops.
	if err := o.cluster.members[o.old].runtime.forward.CloseMemberSessions(ctx); err != nil {
		t.Fatal(err)
	}
	page, err = o.observed[to].fan.RequestPage(ctx, query, "")
	if err != nil || !page.Partial || !slices.Equal(page.Unavailable, []string{oldName}) || len(page.Requests) != 3 || page.Cursor == "" {
		t.Fatalf("request page with the old leader stopped = %d records, %+v, cursor %q, %v; want 3, partial, naming %s, with its position kept", len(page.Requests), page.Coverage, page.Cursor, err, oldName)
	}
	list = o.business[to].bundles.Local.ListBundles(ctx)
	if len(list.Bundles) != 0 || !slices.Equal(list.Unavailable, []string{oldName}) {
		t.Fatalf("collections with the old leader stopped = %+v; want none, naming %s", list, oldName)
	}
	if now := opsLeader(t, ctx, o.databases); now != to {
		t.Fatalf("the lead moved from %d to %d during the reads; they do not say what they should", to, now)
	}
}

// finishRequests records n finished requests of deployment 7 on a member's
// request store, one a second from fromMS on, named <prefix>-<i>.
func finishRequests(t *testing.T, obs *observability, prefix string, fromMS int64, n int) {
	t.Helper()
	for i := range n {
		obs.UX().Observe(uxrecord.Request{
			ID: fmt.Sprintf("%s-%d", prefix, i), ReceivedMS: fromMS + int64(i)*1000, DeploymentID: 7, Status: 200,
			DispatchMS: 1, FirstByteMS: 20, FirstThinkMS: uxrecord.Unknown, FirstAnswerMS: 30, LastChunkMS: 300, EndMS: 301,
			ReasoningTokens: uxrecord.Unknown, EngineQueueMS: uxrecord.Unknown, EnginePrefillMS: uxrecord.Unknown, EngineDecodeMS: uxrecord.Unknown, Weight: 1,
		})
	}
	if err := obs.UX().Sync(); err != nil {
		t.Fatal(err)
	}
}

// observedCluster is three members of a real three-voter database, each
// with its own logs, metrics and request stores and the API's log and
// metric reads, asking one another over the real member route.
type observedCluster struct {
	cluster   *opsCluster
	databases []*cluster.Database
	// old is the leader the members started under.
	old      uint64
	observed map[uint64]*observability
	business map[uint64]*App
	token    string
}

func newObservedCluster(t *testing.T, ctx context.Context) *observedCluster {
	t.Helper()
	requireChainDatabaseHelper(t)
	databases := removalDatabases(t, ctx)
	old := opsLeader(t, ctx, databases)
	stores := map[uint64]*store.Store{}
	for _, db := range databases {
		st, err := store.OpenReplicated(ctx, db.SQL, db.Scheduling, bus.New(), store.ReplicatedBackend())
		if err != nil {
			t.Fatal(err)
		}
		stores[db.ID] = st
	}
	if err := stores[old].InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	signer, token := memberAdminSession(t, stores[old], "member-observability")
	o := &observedCluster{databases: databases, old: old, observed: map[uint64]*observability{}, business: map[uint64]*App{}, token: token}
	o.cluster = newOpsClusterWith(t, ctx, databases, stores, signer, slog.New(slog.DiscardHandler), func(id uint64, business *App, deps *api.Deps) {
		obs, err := openObservability(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(obs.Close)
		// A cluster member's route serves its peers' questions.
		business.ha.(*memberRuntime).bundle = &enrollmentBundle{}
		business.obs = obs
		obs.reachMembers(business)
		o.observed[id] = obs
		o.business[id] = business
		deps.LogsSearch = obs.searchLogs
		deps.LogsHistogram = obs.histogramLogs
		deps.MetricsQuery = obs.queryMetrics
	})
	if o.cluster.leader != old {
		t.Fatalf("the lead moved from %d to %d while the members started", old, o.cluster.leader)
	}
	return o
}

// moveLead moves the lead from the old leader to another member with the
// database's own transfer, waits until every member observes it, and
// returns the new leader.
func (o *observedCluster) moveLead(t *testing.T, ctx context.Context) uint64 {
	t.Helper()
	var to uint64
	for _, db := range o.databases {
		if db.ID != o.old {
			to = db.ID
			break
		}
	}
	leaderChangeTransfer(t, ctx, o.databases, 1, o.old, to)
	opsEventually(t, "every member observing the new leader", func() bool {
		for _, m := range o.cluster.members {
			if observed, known := m.runtime.forward.observedLeader(); !known || observed != to {
				return false
			}
		}
		return true
	})
	return to
}

// observeMember writes what a member took in from fromMS on, one a
// minute: a log line in each of the first lines minutes, and a gpu_util
// sample of value in each of minutes.
func observeMember(t *testing.T, obs *observability, fromMS int64, lines, minutes int, value float64) {
	t.Helper()
	var entries []logstore.Entry
	var samples []tsdb.Sample
	for i := range minutes {
		at := fromMS + int64(i)*int64(time.Minute/time.Millisecond)
		if i < lines {
			entries = append(entries, logstore.Entry{Instance: "obs-instance", Node: "obs-node", TimeMS: at, Level: "info", Source: logstore.SourceInstance, Line: fmt.Sprintf("line at %d", at)})
		}
		samples = append(samples, tsdb.Sample{Metric: "gpu_util", Labels: map[string]string{"node": "obs-node", "gpu": "0"}, Value: value, TimeMS: at})
	}
	if err := obs.Logs().Append(entries); err != nil {
		t.Fatal(err)
	}
	if err := obs.TSDB().WriteBatch(samples); err != nil {
		t.Fatal(err)
	}
}

// coverageWire is the two coverage fields of an answer.
type coverageWire struct {
	Partial     bool     `json:"partial"`
	Unavailable []string `json:"unavailable_members"`
}

type logsWire struct {
	coverageWire
	Items []struct {
		TimeMS int64  `json:"time_ms"`
		Member string `json:"member"`
	} `json:"items"`
}

type bucketsWire struct {
	coverageWire
	Items []struct {
		StartMS int64          `json:"start_ms"`
		Counts  map[string]int `json:"counts"`
	} `json:"items"`
}

func (b bucketsWire) lines() int {
	n := 0
	for _, item := range b.Items {
		for _, c := range item.Counts {
			n += c
		}
	}
	return n
}

type seriesWire struct {
	coverageWire
	Items []struct {
		Points [][2]float64 `json:"points"`
	} `json:"items"`
}

func (s seriesWire) values() []float64 {
	var out []float64
	for _, p := range s.Items[0].Points {
		out = append(out, p[1])
	}
	return out
}

func readLogs(t *testing.T, address, token string, leader uint64) logsWire {
	t.Helper()
	var out logsWire
	readServed(t, address, token, leader, &out)
	return out
}

func readBuckets(t *testing.T, address, token string, leader uint64) bucketsWire {
	t.Helper()
	var out bucketsWire
	readServed(t, address, token, leader, &out)
	return out
}

func readSeries(t *testing.T, address, token string, leader uint64) seriesWire {
	t.Helper()
	var out seriesWire
	readServed(t, address, token, leader, &out)
	return out
}

// readServed reads address as the admin, answered by leader, into out.
func readServed(t *testing.T, address, token string, leader uint64, out any) {
	t.Helper()
	status, body, servedBy := opsGet(t, address, token)
	if status != http.StatusOK {
		t.Fatalf("GET %s = %d %s", address, status, body)
	}
	opsServedBy(t, servedBy, leader)
	if err := json.Unmarshal([]byte(body), out); err != nil {
		t.Fatalf("GET %s: %v in %s", address, err, body)
	}
}
