package store

import (
	"context"
	"maps"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
)

// The live instances that read a shared storage through its mount, per node:
// not the ended ones, and not a node cache's local copy (ADR 0116 decision
// 4).
func TestLiveReadersByNodeCountsOnlyLiveReadsThroughTheMount(t *testing.T) {
	st := newTestStore(t)
	share, err := st.CreateStorage(&Storage{Name: "share", Type: proto.StorageNFSCache, AllNodes: true,
		Path: "/mnt/share", Export: "nfs.test:/share", CachePath: "/var/cache/share"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	other, err := st.CreateStorage(&Storage{Name: "other", Type: proto.StorageNFS, AllNodes: true,
		Path: "/mnt/other", Export: "nfs.test:/other"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nodes := []Node{{UUID: "n1", Hostname: "n1"}, {UUID: "n2", Hostname: "n2"}}
	if err := st.db.Select("uuid", "hostname").Create(&nodes).Error; err != nil {
		t.Fatal(err)
	}
	model := Model{Name: "m", Source: "local", SourceID: "m", Revision: "local"}
	if err := st.db.Create(&model).Error; err != nil {
		t.Fatal(err)
	}
	files := []ModelFile{
		{ModelID: model.ID, StorageID: share.ID, State: proto.MFPresent, Path: "m"},                      // the share's row
		{ModelID: model.ID, StorageID: share.ID, NodeID: nodes[1].ID, State: proto.MFPresent, Path: "m"}, // n2's cache
		{ModelID: model.ID, StorageID: other.ID, State: proto.MFPresent, Path: "m"},
	}
	if err := st.db.Create(&files).Error; err != nil {
		t.Fatal(err)
	}
	dep := Deployment{Name: "svc", ServedName: "svc", ModelID: model.ID}
	if _, err := st.CreateDeployment(&dep); err != nil {
		t.Fatal(err)
	}
	if err := st.db.Create(&[]StorageNodeState{
		{StorageID: share.ID, NodeID: nodes[0].ID, State: proto.StorageStateReady, Path: share.Path},
		{StorageID: other.ID, NodeID: nodes[1].ID, State: proto.StorageStateReady, Path: other.Path},
	}).Error; err != nil {
		t.Fatal(err)
	}
	reader := func(uuid string, node Node, state string, file ModelFile) (*Instance, []InstanceModelFile) {
		hostPath := file.Path
		if file.NodeID == 0 {
			root := share.Path
			if file.StorageID == other.ID {
				root = other.Path
			}
			hostPath = root + "/" + file.Path
		}
		return &Instance{UUID: uuid, DeploymentID: dep.ID, NodeID: node.ID, State: state},
			[]InstanceModelFile{{ModelID: model.ID, ModelFileID: file.ID, HostPath: hostPath}}
	}
	var instances []*Instance
	var reads [][]InstanceModelFile
	for _, r := range []struct {
		uuid  string
		node  Node
		state string
		file  ModelFile
	}{
		{"running-on-n1", nodes[0], proto.InstRunning, files[0]},
		{"starting-on-n1", nodes[0], proto.InstStarting, files[0]},
		{"failed-on-n1", nodes[0], proto.InstFailed, files[0]},
		{"cache-on-n2", nodes[1], proto.InstRunning, files[1]},
		{"other-on-n2", nodes[1], proto.InstRunning, files[2]},
	} {
		inst, read := reader(r.uuid, r.node, r.state, r.file)
		instances, reads = append(instances, inst), append(reads, read)
	}
	if err := st.CreateInstances(context.Background(), instances, reads); err != nil {
		t.Fatal(err)
	}
	got, err := st.LiveReadersByNode(share.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[uint]int{nodes[0].ID: 2}; !maps.Equal(got, want) {
		t.Fatalf("readers = %v, want %v", got, want)
	}

	// The plan reaches the storage's files through idx_mf_shared_path, not
	// by scanning model_files.
	sql := st.db.ToSQL(func(tx *gorm.DB) *gorm.DB {
		var rows []struct{ NodeID, Instances uint }
		return liveReads(tx).Where("model_files.storage_id = ? AND model_files.node_id = 0", share.ID).
			Select("instances.node_id AS node_id, COUNT(DISTINCT instances.id) AS instances").
			Group("instances.node_id").Scan(&rows)
	})
	var plan []struct{ Detail string }
	if err := st.db.Raw("EXPLAIN QUERY PLAN " + sql).Scan(&plan).Error; err != nil {
		t.Fatal(err)
	}
	var details []string
	for _, p := range plan {
		details = append(details, p.Detail)
	}
	joined := strings.Join(details, "; ")
	t.Logf("plan: %s", joined)
	if !strings.Contains(joined, "idx_mf_shared_path") {
		t.Fatalf("plan = %s, want model_files read through idx_mf_shared_path", joined)
	}
}

// A download parked while its storage is remounted shows why until its next
// report, of its own transfer only (ADR 0116 decision 5).
func TestAParkedDownloadSaysTheStorageIsBeingRemounted(t *testing.T) {
	st, _, node, ref := downloadTransferFixture(t)
	row, err := st.PrepareModelDownload(ref, "test/download")
	if err != nil {
		t.Fatal(err)
	}
	report := func(state, transferID, code string) string {
		t.Helper()
		if err := st.UpdateModelFileStatus(node.ID, proto.ModelFileStatus{Key: ModelFileKey(row.ID), State: state, TransferID: transferID,
			TransferErrorCode: code, Acquisition: proto.ModelAcquireDownload}); err != nil {
			t.Fatal(err)
		}
		got, err := st.ModelFileByID(row.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.State + " " + got.TransferErrorCode
	}
	if got := report(proto.MFPending, "old-transfer", proto.ErrorStorageRemounting); got != proto.MFPending+" " {
		t.Fatalf("another transfer's report: %s", got)
	}
	if got := report(proto.MFPending, row.TransferID, proto.ErrorStorageRemounting); got != proto.MFPending+" "+proto.ErrorStorageRemounting {
		t.Fatalf("parked: %s", got)
	}
	if got := report(proto.MFDownloading, row.TransferID, ""); got != proto.MFDownloading+" " {
		t.Fatalf("resumed: %s", got)
	}
}
