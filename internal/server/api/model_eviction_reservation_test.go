package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/model/modelmetadata"
)

func TestModelEvictionKeepsDirectoryOwnerDuringRPC(t *testing.T) {
	st := modelEvictionStore(t, "owner")
	_, node := modelEvictionFixture(t, st)
	storage, err := st.StorageByID(st.DefaultLocalStorageID())
	if err != nil {
		t.Fatal(err)
	}
	oldPath, newPath := filepath.Join(storage.Path, "old"), filepath.Join(storage.Path, "new")
	var router http.Handler
	var token string
	var duringDelete func()
	router, token = modelEvictionRouter(t, st, func(_ context.Context, _ string, method string, params any) (json.RawMessage, error) {
		switch method {
		case proto.RPCNodeFileRemovalPrepare:
			p := params.(proto.ModelEvictParams)
			if p.StoragePath != oldPath || !p.ObserveStandalone {
				t.Fatalf("unexpected observation: %+v", p)
			}
			return json.Marshal(proto.NodeFileRemovalObservation{Identity: strings.Repeat("b", 64), Mount: testNodeRemovalMount, Directory: proto.NodeRemovalStandalone})
		case proto.RPCModelInspectDir:
			p := params.(map[string]any)
			path := p["path"].(string)
			storageID, _ := p["storage_id"].(uint)
			return json.Marshal(modelmetadata.DirInspection{Path: path, StorageID: storageID, SizeBytes: 10, Report: modelmetadata.Report{Entries: []modelmetadata.Entry{{Path: ".", Format: "transformers"}}}})
		case proto.RPCNodeFileRemoveConfirmed:
			if params.(proto.ConfirmedNodeFileRemovalParams).StoragePath != oldPath {
				t.Fatalf("unexpected target: %#v", params)
			}
			duringDelete()
			return acknowledgeCacheRemoval(params), nil
		default:
			return nil, fmt.Errorf("unexpected RPC %s", method)
		}
	})
	register := func(id, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/models/local", strings.NewReader(fmt.Sprintf(`{"node_uuid":%q,"path":%q,"source_id":%q}`, node.UUID, path, id)))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	rec := register("owner-x", oldPath)
	var owner struct{ ID uint }
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &owner) != nil || owner.ID == 0 {
		t.Fatalf("initial registration: %d %s", rec.Code, rec.Body)
	}
	duringDelete = func() {

		if got := register("owner-x", newPath); got.Code != http.StatusConflict {
			t.Fatalf("move during deletion: %d %s", got.Code, got.Body)
		}
		if got := register("owner-y", oldPath); got.Code != http.StatusConflict || !strings.Contains(got.Body.String(), "MODEL_FILE_PATH_OCCUPIED") {
			t.Fatalf("take over during deletion: %d %s", got.Code, got.Body)
		}
		if _, err := st.DeleteModel(owner.ID, false, store.PlatformProcess); !errors.Is(err, store.ErrCacheDeletionPending) {
			t.Fatalf("catalogue deletion during eviction: %v", err)
		}
	}
	path := fmt.Sprintf("/api/v1/models/%d/nodes/%s%s", owner.ID, node.UUID, confirmedFileQuery(t, st, owner.ID, node.ID))
	if got := modelEvictionRequest(t, router, token, path); got.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", got.Code, got.Body)
	}
	if got := register("owner-y", oldPath); got.Code != http.StatusCreated {
		t.Fatalf("register after deletion: %d %s", got.Code, got.Body)
	}
}

func TestModelEvictionPreservesAnotherNodesCompletion(t *testing.T) {
	st := modelEvictionStore(t, "report")
	model, first := modelEvictionFixture(t, st)
	second, err := st.RegisterNode("second", store.HashToken("second"), "second")
	if err != nil {
		t.Fatal(err)
	}
	a, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: first.ID, State: proto.MFPresent, Path: "/opt/gpuworks/models/weights"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: second.ID, State: proto.MFDownloading, Path: "weights"})
	if err != nil {
		t.Fatal(err)
	}
	router, token := modelEvictionRouter(t, st, func(_ context.Context, uuid, method string, params any) (json.RawMessage, error) {
		if uuid != first.UUID || method != proto.RPCNodeFileRemoveConfirmed {
			t.Fatalf("unexpected RPC %s %s", uuid, method)
		}
		if err := st.UpdateModelFileStatus(second.ID, proto.ModelFileStatus{Key: store.ModelFileKey(b.ID), State: proto.MFPresent, Path: "/opt/gpuworks/models/weights"}); err != nil {
			t.Fatal(err)
		}
		return acknowledgeCacheRemoval(params), nil
	})
	path := fmt.Sprintf("/api/v1/models/%d/nodes/%s%s", model.ID, first.UUID, confirmedFileQuery(t, st, model.ID, first.ID))
	if got := modelEvictionRequest(t, router, token, path); got.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", got.Code, got.Body)
	}
	if _, err := st.ModelFileByID(a.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleted file: %v", err)
	}
	if row, err := st.ModelFileByID(b.ID); err != nil || row.State != proto.MFPresent {
		t.Fatalf("other file: %+v %v", row, err)
	}
}

func TestModelStorageDeletionStopsWhenAnotherCacheRootMoves(t *testing.T) {
	st := modelEvictionStore(t, "moved-cache")
	model, first := modelEvictionFixture(t, st)
	second, err := st.RegisterNode("second", store.HashToken("second"), "second")
	if err != nil {
		t.Fatal(err)
	}
	cache := evictionStorage(t, st, proto.StorageNFSCache, first, second)
	firstRoot, oldRoot, newRoot := t.TempDir(), t.TempDir(), t.TempDir()
	for root, content := range map[string]string{firstRoot: "first", oldRoot: "original", newRoot: "other"} {
		if err := os.Mkdir(filepath.Join(root, "weights"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "weights", "model.safetensors"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	targets := []store.StorageNode{{NodeID: first.ID, CachePath: firstRoot}, {NodeID: second.ID, CachePath: oldRoot}}
	if _, err := st.UpdateStorage(cache.ID, store.StoragePatch{Targets: &targets}); err != nil {
		t.Fatal(err)
	}
	for _, nodeID := range []uint{0, first.ID, second.ID} {
		if _, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, StorageID: cache.ID, NodeID: nodeID, State: proto.MFPresent, Path: "weights"}); err != nil {
			t.Fatal(err)
		}
	}
	removals := 0
	router, token := modelEvictionRouter(t, st, func(_ context.Context, node, method string, params any) (json.RawMessage, error) {
		if method == proto.RPCStoragePeers {
			return json.RawMessage(`{"peers":[]}`), nil
		}
		if method == proto.RPCStorageRemovalPrepare {
			return observeSharedRemoval(params), nil
		}
		removals++
		if removals != 1 || node != first.UUID || method != proto.RPCNodeFileRemoveConfirmed || params.(proto.ConfirmedNodeFileRemovalParams).StoragePath != filepath.Join(firstRoot, "weights") {
			t.Fatalf("unexpected cleanup: %s %s %+v", node, method, params)
		}
		if err := os.RemoveAll(filepath.Join(firstRoot, "weights")); err != nil {
			t.Fatal(err)
		}
		path := newRoot
		targets := []store.StorageNode{{NodeID: first.ID, CachePath: firstRoot}, {NodeID: second.ID, CachePath: path}}
		if _, err := st.UpdateStorage(cache.ID, store.StoragePatch{Targets: &targets}); err != nil {
			t.Fatal(err)
		}
		return acknowledgeCacheRemoval(params), nil
	})
	got := modelEvictionRequest(t, router, token, fmt.Sprintf("/api/v1/models/%d/storages/%d", model.ID, cache.ID))
	rows, err := st.ModelFilesForModel(model.ID)
	if got.Code != http.StatusConflict || !strings.Contains(got.Body.String(), "MODEL_FILE_CHANGED") || removals != 1 || err != nil || len(rows) != 2 {
		t.Fatalf("cleanup: %d %s, %d removals, %d rows: %v", got.Code, got.Body, removals, len(rows), err)
	}
	retry := modelEvictionRequest(t, router, token, fmt.Sprintf("/api/v1/models/%d/storages/%d", model.ID, cache.ID))
	if retry.Code != http.StatusConflict || !strings.Contains(retry.Body.String(), "MODEL_FILE_CHANGED") || removals != 1 {
		t.Fatalf("retry: %d %s, %d removals", retry.Code, retry.Body, removals)
	}
	for root, want := range map[string]string{oldRoot: "original", newRoot: "other"} {
		got, err := os.ReadFile(filepath.Join(root, "weights", "model.safetensors"))
		if err != nil || string(got) != want {
			t.Fatalf("weights at %s: %q %v", root, got, err)
		}
	}
}

func TestSharedModelDeletionExcludesNewInstanceReader(t *testing.T) {
	st := modelEvictionStore(t, "reader")
	model, node := modelEvictionFixture(t, st)
	storage := evictionStorage(t, st, proto.StorageNFS, node)
	file, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, StorageID: storage.ID, State: proto.MFPresent, Path: "weights"})
	if err != nil {
		t.Fatal(err)
	}
	dep, err := createDeployment(st, &store.Deployment{ModelID: model.ID, Name: "reader", ServedName: "reader"})
	if err != nil {
		t.Fatal(err)
	}
	create := func() error {
		return st.CreateInstances(context.Background(), []*store.Instance{{UUID: "new-reader", DeploymentID: dep.ID, NodeID: node.ID}}, [][]store.InstanceModelFile{{{ModelID: model.ID, ModelFileID: file.ID, HostPath: "/library/weights"}}})
	}
	router, token := modelEvictionRouter(t, st, func(_ context.Context, _ string, method string, params any) (json.RawMessage, error) {
		switch method {
		case proto.RPCStoragePeers:
			return json.RawMessage(`{"peers":[]}`), nil
		case proto.RPCStorageRemovalPrepare:
			return observeSharedRemoval(params), nil
		case proto.RPCStorageRemoveTarget:
			loc, err := st.ModelLocation(model.ID, storage.ID, node.ID)
			if err != nil || loc.Ready {
				t.Fatalf("model was offered during removal: %+v %v", loc, err)
			}
			if err := create(); !errors.Is(err, store.ErrCacheDeletionPending) {
				t.Fatalf("in-flight reader: %v", err)
			}
			return acknowledgeSharedRemoval(params), nil
		default:
			return nil, fmt.Errorf("unexpected RPC %s", method)
		}
	})
	if got := modelEvictionRequest(t, router, token, fmt.Sprintf("/api/v1/models/%d/storages/%d", model.ID, storage.ID)); got.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", got.Code, got.Body)
	}
	if err := create(); !errors.Is(err, store.ErrStateChanged) {
		t.Fatalf("stale reader after deletion: %v", err)
	}
	if _, err := st.InstanceByUUID("new-reader"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("reader persisted: %v", err)
	}
}

func evictionStorage(t *testing.T, st *store.Store, kind string, nodes ...*store.Node) *store.Storage {
	t.Helper()
	cachePath := ""
	if kind == proto.StorageNFSCache {
		cachePath = "/cache-old"
	}
	storage, err := st.CreateStorage(&store.Storage{Name: "library", Type: kind, Path: "/library", CachePath: cachePath, Export: "example:/library", Enabled: true, AllNodes: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range nodes {
		if err := st.ApplyStorageStatus(node.ID, proto.StorageStatusReport{Storages: []proto.StorageStatus{{ID: storage.ID, Path: storage.Path, CachePath: cachePath, State: proto.StorageStateReady, Writable: true}}}); err != nil {
			t.Fatal(err)
		}
	}
	return storage
}

// A file still arriving by peer sync has its transfer canceled before the
// node deletes it, so the target does not go on writing into a removed
// directory; a cancel that fails leaves the file in place.
func TestModelFileEvictionCancelsAPeerSyncFirst(t *testing.T) {
	for _, tc := range []struct {
		name      string
		prepare   bool
		cancelErr error
	}{
		{name: "prepared agent", prepare: true},
		{name: "cancel failed", prepare: true, cancelErr: errors.New("target unreachable")},
		{name: "preview agent without current prepare"},
	} {
		st := modelEvictionStore(t, tc.name)
		model, node := modelEvictionFixture(t, st)
		if _, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: node.ID, State: proto.MFSyncing, Path: "org/model", Acquisition: proto.ModelAcquirePeer, TransferID: "t-1"}); err != nil {
			t.Fatal(err)
		}
		var order []string
		signer := modelEvictionSigner(t)
		token, err := managementSessionTestToken(t, st, signer, auth.Claims{UserID: 1, Username: "admin", Role: "admin"})
		if err != nil {
			t.Fatal(err)
		}
		router := Router(Deps{Store: st, AuthSigner: signer,
			NodeCaps: func(string) []string {
				caps := []string{proto.CapNodeFileRemovalMount, proto.CapNodeFileRemovalBoundRetry}
				if tc.prepare {
					caps = append(caps, proto.CapNodeFileRemovalPrepare)
				}
				return caps
			},
			CallNode: nodeRemovalTestRPC(func(_ context.Context, _, method string, params any) (json.RawMessage, error) {
				if method != proto.RPCNodeFileRemoveConfirmed {
					t.Fatalf("unexpected RPC %s", method)
				}
				order = append(order, "evict")
				return acknowledgeCacheRemoval(params), nil
			}),
			ModelTransfers: &fakeTransfers{cancel: func(modelID uint, nodeUUID string) (*store.ModelFile, error) {
				order = append(order, fmt.Sprintf("cancel %d %s", modelID, nodeUUID))
				if tc.cancelErr != nil {
					return nil, tc.cancelErr
				}
				ref := store.FileRef{ModelID: model.ID, NodeID: node.ID, StorageID: st.DefaultLocalStorageID()}
				if err := st.SetModelSyncDownloadRequiredCode(ref, "t-1", "Peer sync canceled", messages.ErrorPeerTransferCanceled); err != nil {
					return nil, err
				}
				return st.ModelFileAt(ref)
			}},
		})
		path := fmt.Sprintf("/api/v1/models/%d/nodes/%s", model.ID, node.UUID) + confirmedFileQuery(t, st, model.ID, node.ID)
		verify := modelEvictionRequest(t, router, token, path+"&verify_removal_id=t-1")
		if verify.Code != http.StatusConflict || !strings.Contains(verify.Body.String(), "MODEL_FILE_CHANGED") || len(order) != 0 {
			t.Fatalf("read-only verification affected an active transfer: %d %s, calls %v", verify.Code, verify.Body, order)
		}
		row, err := st.ModelFileByModelNode(model.ID, node.ID)
		if err != nil || row.State != proto.MFSyncing || row.TransferID != "t-1" {
			t.Fatalf("read-only verification changed the syncing row: %+v %v", row, err)
		}
		rec := modelEvictionRequest(t, router, token, path)
		if !tc.prepare {
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), messages.ErrorAgentUpgradeRequired) || len(order) != 0 {
				t.Fatalf("missing preparation affected an active transfer: %d %s, calls %v", rec.Code, rec.Body, order)
			}
			row, err := st.ModelFileByModelNode(model.ID, node.ID)
			if err != nil || row.State != proto.MFSyncing || row.TransferID != "t-1" {
				t.Fatalf("missing preparation changed the syncing row: %+v %v", row, err)
			}
			continue
		}
		wantCancel := fmt.Sprintf("cancel %d %s", model.ID, node.UUID)
		if tc.cancelErr == nil {
			if rec.Code != http.StatusOK || strings.Join(order, ",") != wantCancel+",evict" {
				t.Fatalf("eviction = %d %s, calls %v; want the cancel, then the eviction", rec.Code, rec.Body, order)
			}
			continue
		}
		if rec.Code != http.StatusConflict || strings.Join(order, ",") != wantCancel {
			t.Fatalf("failed cancel = %d %s, calls %v; want a conflict and no eviction", rec.Code, rec.Body, order)
		}
		if _, err := st.ModelFileByModelNode(model.ID, node.ID); err != nil {
			t.Fatalf("a failed cancel removed the file: %v", err)
		}
	}
}

func TestOnlineNodeRemovalRequiresOriginalMountWitness(t *testing.T) {
	for _, legacy := range []bool{true, false} {
		t.Run(fmt.Sprintf("legacy_%v", legacy), func(t *testing.T) {
			assertOnlineNodeRemovalWitness(t, legacy)
		})
	}
}

func assertOnlineNodeRemovalWitness(t *testing.T, legacy bool) {
	t.Helper()
	st := modelEvictionStore(t, "verify-already-deleting")
	model, node := modelEvictionFixture(t, st)
	storage, err := st.StorageByID(st.DefaultLocalStorageID())
	if err != nil {
		t.Fatal(err)
	}
	file, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: node.ID, StorageID: storage.ID,
		State: proto.MFPresent, Path: filepath.Join(storage.Path, "weights")})
	if err != nil {
		t.Fatal(err)
	}
	operationID := "old-operation"
	if !legacy {
		operationID, err = proto.NewNodeFileRemovalID(testNodeRemovalMount)
		if err != nil {
			t.Fatal(err)
		}
	}
	pending, err := st.BeginNodeFileRemoval(storage, file, strings.Repeat("a", 64), operationID, file.Path)
	if err != nil {
		t.Fatal(err)
	}
	verified, resumed, absent, unknownMethod := 0, 0, false, false
	router, token := modelEvictionRouter(t, st, func(_ context.Context, uuid, method string, arg any) (json.RawMessage, error) {
		if uuid != node.UUID {
			t.Fatalf("wrong node %s", uuid)
		}
		switch method {
		case proto.RPCNodeFileRemoveConfirmed:
			p := arg.(proto.ConfirmedNodeFileRemovalParams)
			if p.Identity != pending.RemovalMount || p.EvictionID != pending.TransferID {
				t.Fatalf("retry rebound the operation: %+v", p)
			}
			resumed++
		case proto.RPCNodeFileRemovalVerify:
			p := arg.(proto.StorageCacheEvictParams)
			if p.StoragePath != pending.Path || p.EvictionID != pending.TransferID ||
				proto.NodeFileRemovalMount(p.EvictionID) != testNodeRemovalMount {
				t.Fatalf("wrong read-only verification: %+v", p)
			}
			verified++
			if unknownMethod {
				return nil, proto.ErrRPCUnknownMethod
			}
			if absent {
				return json.Marshal(proto.CacheEvictResult{Path: p.StoragePath, Removed: true, EvictionID: p.EvictionID})
			}
		default:
			t.Fatalf("unexpected method %s", method)
		}
		return nil, &proto.RPCError{Code: proto.ErrorModelFileChanged, Message: "copy still at the confirmed path"}
	})
	base := fmt.Sprintf("/api/v1/models/%d/nodes/%s%s", model.ID, node.UUID, confirmedFileQuery(t, st, model.ID, node.ID))
	call := func(query string, status int) *httptest.ResponseRecorder {
		t.Helper()
		got := modelEvictionRequest(t, router, token, base+query)
		if got.Code != status {
			t.Fatalf("%s: %d %s", query, got.Code, got.Body)
		}
		return got
	}
	call("&verify_removal_id=wrong", http.StatusConflict)
	if verified != 0 || resumed != 0 {
		t.Fatal("wrong operation reached the node")
	}
	if got := call("", http.StatusConflict); !strings.Contains(got.Body.String(), `"removal_id":"`+operationID+`"`) || resumed != 1 {
		t.Fatalf("ordinary retry: %s, confirmed calls %d", got.Body, resumed)
	}
	verify := "&verify_removal_id=" + operationID
	call(verify, http.StatusConflict)
	got, err := st.ModelFileByID(file.ID)
	if legacy {
		if err != nil || got.State != proto.MFDeleting || verified != 0 || resumed != 1 {
			t.Fatalf("legacy operation without proof changed: %+v %v, verified %d resumed %d", got, err, verified, resumed)
		}
		return
	}
	if err != nil || got.State != proto.MFDeleting || verified != 1 || resumed != 1 {
		t.Fatalf("live or replaced target: %+v %v, verified %d resumed %d", got, err, verified, resumed)
	}
	unknownMethod = true
	if got := call(verify, http.StatusConflict); !strings.Contains(got.Body.String(), "AGENT_UPGRADE_REQUIRED") {
		t.Fatalf("missing verify method response: %s", got.Body)
	}
	if got, err := st.ModelFileByID(file.ID); err != nil || got.State != proto.MFDeleting {
		t.Fatalf("missing verify method changed the pending row: %+v %v", got, err)
	}
	unknownMethod, absent = false, true
	call(verify, http.StatusOK)
	if _, err := st.ModelFileByID(file.ID); !errors.Is(err, store.ErrNotFound) || verified != 3 || resumed != 1 {
		t.Fatalf("read-only confirmation: %v, verified %d resumed %d", err, verified, resumed)
	}
}

func TestNodeRemovalRetryRequiresOriginalMountCapability(t *testing.T) {
	st := modelEvictionStore(t, "legacy-retry-agent")
	model, node := modelEvictionFixture(t, st)
	storage, err := st.StorageByID(st.DefaultLocalStorageID())
	if err != nil {
		t.Fatal(err)
	}
	file, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: node.ID, StorageID: storage.ID,
		State: proto.MFPresent, Path: filepath.Join(storage.Path, "weights")})
	if err != nil {
		t.Fatal(err)
	}
	operation, err := proto.NewNodeFileRemovalID(testNodeRemovalMount)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginNodeFileRemoval(storage, file, strings.Repeat("a", 64), operation, file.Path); err != nil {
		t.Fatal(err)
	}
	signer := modelEvictionSigner(t)
	token, err := managementSessionTestToken(t, st, signer, auth.Claims{UserID: 1, Username: "admin", Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	retry := false
	router := Router(Deps{Store: st, AuthSigner: signer,
		NodeCaps: func(string) []string {
			caps := []string{proto.RPCNodeFileRemoveConfirmed, proto.CapNodeFileRemovalMount}
			if retry {
				caps = append(caps, proto.CapNodeFileRemovalBoundRetry)
			}
			return caps
		},
		CallNode: func(_ context.Context, uuid, method string, arg any) (json.RawMessage, error) {
			calls++
			if uuid == node.UUID && method == proto.RPCNodeFileRemoveConfirmed && retry {
				pending := arg.(proto.ConfirmedNodeFileRemovalParams)
				if pending.EvictionID != operation {
					t.Errorf("retry used a different intent: %+v", pending)
				}
				return nil, &proto.RPCError{Code: proto.ErrorModelFileChanged, Message: "staged data remains"}
			}
			if uuid != node.UUID || method != proto.RPCNodeFileRemovalVerify {
				t.Errorf("unexpected %s RPC to %s", method, uuid)
				return nil, errors.New("unexpected RPC")
			}
			verify := arg.(proto.StorageCacheEvictParams)
			return json.Marshal(proto.CacheEvictResult{Path: verify.StoragePath, Removed: true, EvictionID: verify.EvictionID})
		},
	})
	path := fmt.Sprintf("/api/v1/models/%d/nodes/%s%s", model.ID, node.UUID, confirmedFileQuery(t, st, model.ID, node.ID))
	if rec := modelEvictionRequest(t, router, token, path); rec.Code != http.StatusConflict ||
		!strings.Contains(rec.Body.String(), messages.ErrorAgentUpgradeRequired) || calls != 0 {
		t.Errorf("legacy mutation: status=%d body=%s calls=%d", rec.Code, rec.Body.String(), calls)
	}
	if got, err := st.ModelFileByID(file.ID); err != nil || got.State != proto.MFDeleting || got.TransferID != operation {
		t.Fatalf("legacy mutation changed the pending row: %+v %v", got, err)
	}
	retry = true
	if rec := modelEvictionRequest(t, router, token, path); rec.Code != http.StatusConflict ||
		!strings.Contains(rec.Body.String(), proto.ErrorModelFileChanged) || calls != 1 {
		t.Errorf("bound retry without preparation: status=%d body=%s calls=%d", rec.Code, rec.Body.String(), calls)
	}
	retry = false
	if rec := modelEvictionRequest(t, router, token, path+"&verify_removal_id="+operation); rec.Code != http.StatusOK || calls != 2 {
		t.Fatalf("legacy read-only verification: status=%d body=%s calls=%d", rec.Code, rec.Body.String(), calls)
	}
	if _, err := st.ModelFileByID(file.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("verified row was retained: %v", err)
	}
}
