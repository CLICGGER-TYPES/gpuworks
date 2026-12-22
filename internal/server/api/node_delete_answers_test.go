package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	nodeDeleted      = `{"status":"deleted","agent_uninstalled":true}`
	nodeRemovedOnly  = `{"status":"deleted","agent_uninstalled":false}`
	nodeSSHRequired  = `{"code":"NODE_DELETE_SSH_REQUIRED","error":"normal deletion requires saved SSH credentials to uninstall the agent; node retained. Configure SSH and retry, or uninstall the agent manually and use force=true to remove only its management record"}`
	nodeCachePending = `{"code":"CACHE_DELETION_PENDING","error":%q}`
	deleteForce      = "?force=true"
	deleteWithIdle   = "?delete_stopped_deployments=true"
)

func nodeUninstallUnconfirmed(detail string) string {
	return fmt.Sprintf(`{"code":"NODE_UNINSTALL_UNCONFIRMED","error":"agent uninstall over SSH was not confirmed; node and SSH credentials retained. Fix SSH and retry, or uninstall the agent manually and use force=true to remove only its management record: %s","params":{"detail":%q}}`, detail, detail)
}

func nodeCleanupFailed(detail string) string {
	return fmt.Sprintf(`{"code":"NODE_DELETE_CLEANUP_FAILED","error":"agent uninstalled, but node record cleanup failed: %s","params":{"detail":%q}}`, detail, detail)
}

// nodeDeletion is a node with a saved credential, the DELETE /nodes/{uuid}
// that removes it, and the agent uninstall it asks for: uninstalls counts
// them, uninstall is what one does, nil for one that succeeds.
type nodeDeletion struct {
	t          *testing.T
	st         *store.Store
	node       *store.Node
	h          *apiHandlers
	announced  func() []uint
	uninstalls int
	uninstall  func(context.Context) error
}

func newNodeDeletion(t *testing.T) *nodeDeletion {
	t.Helper()
	f := &nodeDeletion{t: t}
	f.st, f.node = nodeDeleteFixture(t)
	f.announced = announcedNodeDeletions(t, f.st)
	f.h = &apiHandlers{d: Deps{Store: f.st, NodeInstaller: nodeUninstallerStub{uninstall: func(ctx context.Context, _ provision.SSHProbeRequest) error {
		f.uninstalls++
		if f.uninstall != nil {
			return f.uninstall(ctx)
		}
		return nil
	}}}}
	return f
}

func (f *nodeDeletion) want(uuid, query string, status int, body string) {
	f.t.Helper()
	if rec := deleteNodeRequest(f.h, uuid, query); rec.Code != status || strings.TrimSpace(rec.Body.String()) != body {
		f.t.Fatalf("DELETE %s%s = %d %s\nwant %d %s", uuid, query, rec.Code, rec.Body, status, body)
	}
}

// wantKept says the node, its credential and its image rows are all still
// there, no deletion was announced, and its cache is not left reserved.
func (f *nodeDeletion) wantKept() {
	f.t.Helper()
	if node, err := f.st.NodeByUUID(f.node.UUID); err != nil || !node.HasSSHCredential {
		f.t.Errorf("node = %+v, %v; want it kept with its credential", node, err)
	}
	assertNodeDeleteImageRows(f.t, f.st, f.node, 1)
	if got := f.announced(); len(got) != 0 {
		f.t.Errorf("nodes %v were announced deleted", got)
	}
	f.wantReleased()
}

func (f *nodeDeletion) wantReleased() {
	f.t.Helper()
	release, ok := f.st.TryEvictNodeCache(f.node.ID)
	if !ok {
		f.t.Error("the node's cache is still reserved")
		return
	}
	release()
}

// deployment is a stopped deployment that names the node; edit changes it
// before it is written.
func (f *nodeDeletion) deployment(name string, edit func(*store.Deployment)) *store.Deployment {
	f.t.Helper()
	row := &store.Deployment{Name: name, ServedName: name, NodeID: f.node.ID, NodeIDs: fmt.Sprintf("[%d]", f.node.ID), State: store.DeployStopped}
	if edit != nil {
		edit(row)
	}
	dep, err := createDeployment(f.st, row)
	if err != nil {
		f.t.Fatal(err)
	}
	return dep
}

// deletingFile is a cached model on the node whose deletion its agent has
// not confirmed.
func (f *nodeDeletion) deletingFile() (*store.ModelFile, error) {
	model, err := f.st.UpsertModel(&store.Model{Source: "local", SourceID: "leaving", Name: "leaving"})
	if err != nil {
		return nil, err
	}
	return f.st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: f.node.ID, State: proto.MFDeleting, Path: "/models/leaving"})
}

// failNodeDelete fails the last write of a deletion, the node's own row,
// while *failing is true.
func (f *nodeDeletion) failNodeDelete(failing *bool) {
	f.t.Helper()
	if err := f.st.DB().Callback().Delete().Before("gorm:delete").Register("test:node_delete_write", func(tx *gorm.DB) {
		if *failing && tx.Statement.Table == "nodes" {
			_ = tx.AddError(errors.New("injected write failure"))
		}
	}); err != nil {
		f.t.Fatal(err)
	}
}

// A node that everything keeps is refused for one thing at a time, in this
// order: the query, the node, the deployments that use it, the instances on
// it, its reserved cache, a cache deletion not confirmed, the missing
// credential, the missing uninstaller. None of them uninstalls or deletes
// anything.
func TestNodeDeleteRefusalOrder(t *testing.T) {
	f := newNodeDeletion(t)
	installer := f.h.d.NodeInstaller
	f.h.d.NodeInstaller = nil
	dep := f.deployment("idle", nil)
	// Its deployment row is gone, so only the instance keeps the node.
	if err := f.st.DB().Create(&store.Instance{TenantID: store.DefaultTenantID, DeploymentID: 999999, UUID: "stray", NodeID: f.node.ID, State: proto.InstRunning}).Error; err != nil {
		t.Fatal(err)
	}
	// Rows only waiting to be removed are not counted.
	for _, state := range []string{proto.InstRemoving, proto.InstPendingRemoval} {
		if err := f.st.DB().Create(&store.Instance{TenantID: store.DefaultTenantID, DeploymentID: 999999, UUID: "leaving-" + state, NodeID: f.node.ID, State: state}).Error; err != nil {
			t.Fatal(err)
		}
	}
	unpin, ok := f.st.TryPinNodeCaches([]uint{f.node.ID})
	if !ok {
		t.Fatal("could not reserve the node's cache for a launch")
	}
	file, err := f.deletingFile()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.DeleteNodeSSHCredential(f.node.UUID); err != nil {
		t.Fatal(err)
	}

	f.want("nobody", "?force=maybe&delete_stopped_deployments=maybe", http.StatusBadRequest,
		`{"code":"NODE_DELETE_FORCE_INVALID","error":"force must be a single boolean"}`)
	f.want("nobody", "?force=true&force=true&delete_stopped_deployments=maybe", http.StatusBadRequest,
		`{"code":"NODE_DELETE_FORCE_INVALID","error":"force must be a single boolean"}`)
	f.want("nobody", "?delete_stopped_deployments=maybe", http.StatusBadRequest,
		`{"code":"FIELD_INVALID","error":"delete_stopped_deployments must be a boolean","params":{"detail":"boolean","field":"delete_stopped_deployments"}}`)
	f.want("nobody", "", http.StatusNotFound, `{"code":"NOT_FOUND","error":"not found"}`)
	f.want(f.node.UUID, "", http.StatusConflict,
		fmt.Sprintf(`{"code":"NODE_IN_USE","error":"deployments use this node; stop or delete them first, or delete the node together with its stopped deployments","params":{"count":1,"deletable_with_deployments":true,"deployment_count":1,"deployments":[{"id":%d,"instances":0,"name":"idle","state":"stopped"}]}}`, dep.ID))
	f.want(f.node.UUID, deleteWithIdle, http.StatusConflict,
		`{"code":"NODE_DELETE_HAS_INSTANCES","error":"stop deployments before deleting the node","params":{"instance_count":1}}`)
	if err := f.st.DeleteInstance("stray"); err != nil {
		t.Fatal(err)
	}
	busy := `{"code":"NODE_DELETE_CACHE_BUSY","error":"node cache is busy; retry node deletion later"}`
	f.want(f.node.UUID, deleteWithIdle, http.StatusConflict, busy)
	// With nothing to uninstall the reservation is the first thing checked:
	// what uses the node is the deletion's own to refuse.
	f.want(f.node.UUID, deleteForce, http.StatusConflict, busy)
	unpin()
	f.want(f.node.UUID, deleteWithIdle, http.StatusConflict, fmt.Sprintf(nodeCachePending, store.ErrCacheDeletionPending.Error()))
	if err := f.st.DB().Delete(&store.ModelFile{}, file.ID).Error; err != nil {
		t.Fatal(err)
	}
	f.want(f.node.UUID, deleteWithIdle, http.StatusConflict, nodeSSHRequired)
	if _, err := f.st.SetNodeSSHCredential(f.node.UUID, "compute.example", 2222, "operator", store.NodeSSHSecrets{}); err != nil {
		t.Fatal(err)
	}
	f.want(f.node.UUID, deleteWithIdle, http.StatusConflict, nodeUninstallUnconfirmed("SSH agent uninstaller is not configured"))
	f.wantKept()
	assertDeploymentsStay(t, f.st, dep)

	f.h.d.NodeInstaller = installer
	f.want(f.node.UUID, deleteWithIdle, http.StatusOK, nodeDeleted)
	if got := f.announced(); f.uninstalls != 1 || !slices.Equal(got, []uint{f.node.ID}) {
		t.Fatalf("%d uninstalls, nodes %v announced deleted", f.uninstalls, got)
	}
	f.wantReleased()
	assertDeploymentsDeleted(t, f.st, dep)
}

// A read that fails before the uninstall is answered 409 with its own text,
// and nothing is uninstalled or deleted.
func TestNodeDeleteReadFailureAnswers(t *testing.T) {
	for _, table := range []string{"nodes", "node_ssh_credential", "deployments", "instances", "model_files"} {
		t.Run(table, func(t *testing.T) {
			f := newNodeDeletion(t)
			heal := (&storageDeleteFixture{t: t, st: f.st}).breakReads(table)
			f.want(f.node.UUID, "", http.StatusConflict, `{"code":"CONFLICT","error":"injected read failure"}`)
			heal()
			if f.uninstalls != 0 {
				t.Error("the agent was uninstalled")
			}
			f.wantKept()
		})
	}
}

// Credentials that cannot be read, a failed uninstall and one the client
// gave up on all leave the node as it was, with nothing reserved, so the
// deletion can be asked for again.
func TestNodeDeleteUninstallFailureLeavesTheNode(t *testing.T) {
	for _, tc := range []struct {
		name       string
		edit       func(f *nodeDeletion, cancel context.CancelFunc)
		detail     string
		uninstalls int
	}{
		{"credentials unreadable", func(f *nodeDeletion, _ context.CancelFunc) { f.st.SetSecretbox(nil) },
			"read node SSH credentials: ssh credential encryption is not configured", 0},
		{"uninstall failed", func(f *nodeDeletion, _ context.CancelFunc) {
			f.uninstall = func(context.Context) error { return errors.New("connection refused") }
		}, "connection refused", 1},
		// What the uninstall says is told as text only: it is not a missing
		// node to the client.
		{"uninstall found nothing", func(f *nodeDeletion, _ context.CancelFunc) {
			f.uninstall = func(context.Context) error { return store.ErrNotFound }
		}, "not found", 1},
		{"request canceled", func(f *nodeDeletion, cancel context.CancelFunc) {
			f.uninstall = func(ctx context.Context) error {
				cancel()
				<-ctx.Done()
				return ctx.Err()
			}
		}, "context canceled", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNodeDeletion(t)
			dep := f.deployment("idle", nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			tc.edit(f, cancel)
			req := httptest.NewRequest(http.MethodDelete, "/api/v1/nodes/"+f.node.UUID+deleteWithIdle, nil).WithContext(ctx)
			req = withNodeRecoveryURLParam(req, "uuid", f.node.UUID)
			rec := httptest.NewRecorder()
			f.h.deleteNode(rec, req)
			if want := nodeUninstallUnconfirmed(tc.detail); rec.Code != http.StatusConflict || strings.TrimSpace(rec.Body.String()) != want {
				t.Fatalf("delete = %d %s\nwant 409 %s", rec.Code, rec.Body, want)
			}
			if f.uninstalls != tc.uninstalls {
				t.Errorf("%d uninstalls ran, want %d", f.uninstalls, tc.uninstalls)
			}
			f.wantKept()
			assertDeploymentsStay(t, f.st, dep)
		})
	}
}

// A deletion that fails after the uninstall says the agent is gone; without
// an uninstall it is answered with its own text alone. Either way nothing
// goes, the managed directories stay, and force finishes it later.
func TestNodeDeleteWriteFailureLeavesTheRecords(t *testing.T) {
	const plain = `{"code":"CONFLICT","error":"injected write failure"}`
	for _, tc := range []struct {
		name, query, body string
		uninstalls        int
	}{
		{"after an uninstall", deleteWithIdle, nodeCleanupFailed("injected write failure"), 1},
		{"without one", deleteWithIdle + "&force=true", plain, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNodeDeletion(t)
			released := 0
			f.h.d.NodeSync = releasingNodeSync{release: func(uint) { released++ }}
			dep := f.deployment("stateful", withManagedDir(t))
			failing := true
			f.failNodeDelete(&failing)
			f.want(f.node.UUID, tc.query, http.StatusConflict, tc.body)
			if f.uninstalls != tc.uninstalls || released != 0 {
				t.Errorf("%d uninstalls and %d releases, want %d and none", f.uninstalls, released, tc.uninstalls)
			}
			f.wantKept()
			assertDeploymentsStay(t, f.st, dep)

			failing = false
			f.want(f.node.UUID, deleteWithIdle+"&force=true", http.StatusOK, nodeRemovedOnly)
			if f.uninstalls != tc.uninstalls || released != 1 {
				t.Errorf("after the retry %d uninstalls and %d releases, want %d and 1", f.uninstalls, released, tc.uninstalls)
			}
		})
	}
}

// What changed during the uninstall is found by the deletion itself: a node
// already gone is still a 404, a cache deletion begun meanwhile a 409, both
// saying that the agent was uninstalled.
func TestNodeDeleteChangedDuringUninstall(t *testing.T) {
	t.Run("node gone", func(t *testing.T) {
		f := newNodeDeletion(t)
		f.uninstall = func(context.Context) error { return f.st.DeleteNode(f.node.UUID) }
		f.want(f.node.UUID, "", http.StatusNotFound, nodeCleanupFailed("not found"))
		f.wantReleased()
	})
	t.Run("cache deletion", func(t *testing.T) {
		f := newNodeDeletion(t)
		f.uninstall = func(context.Context) error {
			_, err := f.deletingFile()
			return err
		}
		f.want(f.node.UUID, "", http.StatusConflict, nodeCleanupFailed(store.ErrCacheDeletionPending.Error()))
		f.wantKept()
	})
}

// A node a Kubernetes or a Slurm cluster brought in goes without an
// uninstall and without credentials, and what keeps it is refused by the
// deletion alone. The answer says agent_uninstalled though nothing was.
func TestNodeDeleteOfAClusterNodeUninstallsNothing(t *testing.T) {
	for _, column := range []string{"kube_cluster_id", "slurm_cluster_id"} {
		t.Run(column, func(t *testing.T) {
			f := newNodeDeletion(t)
			if err := f.st.DB().Model(&store.Node{}).Where("id = ?", f.node.ID).Update(column, 7).Error; err != nil {
				t.Fatal(err)
			}
			dep := f.deployment("idle", nil)
			f.want(f.node.UUID, "", http.StatusConflict,
				fmt.Sprintf(`{"code":"NODE_IN_USE","error":"deployments use this node; stop or delete them first, or delete the node together with its stopped deployments","params":{"count":1,"deletable_with_deployments":true,"deployment_count":1,"deployments":[{"id":%d,"instances":0,"name":"idle","state":"stopped"}]}}`, dep.ID))
			f.wantKept()
			if err := f.st.DeleteNodeSSHCredential(f.node.UUID); err != nil {
				t.Fatal(err)
			}
			f.want(f.node.UUID, deleteWithIdle, http.StatusOK, nodeDeleted)
			if f.uninstalls != 0 {
				t.Error("the agent of a cluster's node was uninstalled")
			}
			assertDeploymentsDeleted(t, f.st, dep)
		})
	}
}

func withManagedDir(t *testing.T) func(*store.Deployment) {
	t.Helper()
	snapshot, err := deploy.CatalogSelection{Dirs: []deploy.ManagedDir{{Name: "state", MountPath: "/state", LimitBytes: 1 << 20}}}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return func(d *store.Deployment) { d.CatalogSelectionSnapshot = string(snapshot) }
}

// The managed directories of the deployments that went with the node are
// released once the records are gone and while its cache is still reserved;
// a deployment without any is not asked about.
func TestNodeDeleteReleasesManagedDirsOnceTheRecordsAreGone(t *testing.T) {
	for query, body := range map[string]string{deleteWithIdle: nodeDeleted, deleteWithIdle + "&force=true": nodeRemovedOnly} {
		t.Run(query, func(t *testing.T) {
			f := newNodeDeletion(t)
			first, plain, second := f.deployment("first", withManagedDir(t)), f.deployment("plain", nil), f.deployment("second", withManagedDir(t))
			var released []uint
			f.h.d.NodeSync = releasingNodeSync{release: func(id uint) {
				released = append(released, id)
				if _, err := f.st.NodeByUUID(f.node.UUID); !errors.Is(err, store.ErrNotFound) {
					t.Errorf("released before the node was gone (%v)", err)
				}
				assertDeploymentsDeleted(t, f.st, first, plain, second)
				if release, ok := f.st.TryEvictNodeCache(f.node.ID); ok {
					release()
					t.Error("released after the node's cache was given back")
				}
			}}
			f.want(f.node.UUID, query, http.StatusOK, body)
			slices.Sort(released)
			if !slices.Equal(released, []uint{first.ID, second.ID}) {
				t.Errorf("released the directories of %v, want %v", released, []uint{first.ID, second.ID})
			}
			f.wantReleased()
		})
	}
}
