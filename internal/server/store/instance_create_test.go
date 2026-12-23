package store

import (
	"context"
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// A replica generation is written whole or not at all: a rank that fails to
// insert takes the ranks before it with it, and nothing is announced. A clean
// write announces every rank after the commit.
func TestCreateInstancesWritesAGenerationWholeOrNotAtAll(t *testing.T) {
	st, err := Open(memdb.DSN(t, "store_create_instances_test"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	node, err := st.RegisterNode("gang-node", HashToken("gang-token"), "gang")
	if err != nil {
		t.Fatal(err)
	}
	dep, err := st.CreateDeployment(&Deployment{ModelID: 1, NodeID: node.ID, State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateInstance(&Instance{UUID: "taken", DeploymentID: dep.ID, NodeID: node.ID}); err != nil {
		t.Fatal(err)
	}
	sub := st.Bus.Subscribe(16, "instance")
	t.Cleanup(sub.Close)

	file, err := st.UpsertModelFile(&ModelFile{ModelID: 1, NodeID: node.ID, Path: "/opt/gpuworks/models/m", State: proto.MFPresent})
	if err != nil {
		t.Fatal(err)
	}
	reads := [][]InstanceModelFile{{{ModelID: 1, ModelFileID: file.ID, HostPath: "/opt/gpuworks/models/m"}}, {{ModelID: 1, ModelFileID: file.ID, HostPath: "/opt/gpuworks/models/m"}}}
	err = st.CreateInstances(context.Background(), []*Instance{
		{UUID: "leader", DeploymentID: dep.ID, NodeID: node.ID},
		{UUID: "taken", DeploymentID: dep.ID, NodeID: node.ID},
	}, reads)
	if err == nil {
		t.Fatal("a generation whose follower collides was written")
	}
	var leftover int64
	if err := st.DB().Model(&InstanceModelFile{}).Count(&leftover).Error; err != nil || leftover != 0 {
		t.Fatalf("model file records of the refused generation = %d err=%v, want rolled back", leftover, err)
	}
	if _, err := st.InstanceByUUID("leader"); err != ErrNotFound {
		t.Fatalf("leader of the refused generation = %v, want rolled back", err)
	}
	events, err := st.DeploymentEvents(dep.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if ev.InstanceUUID == "leader" {
			t.Fatalf("the refused leader left a timeline row: %+v", ev)
		}
	}
	select {
	case ev := <-sub.C():
		t.Fatalf("a refused generation was announced: %+v", ev)
	default:
	}

	if err := st.CreateInstances(context.Background(), []*Instance{
		{UUID: "leader", DeploymentID: dep.ID, NodeID: node.ID},
		{UUID: "follower", DeploymentID: dep.ID, NodeID: node.ID},
	}, reads); err != nil {
		t.Fatal(err)
	}
	for _, uuid := range []string{"leader", "follower"} {
		if inst, err := st.InstanceByUUID(uuid); err != nil || inst.State == "" {
			t.Fatalf("%s = %+v, %v", uuid, inst, err)
		}
		select {
		case ev := <-sub.C():
			if ev.Key != uuid {
				t.Fatalf("announced %q, want %q", ev.Key, uuid)
			}
		default:
			t.Fatalf("%s was not announced", uuid)
		}
	}
	leader, _ := st.InstanceByUUID("leader")
	recorded, err := st.InstanceModelFiles([]uint{leader.ID})
	if err != nil || len(recorded[leader.ID]) != 1 || recorded[leader.ID][0].HostPath != "/opt/gpuworks/models/m" || recorded[leader.ID][0].ModelFileID != file.ID {
		t.Fatalf("leader reads = %+v err=%v", recorded, err)
	}
	// Deleting the instance takes its records with it.
	if err := st.DeleteInstance("leader"); err != nil {
		t.Fatal(err)
	}
	if recorded, _ = st.InstanceModelFiles([]uint{leader.ID}); len(recorded[leader.ID]) != 0 {
		t.Fatalf("records outlived their instance: %+v", recorded)
	}
}

func TestInstanceModelReadReservationBlocksDeletion(t *testing.T) {
	f := newStorageFixture(t)
	file, err := f.st.UpsertModelFile(&ModelFile{ModelID: f.model.ID, StorageID: f.nfs.ID, Path: "weights", State: proto.MFPresent})
	if err != nil {
		t.Fatal(err)
	}
	ref := FileRef{ModelID: file.ModelID, StorageID: file.StorageID}
	f.report(t, f.n1, proto.StorageStatus{ID: f.nfs.ID, State: proto.StorageStateReady, Path: f.nfs.Path})
	releases, err := f.st.pinInstanceModelFiles(f.st.db, []*Instance{{NodeID: f.n1.ID}}, [][]InstanceModelFile{{{ModelID: file.ModelID, ModelFileID: file.ID, HostPath: f.nfs.Path + "/weights"}}})
	for _, release := range releases {
		defer release()
	}
	if err != nil || len(releases) != 1 {
		t.Fatalf("reader reservation: %d %v", len(releases), err)
	}
	if release, err := f.st.ReserveModelFileDeletion(ref); !errors.Is(err, ErrCacheDeletionPending) {
		if release != nil {
			release()
		}
		t.Fatalf("delete acquired a reserved model file: %v", err)
	}
}

func TestCreateInstancesRejectsStaleModelReads(t *testing.T) {
	f := newStorageFixture(t)
	f.report(t, f.n1, proto.StorageStatus{ID: f.nfs.ID, State: proto.StorageStateReady, Path: f.nfs.Path})
	shared, err := f.st.UpsertModelFile(&ModelFile{ModelID: f.model.ID, StorageID: f.nfs.ID, Path: "weights", State: proto.MFPresent})
	if err != nil {
		t.Fatal(err)
	}
	ref := FileRef{ModelID: f.model.ID, StorageID: f.local.ID, NodeID: f.n1.ID}
	old, err := f.st.UpsertModelFile(&ModelFile{ModelID: ref.ModelID, StorageID: ref.StorageID, NodeID: ref.NodeID, Path: f.local.Path + "/old", State: proto.MFRegistered})
	if err != nil {
		t.Fatal(err)
	}
	_, moved, err := f.st.RegisterLocalModel(f.model, ref, f.local.Path+"/new", 1, false)
	if err != nil || moved.ID != old.ID {
		t.Fatalf("re-registration changed file identity: %+v %v", moved, err)
	}
	create := func(file *ModelFile, host string) error {
		return f.st.CreateInstances(context.Background(), []*Instance{{UUID: "planned", DeploymentID: fixtureDeploymentID(t, f.st), NodeID: f.n1.ID}}, [][]InstanceModelFile{{{
			ModelID: file.ModelID, ModelFileID: file.ID, HostPath: host,
		}}})
	}
	if err := create(old, old.Path); !errors.Is(err, ErrStateChanged) {
		t.Fatalf("stale path: %v", err)
	}
	if err := f.st.setScannedModelFile(shared.ID, proto.MFMissing, 0); err != nil {
		t.Fatal(err)
	}
	if err := create(shared, f.nfs.Path+"/weights"); !errors.Is(err, ErrStateChanged) {
		t.Fatalf("stale ready state: %v", err)
	}
	if _, err := f.st.InstanceByUUID("planned"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("refused plan left an instance: %v", err)
	}
	if err := create(moved, moved.Path); err != nil {
		t.Fatalf("fresh local plan: %v", err)
	}
}

func TestCreateInstancesRequiresEveryDirectReaderMountReady(t *testing.T) {
	f := newStorageFixture(t)
	file, err := f.st.UpsertModelFile(&ModelFile{ModelID: f.model.ID, StorageID: f.nfs.ID, Path: "weights", State: proto.MFPresent})
	if err != nil {
		t.Fatal(err)
	}
	report := func(node *Node, state string) {
		f.report(t, node, proto.StorageStatus{ID: f.nfs.ID, Path: f.nfs.Path, State: state})
	}
	report(f.n1, proto.StorageStateReady)
	report(f.n2, proto.StorageStateReady)
	dep := fixtureDeploymentID(t, f.st)
	ranks := []*Instance{{UUID: "leader", DeploymentID: dep, NodeID: f.n1.ID}, {UUID: "follower", DeploymentID: dep, NodeID: f.n2.ID}}
	reads := make([][]InstanceModelFile, len(ranks))
	for i, rank := range ranks {
		loc, err := f.st.ModelLocation(f.model.ID, f.nfs.ID, rank.NodeID)
		if err != nil || !loc.Ready {
			t.Fatalf("plan: %+v %v", loc, err)
		}
		reads[i] = []InstanceModelFile{{ModelID: f.model.ID, ModelFileID: file.ID, HostPath: loc.HostPath}}
	}
	report(f.n2, proto.StorageStateFailed)
	if err := f.st.CreateInstances(context.Background(), ranks, reads); !errors.Is(err, ErrStateChanged) {
		t.Fatalf("stale plan: %v", err)
	}
	for _, rank := range ranks {
		if _, err := f.st.InstanceByUUID(rank.UUID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s persisted: %v", rank.UUID, err)
		}
	}
	report(f.n2, proto.StorageStateReady)
	if err := f.st.CreateInstances(context.Background(), ranks, reads); err != nil {
		t.Fatal(err)
	}
}
