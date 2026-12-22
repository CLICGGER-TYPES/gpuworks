package api

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const slurmEntryUnwritable = `{"code":"INTERNAL_ERROR","error":"injected write failure"}`

// wantSlurmEntryLeft checks that the entry is still there, whether it is
// revoked, and how many nodes it has left.
func wantSlurmEntryLeft(t *testing.T, st *store.Store, uuid, after string, revoked bool, nodes int64) {
	t.Helper()
	entry, err := st.SlurmClusterByUUID(uuid)
	if err != nil {
		t.Fatalf("after %s: the entry: %v", after, err)
	}
	var left int64
	if err := st.DB().Model(&store.Node{}).Where("slurm_cluster_id > 0 AND slurm_cluster_id = ?", entry.ID).Count(&left).Error; err != nil {
		t.Fatal(err)
	}
	if (entry.RevokedAt != nil) != revoked || left != nodes {
		t.Fatalf("after %s: revoked %v with %d nodes, want revoked %v with %d", after, entry.RevokedAt != nil, left, revoked, nodes)
	}
}

// failNthRead fails one read of a table: the *nth from when it is set; zero
// fails none.
func failNthRead(t *testing.T, st *store.Store, table *string, nth *int) {
	t.Helper()
	const name = "test:slurm_entry_delete_read_failure"
	if err := st.DB().Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		if *nth == 0 || tx.Statement.Table != *table {
			return
		}
		if *nth--; *nth == 0 {
			_ = tx.AddError(errors.New("injected read failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DB().Callback().Query().Remove(name) })
}

// failSlurmDeletes fails every delete of a Slurm entry's row while *failing
// is set.
func failSlurmDeletes(t *testing.T, st *store.Store, failing *bool) {
	t.Helper()
	const name = "test:slurm_entry_delete_failure"
	if err := st.DB().Callback().Delete().Before("gorm:delete").Register(name, func(tx *gorm.DB) {
		if *failing && tx.Statement.Table == "slurm_clusters" {
			_ = tx.AddError(errors.New("injected write failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DB().Callback().Delete().Remove(name) })
}

func slurmNodeRow(t *testing.T, st *store.Store, name string) store.Node {
	t.Helper()
	var node store.Node
	if err := st.DB().Where("slurm_node = ?", name).First(&node).Error; err != nil {
		t.Fatal(err)
	}
	return node
}

// The option is judged before the entry is looked up, and what keeps the
// nodes in the order online agents, instances, deployments. Each refusal's
// whole body; none revokes the entry or deletes a node.
func TestDeleteSlurmClusterRefusalOrder(t *testing.T) {
	rig := newTokenRig(t)
	uuid, _ := enrolledSlurmNode(t, rig, "gpu-1", "gpu-2")
	del := func(target string) *httptest.ResponseRecorder {
		return rig.do(rig.session, http.MethodDelete, slurmEntriesPath+"/"+target, "")
	}
	for _, query := range []string{"?with_offline_nodes=maybe", "?with_offline_nodes=", "?with_offline_nodes=true&with_offline_nodes=true"} {
		wantSlurmAnswer(t, del("missing"+query), "a missing entry with "+query, http.StatusBadRequest, slurmRefusal("with_offline_nodes", "must be a single boolean"))
	}
	for _, query := range []string{"", "?with_offline_nodes=false", "?with_offline_nodes=true"} {
		wantSlurmAnswer(t, del("missing"+query), "a missing entry with "+query, http.StatusNotFound, lifecycleMissing)
	}

	first := slurmNodeRow(t, rig.st, "gpu-1")
	dep, err := createDeployment(rig.st, &store.Deployment{Name: "pinned", ServedName: "pinned", NodeID: first.ID, NodeIDs: fmt.Sprintf("[%d]", first.ID), State: store.DeployStopped})
	if err != nil {
		t.Fatal(err)
	}
	holdInstance(t, rig.st, "gpu-2", "running")
	setState := func(state string) {
		t.Helper()
		if err := rig.st.DB().Model(&store.Node{}).Where("id = ?", first.ID).Update("state", state).Error; err != nil {
			t.Fatal(err)
		}
	}
	setState(store.NodeStateOnline)
	for _, query := range []string{"", "?with_offline_nodes=false"} {
		wantSlurmAnswer(t, del(uuid+query), "an entry with nodes"+query, http.StatusConflict,
			`{"code":"SLURM_CLUSTER_HAS_NODES","error":"remove the cluster's nodes first","params":{"node_count":2}}`)
	}
	refused := func(why, answer string) {
		t.Helper()
		wantSlurmAnswer(t, del(uuid+"?with_offline_nodes=true"), why, http.StatusConflict, answer)
		wantSlurmEntryLeft(t, rig.st, uuid, why, false, 2)
	}
	refused("an agent online", `{"code":"SLURM_CLUSTER_NODES_ONLINE","error":"agents of the cluster are still connected: uninstall them first","params":{"count":1}}`)
	setState(store.NodeStateOffline)
	refused("a node with an instance", `{"code":"SLURM_CLUSTER_NODES_HAVE_INSTANCES","error":"some nodes of the cluster have instances: stop their deployments first","params":{"count":1}}`)
	if err := rig.st.DB().Model(&store.Instance{}).Where("uuid = ?", "inst-gpu-2").Update("state", "removing").Error; err != nil {
		t.Fatal(err)
	}
	refused("a node a deployment names", fmt.Sprintf(`{"code":"SLURM_CLUSTER_NODES_IN_USE","error":"deployments name nodes of the cluster: delete them first","params":{"count":1,"deployment_count":1,"deployments":[{"id":%d,"instances":0,"name":"pinned","state":"stopped"}]}}`, dep.ID))
}

// The deployments that name the nodes are every tenant's; the refusal names
// those of the caller's and only counts the others.
func TestDeleteSlurmClusterNamesTheCallersDeployments(t *testing.T) {
	rig := newTokenRig(t)
	uuid, _ := enrolledSlurmNode(t, rig, "gpu-1")
	node := slurmNodeRow(t, rig.st, "gpu-1")
	mine, theirs := referencedByTwoTenants(t, rig.st, func(dep *store.Deployment) {
		dep.NodeID, dep.NodeIDs = node.ID, fmt.Sprintf("[%d]", node.ID)
	})
	h := &apiHandlers{slurm: slurmcluster.New(), d: Deps{Store: rig.st}}
	req := as(httptest.NewRequest(http.MethodDelete, slurmEntriesPath+"/"+uuid+"?with_offline_nodes=true", nil), defaultTenantMember)
	rec := httptest.NewRecorder()
	h.deleteSlurmCluster(rec, withNodeRecoveryURLParam(req, "uuid", uuid))
	wantSlurmAnswer(t, rec, "nodes two tenants name", http.StatusConflict,
		fmt.Sprintf(`{"code":"SLURM_CLUSTER_NODES_IN_USE","error":"deployments name nodes of the cluster: delete them first","params":{"count":1,"deployment_count":2,"deployments":[{"id":%d,"instances":0,"name":"mine","state":"stopped"}],"other_tenants":1}}`, mine.ID))
	wantSlurmEntryLeft(t, rig.st, uuid, "the refusal", false, 1)
	assertDeploymentsStay(t, rig.st, mine, theirs)
}

// What a deletion that fails halfway answers and leaves: nothing changed
// until the entry is revoked, then a revoked entry with the nodes not yet
// deleted, which the same request finishes. What the server remembers of the
// entry is kept until its row is gone.
func TestDeleteSlurmClusterFailuresLeaveWhatWasNotDeleted(t *testing.T) {
	rig := newTokenRig(t)
	uuid, _ := enrolledSlurmNode(t, rig, "gpu-1", "gpu-2")
	entry, err := rig.st.SlurmClusterByUUID(uuid)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	h := &apiHandlers{slurm: slurmcluster.New(), d: Deps{Store: rig.st, Log: slog.New(slog.NewTextHandler(&log, nil))}}
	var codes [2]string
	for i := range codes {
		if codes[i], err = h.slurm.IssueSetupCode(entry.ID); err != nil {
			t.Fatal(err)
		}
	}
	del := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodDelete, slurmEntriesPath+"/"+uuid+"?with_offline_nodes=true", nil)
		rec := httptest.NewRecorder()
		h.deleteSlurmCluster(rec, withNodeRecoveryURLParam(req, "uuid", uuid))
		return rec
	}
	table, nth, unwritable, undeletable := "", 0, false, false
	failNthRead(t, rig.st, &table, &nth)
	failSlurmWrites(t, rig.st, &unwritable)
	failSlurmDeletes(t, rig.st, &undeletable)

	// The entry; the nodes and deployments among the blockers; the nodes to
	// delete; the deployments that name them.
	for _, read := range []struct {
		table string
		nth   int
	}{{"slurm_clusters", 1}, {"nodes", 1}, {"deployments", 1}, {"nodes", 2}, {"deployments", 2}} {
		table, nth = read.table, read.nth
		what := fmt.Sprintf("a failed read %d of %s", read.nth, read.table)
		wantSlurmAnswer(t, del(), what, http.StatusInternalServerError, slurmEntryUnreadable)
		wantSlurmEntryLeft(t, rig.st, uuid, what, false, 2)
	}
	unwritable = true
	wantSlurmAnswer(t, del(), "a failed revocation", http.StatusInternalServerError, slurmEntryUnwritable)
	unwritable = false
	wantSlurmEntryLeft(t, rig.st, uuid, "a failed revocation", false, 2)

	// The deletion of the first node reads the nodes a third time. Any
	// failure to delete a node is a conflict.
	table, nth = "nodes", 3
	wantSlurmAnswer(t, del(), "a failed node deletion", http.StatusConflict, `{"code":"CONFLICT","error":"injected read failure"}`)
	wantSlurmEntryLeft(t, rig.st, uuid, "a failed node deletion", true, 2)

	second := slurmNodeRow(t, rig.st, "gpu-2")
	if err := rig.st.DB().Create(&store.ModelFile{ModelID: 1, StorageID: 1, NodeID: second.ID, State: proto.MFDeleting}).Error; err != nil {
		t.Fatal(err)
	}
	wantSlurmAnswer(t, del(), "a refused second node", http.StatusConflict,
		fmt.Sprintf(`{"code":"CACHE_DELETION_PENDING","error":%q}`, store.ErrCacheDeletionPending.Error()))
	wantSlurmEntryLeft(t, rig.st, uuid, "a refused second node", true, 1)
	if left := slurmNodeRow(t, rig.st, "gpu-2"); left.ID != second.ID || log.Len() != 0 {
		t.Fatalf("node left = %d, want %d; logged %q", left.ID, second.ID, log.String())
	}
	if err := rig.st.DB().Where("node_id = ?", second.ID).Delete(&store.ModelFile{}).Error; err != nil {
		t.Fatal(err)
	}

	undeletable = true
	wantSlurmAnswer(t, del(), "a failed deletion of the entry", http.StatusInternalServerError, slurmEntryUnwritable)
	undeletable = false
	wantSlurmEntryLeft(t, rig.st, uuid, "a failed deletion of the entry", true, 0)
	if !strings.Contains(log.String(), `msg="slurm cluster nodes deleted with their entry" cluster=hpc nodes=1`) {
		t.Fatalf("logged %q", log.String())
	}
	if id, ok := h.slurm.TakeSetupCode(codes[0]); !ok || id != entry.ID {
		t.Fatal("a failed deletion forgot the entry's one-time code")
	}

	if rec := del(); rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("the deletion sent again = %d %s", rec.Code, rec.Body)
	}
	if _, err := rig.st.SlurmClusterByUUID(uuid); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the entry = %v, want it deleted", err)
	}
	if _, ok := h.slurm.TakeSetupCode(codes[1]); ok {
		t.Fatal("a one-time code outlived its entry")
	}
}
