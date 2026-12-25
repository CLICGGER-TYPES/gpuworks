package slurmcluster

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster/slurmmodel"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var (
	_ EntryViewStore = (*store.SlurmClusterRepo)(nil)
	_ Targets        = (*provider.SlurmApplyTargets)(nil)
)

// accountsFake is a view store with cloud accounts; a read named in fail
// fails.
type accountsFake struct {
	fakeViewStore
	accounts []slurmmodel.Account
	fail     map[string]error
}

func (f *accountsFake) CloudAccounts() ([]slurmmodel.Account, error) {
	f.call("accounts")
	return f.accounts, f.fail["accounts"]
}

func (f *accountsFake) SlurmClusterNodeCounts() (map[uint]slurmmodel.NodeCounts, error) {
	if err := f.fail["counts"]; err != nil {
		return nil, err
	}
	return f.fakeViewStore.SlurmClusterNodeCounts()
}

// cloudFake answers for the cloud accounts and records what it was asked. A
// cluster absent from refused can be operated on; where the one named "listed"
// is, the cloud listing says.
type cloudFake struct {
	calls     []string
	list      provider.HPCClusterList
	listErr   error
	targetErr error
	refused   map[string]error
	waits     []context.Context
}

const fakeWait = 5 * time.Second

func (f *cloudFake) cloud() *Cloud {
	return &Cloud{
		Wait: fakeWait,
		Clusters: func(ctx context.Context, providerID uint, maxAge time.Duration) (provider.HPCClusterList, error) {
			f.calls = append(f.calls, fmt.Sprintf("clusters %d %v", providerID, maxAge))
			f.waits = append(f.waits, ctx)
			return f.list, f.listErr
		},
		Targets: func(providerID uint, listing func() (provider.HPCClusterList, error)) (Targets, error) {
			f.calls = append(f.calls, fmt.Sprint("targets ", providerID))
			if f.targetErr != nil {
				return nil, f.targetErr
			}
			return targetsFake{refused: f.refused, listing: listing}, nil
		},
	}
}

type targetsFake struct {
	refused map[string]error
	listing func() (provider.HPCClusterList, error)
}

// For answers for "listed" as provider.SlurmApplyTargets does for a cluster
// only the cloud's listing can tell about.
func (f targetsFake) For(clusterID string) (provider.SlurmApplyTarget, error) {
	err := f.refused[clusterID]
	if clusterID == "listed" {
		list, listErr := f.listing()
		switch {
		case errors.Is(listErr, provider.ErrListingPending):
			err = &provider.SlurmApplyNotApplicableError{Reason: messages.SlurmApplyReasonClusterListingPending}
		case listErr != nil || list.Access == provider.HPCAccessPermissionMissing:
			err = &provider.SlurmApplyNotApplicableError{Reason: messages.SlurmApplyReasonClusterListingFailed}
		}
	}
	if err != nil {
		return provider.SlurmApplyTarget{}, err
	}
	return provider.SlurmApplyTarget{ClusterID: clusterID}, nil
}

// madeFrom is an entry made from a cluster of a cloud account.
func madeFrom(id, account uint, cluster string) Cluster {
	return Cluster{ID: id, ProviderID: &account, ProviderClusterID: cluster}
}

// What the platform can do with an entry, and why not.
func TestOperationsOfAnEntry(t *testing.T) {
	revokedAt := time.Unix(1_800_000_000, 0)
	revoked := func(c Cluster) Cluster { c.RevokedAt = &revokedAt; return c }
	notSlurm := map[string]error{"c": &provider.SlurmApplyNotApplicableError{Reason: messages.SlurmApplyReasonNotSlurmCluster}}
	for _, tc := range []struct {
		name  string
		entry Cluster
		cloud *cloudFake // nil: no provider service
		want  Operations
	}{
		{"made by hand", Cluster{ID: 1}, &cloudFake{}, Operations{Blocked: messages.SlurmApplyReasonNoSource}},
		{"made by hand, no provider service", Cluster{ID: 1}, nil, Operations{Blocked: messages.SlurmApplyReasonNoSource}},
		{"no provider service", revoked(madeFrom(1, 3, "c")), nil, Operations{Blocked: messages.SlurmApplyReasonNoProvider}},
		{"the platform can", madeFrom(1, 3, "c"), &cloudFake{}, Operations{CanApply: true, CanRemove: true}},
		{"revoked", revoked(madeFrom(1, 3, "c")), &cloudFake{}, Operations{CanRemove: true, Blocked: messages.SlurmApplyReasonRevoked}},
		{"a cluster it cannot", madeFrom(1, 3, "c"), &cloudFake{refused: notSlurm}, Operations{Blocked: messages.SlurmApplyReasonNotSlurmCluster}},
		{"a revoked one it cannot", revoked(madeFrom(1, 3, "c")), &cloudFake{refused: notSlurm}, Operations{Blocked: messages.SlurmApplyReasonNotSlurmCluster}},
		{"a cluster it cannot tell of", madeFrom(1, 3, "c"), &cloudFake{refused: map[string]error{"c": errDisk}}, Operations{}},
		{"an account that is gone", madeFrom(1, 3, "c"), &cloudFake{targetErr: &provider.SlurmApplyNotApplicableError{Reason: messages.SlurmApplyReasonNoProvider}},
			Operations{Blocked: messages.SlurmApplyReasonNoProvider}},
		{"an unreadable account", revoked(madeFrom(1, 3, "c")), &cloudFake{targetErr: errDisk}, Operations{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := atClock(t)
			var cloud *Cloud
			if tc.cloud != nil {
				cloud = tc.cloud.cloud()
			}
			views, err := m.EntryViews(context.Background(), &accountsFake{}, cloud, []Cluster{tc.entry})
			if err != nil {
				t.Fatal(err)
			}
			if got := views[1].Operations; got != tc.want {
				t.Fatalf("operations = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// However many entries an account has, it is asked once for its clusters'
// compute nodes and once for their targets, whose listing is a wait of its
// own; every wait is over when the views are there.
func TestEntryViewsAskEachAccountOnce(t *testing.T) {
	m, _ := atClock(t)
	st := &accountsFake{accounts: []slurmmodel.Account{{ID: 4, Name: "b", Kind: "aliyun"}, {ID: 3, Name: "a", Kind: "aliyun"}}}
	cloud := &cloudFake{list: provider.HPCClusterList{Clusters: []provider.HPCClusterListing{{HPCCluster: provider.HPCCluster{ID: "empty"}, ComputeNodes: intp(0)}}}}
	rows := []Cluster{{ID: 1}, madeFrom(2, 3, "empty"), madeFrom(3, 4, "listed"), madeFrom(4, 5, "gone")}
	for id := uint(5); id < 100; id++ {
		rows = append(rows, madeFrom(id, 3, "c"))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	views, err := m.EntryViews(ctx, st, cloud.cloud(), rows)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"clusters 3 1m0s", "clusters 4 1m0s", "clusters 5 1m0s", "targets 3", "targets 4", "clusters 4 1m0s", "targets 5"}
	if !slices.Equal(cloud.calls, want) || st.calls["accounts"] != 1 {
		t.Fatalf("asked %q, accounts read %d times; want %q", cloud.calls, st.calls["accounts"], want)
	}
	for i, wait := range cloud.waits {
		if deadline, ok := wait.Deadline(); !ok || time.Until(deadline) > fakeWait || !errors.Is(wait.Err(), context.Canceled) {
			t.Fatalf("wait %d: deadline %v (%v), ended with %v", i, deadline, ok, wait.Err())
		}
	}
	// The compute node counts share one wait, a target's listing does not.
	if cloud.waits[0] != cloud.waits[1] || cloud.waits[0] != cloud.waits[2] || cloud.waits[0] == cloud.waits[3] {
		t.Fatal("the waits are not one for the counts and one per account's targets")
	}
	for id, account := range map[uint]slurmmodel.Account{1: {}, 2: st.accounts[1], 3: st.accounts[0], 4: {}, 99: st.accounts[1]} {
		if got := views[id].Account; got != account {
			t.Fatalf("entry %d: account %+v, want %+v", id, got, account)
		}
	}
	if len(views) != len(rows) || views[2].Waiting.Reason != WaitingNoComputeNodes || views[5].Waiting.Reason == WaitingNoComputeNodes {
		t.Fatalf("%d views; empty cluster %+v, another %+v", len(views), views[2].Waiting, views[5].Waiting)
	}
}

// A listing that failed, or answered for an account that may not list, counts
// no compute nodes, and is the entry's reason, as one still being read is.
func TestEntryViewsWithoutACloudListing(t *testing.T) {
	empty := []provider.HPCClusterListing{{HPCCluster: provider.HPCCluster{ID: "listed"}, ComputeNodes: intp(0)}}
	for name, cloud := range map[string]*cloudFake{
		"failed":     {list: provider.HPCClusterList{Clusters: empty}, listErr: errDisk},
		"pending":    {list: provider.HPCClusterList{Clusters: empty}, listErr: provider.ErrListingPending},
		"no listing": {list: provider.HPCClusterList{Clusters: empty, Access: provider.HPCAccessPermissionMissing}},
	} {
		m, _ := atClock(t)
		views, err := m.EntryViews(context.Background(), &accountsFake{}, cloud.cloud(), []Cluster{madeFrom(1, 3, "listed")})
		if err != nil {
			t.Fatal(err)
		}
		want := Operations{Blocked: messages.SlurmApplyReasonClusterListingFailed}
		if name == "pending" {
			want.Blocked = messages.SlurmApplyReasonClusterListingPending
		}
		if v := views[1]; v.Waiting.Reason == WaitingNoComputeNodes || v.Operations != want {
			t.Fatalf("%s: waiting %+v, operations %+v", name, v.Waiting, v.Operations)
		}
	}
}

// Unreadable accounts leave the entries without theirs; a view that cannot be
// derived fails before an account's targets are asked for. No entry reads
// nothing, and entries made by hand read no account.
func TestEntryViewsReads(t *testing.T) {
	m, _ := atClock(t)
	st := &accountsFake{accounts: []slurmmodel.Account{{ID: 3, Name: "a"}}, fail: map[string]error{"accounts": errDisk}}
	views, err := m.EntryViews(context.Background(), st, (&cloudFake{}).cloud(), []Cluster{madeFrom(1, 3, "c")})
	if err != nil || views[1].Account != (slurmmodel.Account{}) || !views[1].CanApply {
		t.Fatalf("unreadable accounts: %+v, %v", views[1], err)
	}

	cloud := &cloudFake{}
	st = &accountsFake{fail: map[string]error{"counts": errDisk}}
	if _, err := m.EntryViews(context.Background(), st, cloud.cloud(), []Cluster{madeFrom(1, 3, "c")}); !errors.Is(err, errDisk) || len(cloud.calls) != 0 || st.calls["accounts"] != 0 {
		t.Fatalf("err = %v, asked %q, accounts read %d times", err, cloud.calls, st.calls["accounts"])
	}

	st = &accountsFake{}
	if views, err := m.EntryViews(context.Background(), st, cloud.cloud(), nil); err != nil || len(views) != 0 || len(st.calls) != 0 {
		t.Fatalf("no entry: %v, %v, reads %v", views, err, st.calls)
	}
	if _, err := m.EntryViews(context.Background(), st, cloud.cloud(), []Cluster{{ID: 1}}); err != nil || st.calls["accounts"] != 0 || len(cloud.calls) != 0 {
		t.Fatalf("an entry made by hand: %v, accounts read %d times, asked %q", err, st.calls["accounts"], cloud.calls)
	}
}

// InStates keeps the entries States puts in one of the states, in their
// order; no state keeps them all and reads nothing.
func TestInStates(t *testing.T) {
	m, now := atClock(t)
	old := now.Add(-provider.EnrollmentStalledAfter - time.Hour)
	rows := []Cluster{
		{ID: 1, CreatedAt: old},
		{ID: 2, SlurmClusterName: "c", CreatedAt: old},
		{ID: 3, RevokedAt: now, CreatedAt: old},
		{ID: 4, CreatedAt: *now},
	}
	for _, tc := range []struct {
		states []provider.EnrollmentState
		want   []uint
	}{
		{nil, []uint{1, 2, 3, 4}},
		{[]provider.EnrollmentState{provider.EnrollmentStalled}, []uint{1}},
		{[]provider.EnrollmentState{provider.EnrollmentPending, provider.EnrollmentActive}, []uint{2, 4}},
		{[]provider.EnrollmentState{"invalid"}, []uint{}},
	} {
		states := map[string]bool{}
		for _, s := range tc.states {
			states[string(s)] = true
		}
		st := &accountsFake{}
		kept, err := m.InStates(st, rows, states)
		if err != nil {
			t.Fatal(err)
		}
		ids := []uint{}
		for _, c := range kept {
			ids = append(ids, c.ID)
		}
		if !reflect.DeepEqual(ids, tc.want) || (len(states) == 0 && len(st.calls) != 0) {
			t.Fatalf("in %v: %v, reads %v; want %v", tc.states, ids, st.calls, tc.want)
		}
	}
	st := &accountsFake{fail: map[string]error{"counts": errDisk}}
	if kept, err := m.InStates(st, rows, map[string]bool{"stalled": true}); !errors.Is(err, errDisk) || kept != nil {
		t.Fatalf("unreadable counts: %v, %v", kept, err)
	}
}
