package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

type nodeUninstallerStub struct {
	uninstall func(context.Context, provision.SSHProbeRequest) error
}

func (s nodeUninstallerStub) InstallSSH(context.Context, provision.SSHInstallRequest) (provision.SSHInstallReport, error) {
	return provision.SSHInstallReport{}, errors.New("unexpected install")
}

func (s nodeUninstallerStub) UninstallAgent(ctx context.Context, req provision.SSHProbeRequest) error {
	return s.uninstall(ctx, req)
}

func nodeDeleteFixture(t *testing.T) (*store.Store, *store.Node) {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	box, err := auth.NewSecretbox("node-delete-test")
	if err != nil {
		t.Fatal(err)
	}
	st.SetSecretbox(box)
	node, _, err := st.CreateNodePending("remove-me", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetNodeServerURL(node.UUID, "https://control.example"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetNodeSSHCredential(node.UUID, "compute.example", 2222, "operator", store.NodeSSHSecrets{Password: "secret-test-password"}); err != nil {
		t.Fatal(err)
	}
	image, err := st.UpsertImage(&store.Image{ImageRef: "example/image:node-delete", Engine: "vllm", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertImageNode(&store.ImageNode{ImageVersionID: image.ID, NodeID: node.ID, State: store.ImageStatePresent}); err != nil {
		t.Fatal(err)
	}
	return st, node
}

func assertNodeDeleteImageRows(t *testing.T, st *store.Store, node *store.Node, want int) {
	t.Helper()
	rows, err := st.ImageNodesForNode(node.ID)
	if err != nil || len(rows) != want {
		t.Fatalf("image rows = %v, err = %v, want %d rows", rows, err, want)
	}
}

// announcedNodeDeletions follows st's NodeFleetTopic and answers, each time
// it is called, the nodes announced deleted since the last call: what the
// subscribers that forget a node's session and memory act on
// (app/node_forget.go). The announcement is published after the commit,
// before the handler answers.
func announcedNodeDeletions(t *testing.T, st *store.Store) func() []uint {
	t.Helper()
	sub := st.Bus.Subscribe(64, store.NodeFleetTopic)
	t.Cleanup(sub.Close)
	return func() []uint {
		var out []uint
		for {
			select {
			case ev := <-sub.C():
				if c, ok := store.NodeFleetChangeOf(ev); ok && c.Kind == store.NodeDeleted {
					out = append(out, c.NodeID)
				}
			default:
				return out
			}
		}
	}
}

func deleteNodeRequest(h *apiHandlers, uuid, query string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/nodes/"+uuid+query, nil)
	req = withNodeRecoveryURLParam(req, "uuid", uuid)
	rec := httptest.NewRecorder()
	h.deleteNode(rec, req)
	return rec
}

func TestDeleteNodeUninstallsBeforeRemovingRecords(t *testing.T) {
	st, node := nodeDeleteFixture(t)
	deleted := announcedNodeDeletions(t, st)
	uninstalled := false
	h := apiHandlers{d: Deps{Store: st, NodeInstaller: nodeUninstallerStub{uninstall: func(_ context.Context, req provision.SSHProbeRequest) error {
		if req.Host != "compute.example" || req.Port != 2222 || req.User != "operator" || req.Password != "secret-test-password" || req.ServerURL != "https://control.example" {
			t.Error("uninstall did not receive the node's stored endpoint, credentials and server URL")
		}
		// The token picks this node's agent on a host that runs several.
		if req.Token == "" || req.Token != node.Token {
			t.Error("uninstall did not receive the node's token")
		}
		if _, _, err := st.GetNodeSSHCredential(node.UUID); err != nil {
			t.Errorf("credentials removed before uninstall: %v", err)
		}
		if got := deleted(); len(got) != 0 {
			t.Errorf("nodes %v announced deleted before the uninstall completed", got)
		}
		uninstalled = true
		return nil
	}}}}
	rec := deleteNodeRequest(&h, node.UUID, "")
	if got := deleted(); rec.Code != http.StatusOK || !uninstalled || len(got) != 1 || got[0] != node.ID {
		t.Fatalf("status=%d, uninstalled=%v announced deleted=%v body=%s", rec.Code, uninstalled, got, rec.Body.String())
	}
	var response map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || len(response) != 2 || response["status"] != "deleted" || response["agent_uninstalled"] != true {
		t.Fatalf("unexpected response: %s (%v)", rec.Body.String(), err)
	}
	if _, err := st.NodeByUUID(node.UUID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("node still exists: %v", err)
	}
	assertNodeDeleteImageRows(t, st, node, 0)
}

func TestDeleteNodeRetainsRecordsWhenUninstallFails(t *testing.T) {
	st, node := nodeDeleteFixture(t)
	deleted := announcedNodeDeletions(t, st)
	h := apiHandlers{d: Deps{Store: st, NodeInstaller: nodeUninstallerStub{uninstall: func(context.Context, provision.SSHProbeRequest) error {
		return errors.New("SSH command failed after stopping the service")
	}}}}
	rec := deleteNodeRequest(&h, node.UUID, "")
	if got := deleted(); len(got) != 0 {
		t.Fatalf("a failed uninstall announced nodes %v deleted", got)
	}
	var response map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	const detail = "SSH command failed after stopping the service"
	const explanation = "agent uninstall over SSH was not confirmed; node and SSH credentials retained. Fix SSH and retry, or uninstall the agent manually and use force=true to remove only its management record: " + detail
	params, ok := response["params"].(map[string]any)
	if rec.Code != http.StatusConflict || len(response) != 3 || response["code"] != "NODE_UNINSTALL_UNCONFIRMED" || response["error"] != explanation || !ok || len(params) != 1 || params["detail"] != detail {
		t.Fatalf("uninstall failure must retain node, got status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, err := st.GetNodeSSHCredential(node.UUID); err != nil {
		t.Fatalf("retry credentials lost: %v", err)
	}
	if strings.Contains(rec.Body.String(), "secret-test-password") {
		t.Fatal("response exposed SSH password")
	}
	assertNodeDeleteImageRows(t, st, node, 1)
}

func TestDeleteNodeWithoutSSHRequiresExplicitForce(t *testing.T) {
	for _, configured := range []bool{true, false} {
		t.Run(fmt.Sprintf("uninstaller-configured=%t", configured), func(t *testing.T) {
			st, node := nodeDeleteFixture(t)
			if err := st.DeleteNodeSSHCredential(node.UUID); err != nil {
				t.Fatal(err)
			}
			st.SetSecretbox(nil)
			deleted := announcedNodeDeletions(t, st)
			h := apiHandlers{d: Deps{Store: st}}
			if configured {
				h.d.NodeInstaller = nodeUninstallerStub{uninstall: func(context.Context, provision.SSHProbeRequest) error {
					t.Fatal("uninstall must not run without SSH credentials")
					return nil
				}}
			}
			rec := deleteNodeRequest(&h, node.UUID, "")
			var response map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			const explanation = "normal deletion requires saved SSH credentials to uninstall the agent; node retained. Configure SSH and retry, or uninstall the agent manually and use force=true to remove only its management record"
			if got := deleted(); rec.Code != http.StatusConflict || len(response) != 2 || response["code"] != "NODE_DELETE_SSH_REQUIRED" || response["error"] != explanation || len(got) != 0 {
				t.Fatalf("ordinary delete status=%d announced deleted=%v body=%s", rec.Code, got, rec.Body.String())
			}
			if _, err := st.NodeByUUID(node.UUID); err != nil {
				t.Fatalf("ordinary deletion removed node without uninstall: %v", err)
			}
			assertNodeDeleteImageRows(t, st, node, 1)

			rec = deleteNodeRequest(&h, node.UUID, "?force=true")
			response = nil
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if got := deleted(); rec.Code != http.StatusOK || len(response) != 2 || response["status"] != "deleted" || response["agent_uninstalled"] != false || len(got) != 1 || got[0] != node.ID {
				t.Fatalf("explicit force status=%d announced deleted=%v body=%s", rec.Code, got, rec.Body.String())
			}
			assertNodeDeleteImageRows(t, st, node, 0)
		})
	}
}

func TestDeleteNodeForceSkipsSavedSSH(t *testing.T) {
	st, node := nodeDeleteFixture(t)
	h := apiHandlers{d: Deps{Store: st, NodeInstaller: nodeUninstallerStub{uninstall: func(context.Context, provision.SSHProbeRequest) error {
		t.Fatal("force removal must skip SSH uninstall")
		return nil
	}}}}
	rec := deleteNodeRequest(&h, node.UUID, "?force=true")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"agent_uninstalled":false`) {
		t.Fatalf("force removal must disclose no uninstall: %d %s", rec.Code, rec.Body.String())
	}
	assertNodeDeleteImageRows(t, st, node, 0)
}

func TestDeleteNodeRetainsUnreadableSSHCredentials(t *testing.T) {
	st, node := nodeDeleteFixture(t)
	wrongBox, err := auth.NewSecretbox("different-encryption-key")
	if err != nil {
		t.Fatal(err)
	}
	st.SetSecretbox(wrongBox)
	h := apiHandlers{d: Deps{Store: st, NodeInstaller: nodeUninstallerStub{uninstall: func(context.Context, provision.SSHProbeRequest) error {
		t.Fatal("uninstall must not run with unreadable credentials")
		return nil
	}}}}
	rec := deleteNodeRequest(&h, node.UUID, "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"code":"NODE_UNINSTALL_UNCONFIRMED"`) {
		t.Fatalf("unreadable credential status=%d body=%s", rec.Code, rec.Body.String())
	}
	retained, err := st.NodeByUUID(node.UUID)
	if err != nil || !retained.HasSSHCredential {
		t.Fatalf("credential presence was lost: node=%+v err=%v", retained, err)
	}
	assertNodeDeleteImageRows(t, st, node, 1)
}

func TestDeleteNodeStillRejectsInstances(t *testing.T) {
	for _, hasSSH := range []bool{true, false} {
		t.Run(fmt.Sprintf("saved-ssh=%t", hasSSH), func(t *testing.T) {
			st, node := nodeDeleteFixture(t)
			if !hasSSH {
				if err := st.DeleteNodeSSHCredential(node.UUID); err != nil {
					t.Fatal(err)
				}
			}
			// An instance whose deployment row is gone (every instance
			// belongs to one, ADR 0099 decision 1, so one that serves a
			// deployment answers NODE_IN_USE instead).
			if err := st.DB().Create(&store.Instance{TenantID: store.DefaultTenantID, DeploymentID: 999999, UUID: "busy", NodeID: node.ID, State: proto.InstRunning}).Error; err != nil {
				t.Fatal(err)
			}
			h := apiHandlers{d: Deps{Store: st, NodeInstaller: nodeUninstallerStub{uninstall: func(context.Context, provision.SSHProbeRequest) error {
				t.Fatal("busy node was uninstalled")
				return nil
			}}}}
			// Before an uninstall the handler refuses; with force nothing is
			// uninstalled and the deletion's transaction refuses alike.
			const want = `{"code":"NODE_DELETE_HAS_INSTANCES","error":"stop deployments before deleting the node","params":{"instance_count":1}}`
			for _, query := range []string{"", "?force=true"} {
				if rec := deleteNodeRequest(&h, node.UUID, query); rec.Code != http.StatusConflict || strings.TrimSpace(rec.Body.String()) != want {
					t.Fatalf("busy node %s = %d %s\nwant %s", query, rec.Code, rec.Body, want)
				}
			}
			assertNodeDeleteImageRows(t, st, node, 1)
		})
	}
}

func TestDeleteNodeForceWithoutSSHRetainsRecordsWhenCleanupFails(t *testing.T) {
	st, node := nodeDeleteFixture(t)
	if err := st.DeleteNodeSSHCredential(node.UUID); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Exec(`CREATE TRIGGER reject_node_delete BEFORE DELETE ON nodes BEGIN SELECT RAISE(ABORT, 'injected delete failure'); END`).Error; err != nil {
		t.Fatal(err)
	}
	deleted := announcedNodeDeletions(t, st)
	h := apiHandlers{d: Deps{Store: st}}
	rec := deleteNodeRequest(&h, node.UUID, "?force=true")
	if got := deleted(); rec.Code != http.StatusConflict || strings.Contains(rec.Body.String(), "agent uninstalled") || len(got) != 0 {
		t.Fatalf("cleanup failure status=%d announced deleted=%v body=%s", rec.Code, got, rec.Body.String())
	}
	if _, err := st.NodeByUUID(node.UUID); err != nil {
		t.Fatalf("failed cleanup removed the node: %v", err)
	}
	assertNodeDeleteImageRows(t, st, node, 1)
}

func TestDeleteNodeValidatesForceAndMissingNode(t *testing.T) {
	st, node := nodeDeleteFixture(t)
	h := apiHandlers{d: Deps{Store: st}}
	for _, query := range []string{"?force=", "?force=maybe", "?force=true&force=false"} {
		if rec := deleteNodeRequest(&h, node.UUID, query); rec.Code != http.StatusBadRequest {
			t.Errorf("%s status=%d", query, rec.Code)
		}
	}
	if rec := deleteNodeRequest(&h, "not-found", "?force=true"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing node status=%d", rec.Code)
	}
}

func TestDeleteNodeRetainsRecordsWhenDatabaseCleanupFails(t *testing.T) {
	st, node := nodeDeleteFixture(t)
	if err := st.DB().Exec(`CREATE TRIGGER reject_node_delete BEFORE DELETE ON nodes BEGIN SELECT RAISE(ABORT, 'injected delete failure'); END`).Error; err != nil {
		t.Fatal(err)
	}
	h := apiHandlers{d: Deps{Store: st, NodeInstaller: nodeUninstallerStub{uninstall: func(context.Context, provision.SSHProbeRequest) error { return nil }}}}
	rec := deleteNodeRequest(&h, node.UUID, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("database failure returned %d: %s", rec.Code, rec.Body.String())
	}
	if _, _, err := st.GetNodeSSHCredential(node.UUID); err != nil {
		t.Fatalf("transaction did not preserve credentials: %v", err)
	}
	assertNodeDeleteImageRows(t, st, node, 1)
}

func TestDeleteNodeRouteRequiresAuthentication(t *testing.T) {
	st, node := nodeDeleteFixture(t)
	router := Router(Deps{Store: st})
	for _, query := range []string{"", "?force=true"} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/v1/nodes/%s%s", node.UUID, query), nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated delete status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
}

func TestNodeDeleteKeepsAgentWhileCacheDeletionUnconfirmed(t *testing.T) {
	st, node := nodeDeleteFixture(t)
	model, err := st.UpsertModel(&store.Model{Source: "local", SourceID: "pending-removal", Name: "pending-removal"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: node.ID, State: proto.MFDeleting, Path: "/models/pending"}); err != nil {
		t.Fatal(err)
	}
	h := apiHandlers{d: Deps{Store: st, NodeInstaller: nodeUninstallerStub{uninstall: func(context.Context, provision.SSHProbeRequest) error {
		t.Error("agent uninstalled before pending deletion check")
		return nil
	}}}}
	// Without force the handler refuses before the uninstall; with force
	// nothing is uninstalled and the deletion's transaction refuses alike.
	for _, query := range []string{"", "?force=true"} {
		rec := deleteNodeRequest(&h, node.UUID, query)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"code":"CACHE_DELETION_PENDING"`) {
			t.Fatalf("%s status=%d body=%s", query, rec.Code, rec.Body.String())
		}
	}
	if _, err := st.NodeByUUID(node.UUID); err != nil {
		t.Fatal(err)
	}
	assertNodeDeleteImageRows(t, st, node, 1)
}

func sharedNodeRemovalFixture(t *testing.T, st *store.Store, node *store.Node) (*store.Storage, *store.ModelFile) {
	t.Helper()
	storage := evictionStorage(t, st, proto.StorageNFS, node)
	model, err := st.UpsertModel(&store.Model{Source: "local", SourceID: "shared-removal", Name: "shared-removal"})
	if err != nil {
		t.Fatal(err)
	}
	file, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, StorageID: storage.ID, State: proto.MFPresent, Path: "weights"})
	if err != nil {
		t.Fatal(err)
	}
	return storage, file
}

func TestNodeDeleteKeepsSharedRemovalWriter(t *testing.T) {
	st, node := nodeDeleteFixture(t)
	storage, file := sharedNodeRemovalFixture(t, st, node)
	pending, err := st.BeginStorageFileRemoval(storage, file, node.ID, "original-mount", "pending-shared")
	if err != nil {
		t.Fatal(err)
	}
	uninstalls := 0
	h := apiHandlers{d: Deps{Store: st, NodeInstaller: nodeUninstallerStub{uninstall: func(context.Context, provision.SSHProbeRequest) error {
		uninstalls++
		return nil
	}}}}
	for _, query := range []string{"", "?force=true"} {
		rec := deleteNodeRequest(&h, node.UUID, query)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"code":"CACHE_DELETION_PENDING"`) {
			t.Errorf("%s status=%d body=%s", query, rec.Code, rec.Body.String())
		}
	}
	if uninstalls != 0 {
		t.Errorf("uninstall called %d times for the pending shared writer", uninstalls)
	}
	got, err := st.ModelFileByID(file.ID)
	if err != nil || got.State != proto.MFDeleting || got.TransferID != pending.TransferID || got.RemovalNodeID != node.ID {
		t.Fatalf("pending shared operation was changed: %+v %v", got, err)
	}
	if _, _, err := st.GetNodeSSHCredential(node.UUID); err != nil {
		t.Fatalf("pending writer lost its credentials: %v", err)
	}
}

func TestNodeDeleteBlocksNewSharedRemovalWhileUninstalling(t *testing.T) {
	st, node := nodeDeleteFixture(t)
	storage, file := sharedNodeRemovalFixture(t, st, node)
	uninstalls := 0
	h := apiHandlers{d: Deps{Store: st, NodeInstaller: nodeUninstallerStub{uninstall: func(context.Context, provision.SSHProbeRequest) error {
		uninstalls++
		if _, err := st.BeginStorageFileRemoval(storage, file, node.ID, "original-mount", "during-uninstall"); !errors.Is(err, store.ErrCacheDeletionPending) {
			t.Errorf("starting a shared removal during uninstall: %v", err)
		}
		return errors.New("uninstall interrupted")
	}}}}
	rec := deleteNodeRequest(&h, node.UUID, "")
	if rec.Code != http.StatusConflict || uninstalls != 1 {
		t.Fatalf("status=%d uninstalls=%d body=%s", rec.Code, uninstalls, rec.Body.String())
	}
	got, err := st.ModelFileByID(file.ID)
	if err != nil || got.State != proto.MFPresent || got.TransferID != file.TransferID || got.RemovalNodeID != 0 {
		t.Fatalf("uninstall overlap changed the shared copy: %+v %v", got, err)
	}
	if _, err := st.BeginStorageFileRemoval(storage, file, node.ID, "original-mount", "after-uninstall"); err != nil {
		t.Fatalf("uninstall reservation leaked: %v", err)
	}
}

func TestNodeDeletePreventsNewRemovalForTheDeletedWriter(t *testing.T) {
	st, node := nodeDeleteFixture(t)
	storage, file := sharedNodeRemovalFixture(t, st, node)
	h := apiHandlers{d: Deps{Store: st}}
	if rec := deleteNodeRequest(&h, node.UUID, "?force=true"); rec.Code != http.StatusOK {
		t.Fatalf("node deletion status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := st.BeginStorageFileRemoval(storage, file, node.ID, "original-mount", "lost-writer"); !errors.Is(err, store.ErrStateChanged) {
		t.Errorf("starting a shared removal after deleting its writer: %v", err)
	}
	got, err := st.ModelFileByID(file.ID)
	if err != nil || got.State != proto.MFPresent || got.RemovalNodeID != 0 {
		t.Fatalf("shared file was changed after node deletion: %+v %v", got, err)
	}
}

func TestNodeDeleteReservesCacheBeforeUninstall(t *testing.T) {
	st, node := nodeDeleteFixture(t)
	h := apiHandlers{d: Deps{Store: st, NodeInstaller: nodeUninstallerStub{uninstall: func(context.Context, provision.SSHProbeRequest) error {
		if release, ok := st.TryEvictNodeCache(node.ID); ok {
			release()
			t.Error("cache deletion can start during agent uninstall")
		}
		return errors.New("uninstall interrupted")
	}}}}
	rec := deleteNodeRequest(&h, node.UUID, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("status=%d", rec.Code)
	}
	if release, ok := st.TryEvictNodeCache(node.ID); !ok {
		t.Fatal("uninstall error leaked cache reservation")
	} else {
		release()
	}
}

func TestNodeDeleteBusyCacheReturnsProductError(t *testing.T) {
	st, node := nodeDeleteFixture(t)
	release, ok := st.TryPinNodeCaches([]uint{node.ID})
	if !ok {
		t.Fatal("could not reserve node cache for launch")
	}
	defer release()
	h := apiHandlers{d: Deps{Store: st, NodeInstaller: nodeUninstallerStub{uninstall: func(context.Context, provision.SSHProbeRequest) error {
		t.Fatal("busy node was uninstalled")
		return nil
	}}}}
	for _, query := range []string{"", "?force=true"} {
		rec := deleteNodeRequest(&h, node.UUID, query)
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusConflict || len(body) != 2 || body["code"] != "NODE_DELETE_CACHE_BUSY" || body["error"] != "node cache is busy; retry node deletion later" {
			t.Errorf("%s status=%d body=%s", query, rec.Code, rec.Body.String())
		}
	}
	if _, err := st.NodeByUUID(node.UUID); err != nil {
		t.Fatal(err)
	}
	assertNodeDeleteImageRows(t, st, node, 1)
}
