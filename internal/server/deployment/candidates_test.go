package deployment

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// candidateSteps are the reads of one page, whatever the cluster's size.
var candidateSteps = []string{"read", "nodes", "awake", "sharing", "files 11", "instances", "requirements", "model 11", "image example/vllm:test"}

// newCandidatesFake is a cluster with one node of each status: n-1 has room,
// n-2 is busy, n-3 is offline, n-4 is another vendor's and n-5 is cordoned.
func newCandidatesFake() *clusterFake {
	f := newClusterFake(5)
	f.reqs = nodelabel.Requirements{nodelabel.KeyVendor: {"nvidia"}}
	f.awake = map[uint]map[int]bool{2: {0: true}}
	f.offline["n-3"] = true
	f.nodes[3].GPUVendor, f.nodes[3].GPUs[0].Vendor = "ascend", "ascend"
	f.nodes[4].Scheduling = store.NodeCordoned
	return f
}

func (f *clusterFake) candidates() *Candidates {
	return NewCandidates(CandidateDeps{Read: f, Store: f, Online: f.online, Resolve: f.Resolve})
}

func (f *clusterFake) page(t *testing.T, query CandidateQuery) (*CandidatePage, error) {
	t.Helper()
	pool, err := f.candidates().Of(7)
	if err != nil {
		t.Fatal(err)
	}
	return pool.Page(query)
}

func entryNames(entries []planning.PoolEntry) []string {
	names := []string{}
	for _, entry := range entries {
		names = append(names, fmt.Sprintf("%s %s %d", entry.Node.UUID, entry.Status, entry.Rank))
	}
	return names
}

// Every node is counted once whatever page is asked for; the page is cut
// from the entries that match, and the total counts those past it.
func TestCandidatesPage(t *testing.T) {
	all := []string{"n-1 room 1", "n-2 busy 2", "n-3 offline 0", "n-4 unmet 0", "n-5 cordoned 0"}
	for _, tc := range []struct {
		name  string
		query CandidateQuery
		total int
		want  []string
	}{
		{"all", CandidateQuery{Limit: 50}, 5, all},
		{"first page", CandidateQuery{Limit: 2}, 5, all[:2]},
		{"middle page", CandidateQuery{Offset: 2, Limit: 2}, 5, all[2:4]},
		{"last page", CandidateQuery{Offset: 4, Limit: 2}, 5, all[4:]},
		{"past the last", CandidateQuery{Offset: 5, Limit: 2}, 5, []string{}},
		{"one status", CandidateQuery{Limit: 2, Status: planning.PoolUnmet}, 1, all[3:4]},
		{"one status, past its last", CandidateQuery{Offset: 1, Limit: 2, Status: planning.PoolUnmet}, 1, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCandidatesFake()
			page, err := f.page(t, tc.query)
			if err != nil {
				t.Fatal(err)
			}
			f.wantCalls(t, candidateSteps...)
			if got := entryNames(page.Entries); page.Total != tc.total || !slices.Equal(got, tc.want) {
				t.Fatalf("page = %v of %d, want %v of %d", got, page.Total, tc.want, tc.total)
			}
			counts := map[planning.PoolStatus]int{planning.PoolRoom: 1, planning.PoolBusy: 1, planning.PoolUnmet: 1, planning.PoolCordoned: 1, planning.PoolOffline: 1}
			if page.Nodes != 5 || page.Strategy != store.PlacementSpread || !maps.Equal(page.Counts, counts) || !maps.Equal(page.UnmetByKey, map[string]int{nodelabel.KeyVendor: 1}) {
				t.Fatalf("page = %+v", page)
			}
		})
	}
}

// A status no node has is counted as zero, not left out.
func TestCandidatesCountEveryStatus(t *testing.T) {
	page, err := newClusterFake(1).page(t, CandidateQuery{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	want := map[planning.PoolStatus]int{planning.PoolRoom: 1, planning.PoolBusy: 0, planning.PoolUnmet: 0, planning.PoolCordoned: 0, planning.PoolOffline: 0}
	if !maps.Equal(page.Counts, want) || page.UnmetByKey == nil {
		t.Fatalf("counts = %v, unmet by key = %v", page.Counts, page.UnmetByKey)
	}
}

// A thousand nodes cost the reads of five.
func TestCandidatesReadInBulk(t *testing.T) {
	f := newClusterFake(1000)
	page, err := f.page(t, CandidateQuery{Limit: 50})
	if err != nil || page.Total != 1000 || len(page.Entries) != 50 {
		t.Fatalf("page = %+v, %v", page, err)
	}
	f.wantCalls(t, candidateSteps...)
}

// Without a hub a node is online when its stored state says so.
func TestCandidatesByTheStoredState(t *testing.T) {
	f := newClusterFake(2)
	f.offline["n-2"] = true
	f.nodes[0].State = store.NodeStateOffline
	pool, err := NewCandidates(CandidateDeps{Read: f, Store: f, Resolve: f.Resolve}).Of(7)
	if err != nil {
		t.Fatal(err)
	}
	page, err := pool.Page(CandidateQuery{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := entryNames(page.Entries), []string{"n-2 room 1", "n-1 offline 0"}; !slices.Equal(got, want) {
		t.Fatalf("entries = %v, want %v", got, want)
	}
}

// A node below the driver floor of the platform's own image is no candidate.
func TestCandidatesBelowTheDriverFloor(t *testing.T) {
	f := newClusterFake(2)
	f.nodes[0].GPUDriver, f.nodes[1].GPUDriver = "550.144.03", "580.126.09"
	f.images = map[string]store.Image{f.dep.Image: {ID: 1, ImageRef: f.dep.Image, Framework: "cuda", FrameworkVersion: "13.0", Source: "official"}}
	page, err := f.page(t, CandidateQuery{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := entryNames(page.Entries), []string{"n-2 room 1", "n-1 unmet 0"}; !slices.Equal(got, want) || page.UnmetByKey[planning.PoolUnmetDriver] != 1 {
		t.Fatalf("entries = %v, want %v; unmet by key = %v", got, want, page.UnmetByKey)
	}
}

// Only a deployment that does not exist is a missing one.
func TestCandidatesOfAnUnreadDeployment(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   uint
		err  error
		want restartRefusal
	}{
		{"missing", 99, nil, restartRefusal{kind: KindNotFound, is: store.ErrNotFound}},
		{"unreadable", 7, errLifecycleDisk, restartRefusal{kind: KindInternal, is: errLifecycleDisk}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCandidatesFake()
			f.errs["read"] = tc.err
			pool, err := f.candidates().Of(tc.id)
			if pool != nil {
				t.Fatalf("found %+v", pool)
			}
			tc.want.check(t, err)
			f.wantCalls(t, "read")
		})
	}
}

// Each read that fails, and the reads made by then. The model and the image
// are read while the pool is built, so a model that cannot be read does not
// stop the image's read, and is the one reported when both fail.
func TestCandidatesUnreadable(t *testing.T) {
	model := fmt.Sprintf("load deployment 7 model record 11: %v", errLifecycleDisk)
	for _, tc := range []struct {
		failing []string
		text    string
		steps   int
	}{
		{[]string{"nodes"}, errLifecycleDisk.Error(), 2},
		{[]string{"awake"}, errLifecycleDisk.Error(), 3},
		{[]string{"files"}, errLifecycleDisk.Error(), 5},
		{[]string{"instances"}, errLifecycleDisk.Error(), 6},
		{[]string{"requirements"}, errLifecycleDisk.Error(), 7},
		{[]string{"model"}, model, 9},
		{[]string{"image"}, errLifecycleDisk.Error(), 9},
		{[]string{"model", "image"}, model, 9},
	} {
		t.Run(fmt.Sprint(tc.failing), func(t *testing.T) {
			f := newCandidatesFake()
			for _, step := range tc.failing {
				f.errs[step] = errLifecycleDisk
			}
			page, err := f.page(t, CandidateQuery{Limit: 50})
			if page != nil || KindOf(err) != KindInternal || !errors.Is(err, errLifecycleDisk) || err.Error() != tc.text {
				t.Fatalf("page = %+v, err = %v (kind %d), want %q", page, err, KindOf(err), tc.text)
			}
			f.wantCalls(t, candidateSteps[:tc.steps]...)
		})
	}

	t.Run("sleepers", func(t *testing.T) {
		f := newCandidatesFake()
		f.sharing = []store.Deployment{{ID: 8, YieldPolicy: "idle"}}
		f.errs["sleepers"] = errLifecycleDisk
		_, err := f.page(t, CandidateQuery{Limit: 50})
		restartRefusal{kind: KindInternal, is: errLifecycleDisk}.check(t, err)
	})
	t.Run("placement", func(t *testing.T) {
		f := newCandidatesFake()
		f.dep.Placement = `{"tp":`
		_, err := f.page(t, CandidateQuery{Limit: 50})
		if KindOf(err) != KindInternal || err.Error() != "decode placement: unexpected end of JSON input" {
			t.Fatalf("err = %v (kind %d)", err, KindOf(err))
		}
		f.wantCalls(t, candidateSteps[:7]...)
	})
}

// Reads whose failure is not the answer's: networks that cannot be resolved
// leave a requirement on one unmet, and deployments that share cards that
// cannot be read reserve none.
func TestCandidatesIgnoredFailures(t *testing.T) {
	f := newClusterFake(1)
	f.reqs = nodelabel.Requirements{nodelabel.KeyComputeNetwork: {"1"}}
	page, err := f.page(t, CandidateQuery{Limit: 50})
	if err != nil || page.Counts[planning.PoolRoom] != 1 {
		t.Fatalf("resolved: page = %+v, %v", page, err)
	}
	f.errs["resolve"] = errLifecycleDisk
	page, err = f.page(t, CandidateQuery{Limit: 50})
	if err != nil || page.UnmetByKey[nodelabel.KeyComputeNetwork] != 1 {
		t.Fatalf("unresolved: page = %+v, %v", page, err)
	}

	f = newClusterFake(1)
	f.errs["sharing"] = errLifecycleDisk
	page, err = f.page(t, CandidateQuery{Limit: 50})
	if err != nil || page.Counts[planning.PoolRoom] != 1 {
		t.Fatalf("sharing unread: page = %+v, %v", page, err)
	}
}
