package diagnostics

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

func startupManager(t *testing.T, now time.Time, src *fakeSources) *Manager {
	t.Helper()
	m, _, _ := newManager(t)
	termForCollections(t, m, time.Second)
	m.now = func() time.Time { return now }
	src.nodeTar = map[string][]byte{}
	m.SetSources(src)
	return m
}

// A startup collection reaches back to where the startup began, whether it
// succeeded or not and whatever the default window is.
func TestStartupCollectionWindow(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	for name, c := range map[string]struct {
		records StartupRecords
		want    time.Time
	}{
		"the oldest instance, whatever its state": {StartupRecords{CreatedAt: ago(100 * time.Hour), Instances: []StartupInstance{
			{UUID: "a", State: proto.InstRunning, CreatedAt: ago(5 * time.Hour)},
			{UUID: "b", State: proto.InstStarting, CreatedAt: ago(time.Minute)},
			{UUID: "c", State: proto.InstFailed, CreatedAt: ago(90 * time.Hour)},
		}}, ago(90*time.Hour + startupLead)},
		"no instance yet: the deployment": {StartupRecords{CreatedAt: ago(20 * time.Hour)}, ago(20*time.Hour + startupLead)},
		"never less than the default":     {StartupRecords{CreatedAt: ago(5 * time.Minute)}, ago(DefaultBundleWindow)},
		"never more than the bound":       {StartupRecords{CreatedAt: ago(30 * 24 * time.Hour)}, ago(MaxBundleWindow)},
		"every instance runs": {StartupRecords{CreatedAt: ago(100 * time.Hour), Instances: []StartupInstance{
			{UUID: "a", State: proto.InstRunning, CreatedAt: ago(30 * time.Hour)},
			{UUID: "b", State: proto.InstRunning, CreatedAt: ago(40 * time.Hour)},
		}}, ago(40*time.Hour + startupLead)},
	} {
		t.Run(name, func(t *testing.T) {
			m := startupManager(t, now, &fakeSources{startup: map[uint]StartupRecords{7: c.records}})
			b, err := m.StartBundle(context.Background(), BundleRequest{DeploymentIDs: []uint{7}, Startup: true})
			if err != nil {
				t.Fatal(err)
			}
			waitBundle(t, m, b.ID)
			if !b.From.Equal(c.want) || !b.To.Equal(now) {
				t.Fatalf("window = %s – %s, want %s – %s", b.From, b.To, c.want, now)
			}
		})
	}
	// A window the caller gives is kept.
	m := startupManager(t, now, &fakeSources{startup: map[uint]StartupRecords{7: {CreatedAt: ago(20 * time.Hour)}}})
	b, err := m.StartBundle(context.Background(), BundleRequest{DeploymentIDs: []uint{7}, Startup: true, From: ago(2 * time.Hour), To: ago(time.Hour)})
	if err != nil || !b.From.Equal(ago(2*time.Hour)) || !b.To.Equal(ago(time.Hour)) {
		t.Fatalf("window = %s – %s (%v)", b.From, b.To, err)
	}
	waitBundle(t, m, b.ID)
}

// The scope holds the instances that are gone but for their events, and the
// nodes of a deployment that is still being prepared.
func TestStartupCollectionScope(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	src := &fakeSources{
		startup: map[uint]StartupRecords{7: {CreatedAt: now.Add(-2 * time.Hour), PreparationNodes: []string{"n-prep", "n-a"}, Instances: []StartupInstance{
			{UUID: "leader", State: proto.InstFailed, NodeUUID: "n-a", CreatedAt: now.Add(-time.Hour)},
		}}},
		named: []StartupInstance{{UUID: "leader", NodeUUID: "n-a"}, {UUID: "follower", NodeUUID: "n-b"}, {UUID: "unplaced"}},
	}
	m := startupManager(t, now, src)
	b, err := m.StartBundle(context.Background(), BundleRequest{DeploymentIDs: []uint{7}, Startup: true})
	if err != nil {
		t.Fatal(err)
	}
	waitBundle(t, m, b.ID)
	if !slices.Equal(b.Instances, []string{"follower", "leader", "unplaced"}) || !slices.Equal(b.Nodes, []string{"n-a", "n-b", "n-prep"}) {
		t.Fatalf("instances = %v, nodes = %v", b.Instances, b.Nodes)
	}
	// A node the caller names is the only one asked.
	b, err = m.StartBundle(context.Background(), BundleRequest{DeploymentIDs: []uint{7}, NodeUUIDs: []string{"n-pick"}, Startup: true})
	if err != nil || !slices.Equal(b.Nodes, []string{"n-pick"}) {
		t.Fatalf("nodes = %v (%v)", b.Nodes, err)
	}
	waitBundle(t, m, b.ID)
}

// A deployment with more replicas than a collection reads is not refused:
// the replicas that did not start are in it, running ones fill the rest.
func TestStartupCollectionOverTheInstanceBoundKeepsWhatFailed(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	var instances []StartupInstance
	for i := range MaxBundleInstances + 5 {
		instances = append(instances, StartupInstance{UUID: fmt.Sprintf("run-%03d", i), State: proto.InstRunning, NodeUUID: fmt.Sprintf("n-%03d", i), CreatedAt: now.Add(-time.Hour)})
	}
	instances = append(instances, StartupInstance{UUID: "broken", State: proto.InstFailed, NodeUUID: "n-broken", CreatedAt: now.Add(-time.Minute)})
	m := startupManager(t, now, &fakeSources{startup: map[uint]StartupRecords{7: {Instances: instances}},
		named: []StartupInstance{{UUID: "run-000", NodeUUID: "n-000"}, {UUID: "gone", NodeUUID: "n-gone"}}})
	b, err := m.StartBundle(context.Background(), BundleRequest{DeploymentIDs: []uint{7}, Startup: true})
	if err != nil {
		t.Fatal(err)
	}
	waitBundle(t, m, b.ID)
	if len(b.Instances) != MaxBundleInstances || !slices.Contains(b.Instances, "broken") || !slices.Contains(b.Instances, "gone") ||
		len(b.Nodes) != MaxBundleNodes || !slices.Contains(b.Nodes, "n-broken") || !slices.Contains(b.Nodes, "n-gone") {
		t.Fatalf("%d instances %v, %d nodes %v", len(b.Instances), b.Instances, len(b.Nodes), b.Nodes)
	}
}

// Days of scaling remove more instances than a collection reads; the ones the
// deployment has now are in it all the same.
func TestStartupCollectionKeepsPresentInstancesBesideRemovedOnes(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	records := StartupRecords{Instances: []StartupInstance{
		{UUID: "run-1", State: proto.InstRunning, NodeUUID: "n-1", CreatedAt: now.Add(-5 * 24 * time.Hour)},
		{UUID: "run-2", State: proto.InstRunning, NodeUUID: "n-2", CreatedAt: now.Add(-time.Hour)},
	}}
	named := []StartupInstance{{UUID: "run-2", NodeUUID: "n-2"}}
	for i := range MaxBundleInstances {
		named = append(named, StartupInstance{UUID: fmt.Sprintf("gone-%02d", i), NodeUUID: "n-1"})
	}
	m := startupManager(t, now, &fakeSources{startup: map[uint]StartupRecords{7: records}, named: named})
	b, err := m.StartBundle(context.Background(), BundleRequest{DeploymentIDs: []uint{7}, Startup: true})
	if err != nil {
		t.Fatal(err)
	}
	waitBundle(t, m, b.ID)
	if !slices.Contains(b.Instances, "run-1") || !slices.Contains(b.Instances, "run-2") || !slices.Contains(b.Instances, "gone-00") ||
		len(b.Instances) != maxRemovedInstances+2 || !slices.Equal(b.Nodes, []string{"n-1", "n-2"}) {
		t.Fatalf("%d instances %v, nodes %v", len(b.Instances), b.Instances, b.Nodes)
	}
}
