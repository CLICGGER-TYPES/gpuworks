package schedactivity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/schedactivity/activitymodel"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

var errInjected = errors.New("injected failure")

// sharingFake is the store's reads and the series the stats are made of.
// calls lists what was asked in order; the call numbered broken (from 1, 0
// for none) fails.
type sharingFake struct {
	activitymodel.Store // anything but the sharing reads panics

	shared []uint
	infos  map[uint]activitymodel.ResidencyDeployment
	cards  []activitymodel.LiveCards
	nodes  map[uint]activitymodel.NodeRef
	// points of a metric's quantile ("" the count) for deployment 1.
	points map[string][]dto.Point

	calls  []string
	broken int
}

func (f *sharingFake) call(format string, args ...any) error {
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
	if len(f.calls) == f.broken {
		return errInjected
	}
	return nil
}

func (f *sharingFake) SharedDeploymentIDs() ([]uint, error) {
	if err := f.call("shared"); err != nil {
		return nil, err
	}
	return f.shared, nil
}

func (f *sharingFake) ResidencyDeployments(ids []uint) (map[uint]activitymodel.ResidencyDeployment, error) {
	if err := f.call("deployments %v", ids); err != nil {
		return nil, err
	}
	return f.infos, nil
}

func (f *sharingFake) LiveCardsOf(ids []uint) ([]activitymodel.LiveCards, error) {
	if err := f.call("cards %v", ids); err != nil {
		return nil, err
	}
	return f.cards, nil
}

func (f *sharingFake) NodeRefsByID(ids []uint) (map[uint]activitymodel.NodeRef, error) {
	slices.Sort(ids)
	if err := f.call("nodes %v", ids); err != nil {
		return nil, err
	}
	return f.nodes, nil
}

func (f *sharingFake) series(_ context.Context, metric string, matchers map[string]string, startMS, endMS, stepMS int64) ([]dto.MonitorSeries, error) {
	if err := f.call("%s %v over %v by %v", metric, matchers, time.Duration(endMS-startMS)*time.Millisecond, time.Duration(stepMS)*time.Millisecond); err != nil {
		return nil, err
	}
	return []dto.MonitorSeries{
		{Labels: map[string]string{"deployment": "1"}, Points: f.points[matchers["quantile"]]},
		{Labels: map[string]string{"deployment": "77"}, Points: f.points[matchers["quantile"]]},
	}, nil
}

// newSharing is a service two hours after base whose memory begins at base,
// over five deployments: 1 shares cards and was awake throughout; 2 shares a
// card but never yields; 3 has no row any more; 4 held no card; 5 yielded to
// 1 and was deleted an hour in.
func newSharing(t *testing.T) (*Service, *sharingFake, time.Time) {
	t.Helper()
	now := at(2 * time.Hour)
	from := now.Add(-6 * time.Hour)
	point := func(minutes int, value float64) dto.Point {
		return dto.Point{float64(from.Add(time.Duration(minutes) * time.Minute).UnixMilli()), value}
	}
	f := &sharingFake{
		shared: []uint{1, 2, 3, 4},
		infos: map[uint]activitymodel.ResidencyDeployment{
			1: {ID: 1, Name: "beta", Yield: yieldpolicy.Idle, Since: at(-24 * time.Hour)},
			2: {ID: 2, Name: "resident", Yield: yieldpolicy.Never, Since: at(-24 * time.Hour)},
			4: {ID: 4, Name: "unplaced", Yield: yieldpolicy.Idle, Since: at(-24 * time.Hour)},
			5: {ID: 5, Name: "alpha", Deleted: true, Until: at(time.Hour)},
		},
		cards: []activitymodel.LiveCards{{DeploymentID: 1, NodeID: 7, GPUs: []int{3, 2}}},
		nodes: map[uint]activitymodel.NodeRef{7: {UUID: "n7", Name: "node-7"}},
		points: map[string][]dto.Point{
			"": {point(-5, 10), point(10, 12)}, "0.5": {point(10, 500)}, "0.95": {point(10, 900)},
		},
	}
	tr := NewTracker()
	tr.Ready(base.UnixMilli(), 0)
	tr.Observe(status(1, "i-1", 1, base, "running", ""))
	tr.Observe(status(2, "i-2", 2, base, "running", ""))
	tr.Observe(status(3, "i-5", 5, base, "running", ""))
	tr.Observe(yield(4, 5, 1, at(30*time.Minute), activitymodel.ActivityIdleYield))
	tr.Observe(removed(5, "i-5", 5, at(time.Hour)))
	return &Service{Tracker: tr, Store: f, Now: func() time.Time { return now }}, f, now
}

// sharingCalls are what a cold read of the fleet asks, in order.
var sharingCalls = []string{
	"shared", "deployments [1 2 3 4 5]", "cards [1 5]", "nodes [7]",
	"gpuworks_proxy_wake_hold_wait_ms_count map[] over 6h5m0s by 5m0s",
	"gpuworks_proxy_wake_hold_wait_ms map[quantile:0.5] over 6h0m0s by 5m0s",
	"gpuworks_proxy_wake_hold_wait_ms map[quantile:0.95] over 6h0m0s by 5m0s",
}

func wantRows(t *testing.T, rows []dto.TimelineDeployment, want string) {
	t.Helper()
	got, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("rows\n got  %s\n want %s", got, want)
	}
}

const (
	alphaRow = `{"deployment_id":5,"deployment":"alpha","deployment_deleted":true,"yield_policy":"","awake_seconds":3600,"awake_share":1,"present_seconds":3600,` +
		`"switches":1,"yielded":1,"yielded_to":0,"wakes":0,"held_requests":0,"cards":[]}`
	betaFigures = `{"deployment_id":1,"deployment":"beta","yield_policy":"idle","awake_seconds":7200,"awake_share":0.3333333333333333,"present_seconds":21600,` +
		`"switches":0,"yielded":0,"yielded_to":1,"wakes":0,`
	betaCards = `,"cards":[{"node_id":7,"node_uuid":"n7","node":"node-7","gpus":[2,3]}]}`
	sharingOK = `[` + alphaRow + `,` + betaFigures + `"held_requests":2,"wait_p50_ms":500,"wait_p95_ms":900` + betaCards + `]`
)

// The deployments that share cards and those that yielded, by name, each
// read asked once for all of them; one that never yields, is not known any
// more or held no card is left out.
func TestSharingStatsOfTheFleet(t *testing.T) {
	svc, f, now := newSharing(t)
	rows, until, err := svc.SharingStats(t.Context(), now, 6*time.Hour, f.series)
	if err != nil || !until.Equal(now) {
		t.Fatalf("until %v, %v", until, err)
	}
	wantRows(t, rows, sharingOK)
	if !slices.Equal(f.calls, sharingCalls) {
		t.Errorf("asked\n got  %q\n want %q", f.calls, sharingCalls)
	}
}

// A read of the store that fails stops the ones after it and is not kept.
func TestSharingStatsStopAtAFailedRead(t *testing.T) {
	for i, call := range sharingCalls[:4] {
		t.Run(call, func(t *testing.T) {
			svc, f, now := newSharing(t)
			f.broken = i + 1
			if rows, _, err := svc.SharingStats(t.Context(), now, 6*time.Hour, f.series); !errors.Is(err, errInjected) || rows != nil {
				t.Errorf("got %+v, %v", rows, err)
			}
			if !slices.Equal(f.calls, sharingCalls[:i+1]) {
				t.Errorf("asked %q", f.calls)
			}
			f.calls, f.broken = nil, 0
			rows, _, err := svc.SharingStats(t.Context(), now, 6*time.Hour, f.series)
			if err != nil {
				t.Fatal(err)
			}
			wantRows(t, rows, sharingOK)
		})
	}
}

// Series that fail or are not kept leave their own figures out.
func TestSharingStatsWithoutSomeSeries(t *testing.T) {
	for _, tc := range []struct {
		name          string
		broken, calls int
		held          string
	}{
		{"count", 5, 5, `"held_requests":0`},
		{"median", 6, 7, `"held_requests":2,"wait_p95_ms":900`},
		{"95th percentile", 7, 7, `"held_requests":2,"wait_p50_ms":500`},
		{"none kept", 0, 4, `"held_requests":0`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, f, now := newSharing(t)
			f.broken = tc.broken
			query := SeriesQuery(f.series)
			if tc.broken == 0 {
				query = nil
			}
			rows, _, err := svc.SharingStats(t.Context(), now, 6*time.Hour, query)
			if err != nil {
				t.Fatal(err)
			}
			wantRows(t, rows, `[`+alphaRow+`,`+betaFigures+tc.held+betaCards+`]`)
			if !slices.Equal(f.calls, sharingCalls[:tc.calls]) {
				t.Errorf("asked %q", f.calls)
			}
		})
	}
}

// The stats are read once per window and kept for a while, with the end of
// the window they were read for.
func TestSharingStatsAreKeptPerWindow(t *testing.T) {
	svc, f, now := newSharing(t)
	ask := func(now time.Time, span time.Duration) time.Time {
		t.Helper()
		_, until, err := svc.SharingStats(t.Context(), now, span, f.series)
		if err != nil {
			t.Fatal(err)
		}
		return until
	}
	reads := func() int {
		n := 0
		for _, call := range f.calls {
			if call == "shared" {
				n++
			}
		}
		return n
	}
	for i := range 5 {
		if until := ask(now.Add(time.Duration(i)*time.Second), 6*time.Hour); !until.Equal(now) {
			t.Fatalf("ask %d is of the window to %v, want %v", i, until, now)
		}
	}
	ask(now, 15*time.Minute)
	if got := reads(); got != 2 {
		t.Fatalf("6 requests over two windows read %d times, want 2", got)
	}
	entry := svc.sharing.bySpan[6*time.Hour]
	entry.at = entry.at.Add(-sharingTTL)
	svc.sharing.bySpan[6*time.Hour] = entry
	later := now.Add(time.Minute)
	if until := ask(later, 6*time.Hour); !until.Equal(later) || reads() != 3 {
		t.Fatalf("an old entry was not read again: to %v, %d reads", until, reads())
	}
}

// Rows of figures a caller gives: none listed asks for nothing more and is an
// empty list; the share is of the time present, at most 1; equal names go by
// id.
func TestSharingRowsOfGivenFigures(t *testing.T) {
	svc, f, now := newSharing(t)
	from := now.Add(-time.Hour)
	rows, err := svc.SharingRows(t.Context(), []uint{1, 3}, func(id uint, info activitymodel.ResidencyDeployment) (activitymodel.SharingFigures, bool) {
		if id != 1 || info.Name != "beta" {
			t.Errorf("asked for the figures of %d %q", id, info.Name)
		}
		return activitymodel.SharingFigures{}, false
	}, from, now, f.series)
	if err != nil {
		t.Fatal(err)
	}
	wantRows(t, rows, `[]`)
	if want := []string{"deployments [1 3]"}; !slices.Equal(f.calls, want) {
		t.Errorf("asked %q, want %q", f.calls, want)
	}

	f.cards = nil
	f.infos = map[uint]activitymodel.ResidencyDeployment{}
	given := map[uint]activitymodel.SharingFigures{
		11: {AwakeMS: 1400, PresentMS: 2600, ResidencySwitches: activitymodel.ResidencySwitches{Yielded: 2, YieldedTo: 4, Wakes: 3}},
		12: {AwakeMS: 5000, PresentMS: 4000},
		13: {AwakeMS: 300, PresentMS: 400},
	}
	for id := range given {
		f.infos[id] = activitymodel.ResidencyDeployment{ID: id, Name: "same", Yield: yieldpolicy.Anytime}
	}
	rows, err = svc.SharingRows(t.Context(), []uint{13, 12, 11}, func(id uint, _ activitymodel.ResidencyDeployment) (activitymodel.SharingFigures, bool) {
		return given[id], true
	}, from, now, nil)
	if err != nil || len(rows) != 3 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	for i, want := range []dto.TimelineDeployment{
		{DeploymentID: 11, AwakeSeconds: 1, PresentSeconds: 3, AwakeShare: 1.0 / 3, Switches: 5, Yielded: 2, YieldedTo: 4, Wakes: 3},
		{DeploymentID: 12, AwakeSeconds: 5, PresentSeconds: 4, AwakeShare: 1},
		{DeploymentID: 13},
	} {
		want.Deployment, want.YieldPolicy, want.Cards = "same", yieldpolicy.Anytime, []dto.TimelineCards{}
		if fmt.Sprintf("%+v", rows[i]) != fmt.Sprintf("%+v", want) {
			t.Errorf("row %d = %+v, want %+v", i, rows[i], want)
		}
	}
}

// The wait figures come from the gateway's series: the count is the rise of
// the cumulative count (a restart counted from zero again), the quantiles
// those of each interval weighted by the requests in it.
func TestHoldWaitsReadTheGatewaysSeries(t *testing.T) {
	now := at(2 * time.Hour)
	from := now.Add(-6 * time.Hour)
	ts := func(m int) float64 { return float64(from.Add(time.Duration(m) * time.Minute).UnixMilli()) }
	// Before the window 10 had been held; 4 more at m=10, then a restart and
	// 2 at m=60, 5 at m=120. Deployment 77 is not asked about.
	f := &sharingFake{points: map[string][]dto.Point{
		"":     {{ts(-5), 10}, {ts(10), 14}, {ts(60), 2}, {ts(120), 7}},
		"0.5":  {{ts(10), 1000}, {ts(60), 2000}, {ts(120), 3000}},
		"0.95": {{ts(10), 4000}, {ts(60), 8000}, {ts(120), 30000}},
	}}
	got := holdWaits(t.Context(), f.series, []uint{1, 9}, from, now)
	w := got[1]
	if w.held != 11 {
		t.Fatalf("held = %d, want 4+2+5", w.held)
	}
	// Weights 4, 2, 5 of 11: the median is the interval that crosses 5.5.
	if w.p50 == nil || *w.p50 != 2000 || w.p95 == nil || *w.p95 != 30000 {
		t.Fatalf("p50 = %v p95 = %v, want 2000 and 30000", w.p50, w.p95)
	}
	if len(got) != 1 {
		t.Fatalf("figures of a deployment with no series or not asked about: %v", got)
	}
	f.calls = nil
	if none := holdWaits(t.Context(), f.series, nil, from, now); len(none) != 0 || len(f.calls) != 0 {
		t.Fatalf("no deployments = %v, asked %q", none, f.calls)
	}
}

// Where the deployments' instances are: a card two replicas hold listed
// once, a node no longer known kept by its id, an instance on no node
// nowhere, a node's instance with no card with none.
func TestCardsOfTheLiveInstances(t *testing.T) {
	f := &sharingFake{nodes: map[uint]activitymodel.NodeRef{5: {UUID: "n5", Name: "five"}}}
	placed := placementsOf([]activitymodel.LiveCards{
		{DeploymentID: 7, NodeID: 5, GPUs: []int{3, 1}},
		{DeploymentID: 7, NodeID: 5, GPUs: []int{1}},
		{DeploymentID: 7, NodeID: 999, GPUs: []int{1, 1}},
		{DeploymentID: 7, GPUs: []int{0}},
		{DeploymentID: 8, NodeID: 5},
	})
	cards, err := cardsOf(f, placed, []uint{7, 8, 9})
	if err != nil {
		t.Fatal(err)
	}
	line, _ := json.Marshal(cards)
	if string(line) != `{"7":[{"node_id":999,"node":"","gpus":[1]},{"node_id":5,"node_uuid":"n5","node":"five","gpus":[1,3]}],"8":[{"node_id":5,"node_uuid":"n5","node":"five","gpus":[]}]}` {
		t.Fatalf("cards = %s", line)
	}
	if want := []string{"nodes [5 999]"}; !slices.Equal(f.calls, want) {
		t.Errorf("asked %q, want %q", f.calls, want)
	}
	if none, err := cardsOf(f, placed, []uint{9}); err != nil || len(none) != 0 || len(f.calls) != 1 {
		t.Errorf("nothing placed = %v, %v, asked %q", none, err, f.calls)
	}
}
