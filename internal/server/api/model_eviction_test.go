package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestModelFileEvictionRouteAuthorization(t *testing.T) {
	st := modelEvictionStore(t, "auth")
	signer := modelEvictionSigner(t)
	router := Router(Deps{Store: st, AuthSigner: signer})

	request := func(token string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/models/1/nodes/node-1", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	if got := request(""); got.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d body=%s", got.Code, got.Body.String())
	}
	userToken, _ := managementSessionTestToken(t, st, signer, auth.Claims{UserID: 2, Username: "user", Role: "user"})
	if got := request(userToken); got.Code != http.StatusForbidden {
		t.Fatalf("non-admin status=%d body=%s", got.Code, got.Body.String())
	}
}

func TestModelFileEvictionSuccessAndIdempotencyWireContract(t *testing.T) {
	st := modelEvictionStore(t, "success")
	model, node := modelEvictionFixture(t, st)
	if _, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: node.ID, State: proto.MFPresent, Path: "org/model", SizeBytes: 100, Downloaded: 80}); err != nil {
		t.Fatal(err)
	}
	var calls int
	storage, err := st.StorageByID(st.DefaultLocalStorageID())
	if err != nil {
		t.Fatal(err)
	}
	router, token := modelEvictionRouter(t, st, func(_ context.Context, uuid, method string, params any) (json.RawMessage, error) {
		calls++
		call, ok := params.(proto.ConfirmedNodeFileRemovalParams)
		if uuid != node.UUID || method != proto.RPCNodeFileRemoveConfirmed || !ok || call.EvictionID == "" || call.ModelEvictParams != (proto.ModelEvictParams{StorageID: st.DefaultLocalStorageID(), StoragePath: storage.Path + "/org/model", ExpectedRoot: storage.Path}) {
			return nil, fmt.Errorf("unexpected RPC uuid=%s method=%s params=%#v", uuid, method, params)
		}
		return acknowledgeCacheRemoval(params), nil
	})

	path := fmt.Sprintf("/api/v1/models/%d/nodes/%s", model.ID, node.UUID)
	first := modelEvictionRequest(t, router, token, path+confirmedFileQuery(t, st, model.ID, node.ID))
	if first.Code != http.StatusOK || first.Body.String() != "{\"logical_bytes\":100,\"physical_bytes\":80}\n" {
		t.Fatalf("first response=%d %s", first.Code, first.Body.String())
	}
	if calls != 1 {
		t.Fatalf("RPC calls=%d, want 1", calls)
	}
	if _, err := st.ModelFileByModelNode(model.ID, node.ID); err != store.ErrNotFound {
		t.Fatalf("model file after eviction err=%v", err)
	}

	second := modelEvictionRequest(t, router, token, path)
	if second.Code != http.StatusOK || second.Body.String() != "{\"logical_bytes\":0,\"physical_bytes\":0}\n" || calls != 1 {
		t.Fatalf("idempotent response=%d %s calls=%d", second.Code, second.Body.String(), calls)
	}
}

func TestLocalModelRemovalRetriesTheDurableReceipt(t *testing.T) {
	st := modelEvictionStore(t, "local-lost-reply")
	model, node := modelEvictionFixture(t, st)
	file, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: node.ID, State: proto.MFPresent, Path: "org/model"})
	if err != nil {
		t.Fatal(err)
	}
	var first proto.ConfirmedNodeFileRemovalParams
	router, token := modelEvictionRouter(t, st, func(_ context.Context, uuid, method string, params any) (json.RawMessage, error) {
		p, ok := params.(proto.ConfirmedNodeFileRemovalParams)
		if uuid != node.UUID || method != proto.RPCNodeFileRemoveConfirmed || !ok || p.EvictionID == "" {
			t.Fatalf("unconfirmed removal: %s %s %#v", uuid, method, params)
		}
		pending, err := st.ModelFileByID(file.ID)
		if err != nil || pending.State != proto.MFDeleting || pending.TransferID != p.EvictionID || pending.Path != p.StoragePath {
			t.Fatalf("removal sent before persisting intent: %+v %v", pending, err)
		}
		if loc, err := st.ModelLocation(model.ID, file.StorageID, node.ID); err != nil || loc.Ready {
			t.Fatalf("pending local copy remained ready: %+v %v", loc, err)
		}
		if first.EvictionID == "" {
			first = p
			return nil, context.DeadlineExceeded
		}
		if p != first {
			t.Fatalf("retry changed intent: %+v, original %+v", p, first)
		}
		return acknowledgeCacheRemoval(p), nil
	})
	path := fmt.Sprintf("/api/v1/models/%d/nodes/%s", model.ID, node.UUID) + confirmedFileQuery(t, st, model.ID, node.ID)
	if got := modelEvictionRequest(t, router, token, path); got.Code != http.StatusConflict || first.EvictionID == "" {
		t.Fatalf("lost response: %d %s", got.Code, got.Body)
	}
	if got := modelEvictionRequest(t, router, token, path); got.Code != http.StatusOK {
		t.Fatalf("receipt retry: %d %s", got.Code, got.Body)
	}
	if _, err := st.ModelFileByID(file.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("acknowledged intent remained: %v", err)
	}
}

func TestCacheRemovalChecksOlderAgentsBeforePersisting(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("whole storage=%t", shared), func(t *testing.T) {
			st := modelEvictionStore(t, "older-cache-agent")
			model, writer := modelEvictionFixture(t, st)
			older, err := st.RegisterNode("older", store.HashToken("older"), "older")
			if err != nil {
				t.Fatal(err)
			}
			storage := evictionStorage(t, st, proto.StorageNFSCache, writer, older)
			for _, nodeID := range []uint{0, older.ID} {
				if _, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, StorageID: storage.ID, NodeID: nodeID, Path: "weights", State: proto.MFPresent, Acquisition: proto.ModelAcquireDownload}); err != nil {
					t.Fatal(err)
				}
			}
			signer := modelEvictionSigner(t)
			token, err := managementSessionTestToken(t, st, signer, auth.Claims{UserID: 1, Username: "admin", Role: "admin"})
			if err != nil {
				t.Fatal(err)
			}
			prepareCalls := 0
			router := Router(Deps{Store: st, AuthSigner: signer, Online: func(string) bool { return true },
				NodeCaps: func(uuid string) []string {
					if uuid == writer.UUID {
						return []string{proto.CapStorageRemoveConfirmed, proto.CapStorageRemovalTarget, proto.CapNodeFileRemovalMount, proto.CapNodeFileRemovalBoundRetry, proto.CapNodeFileRemovalPrepare}
					}
					// This preview agent can retry a bound intent, but cannot prepare a new one.
					return []string{proto.CapNodeFileRemovalMount, proto.CapNodeFileRemovalBoundRetry}
				},
				CallNode: func(_ context.Context, _ string, method string, arg any) (json.RawMessage, error) {
					switch method {
					case proto.RPCStoragePeers:
						return json.RawMessage(`{"peers":[]}`), nil
					case proto.RPCStorageRemovalPrepare:
						prepareCalls++
						p := arg.(proto.ConfirmedStorageRemoveParams)
						return json.Marshal(proto.StorageRemovalObservation{Mount: testNodeRemovalMount, RemovalID: p.RemovalID})
					case proto.RPCNodeFileRemovalPrepare:
						prepareCalls++
						return nil, proto.UnknownRPCMethod(method)
					default:
						t.Fatalf("unsupported cache removal sent RPC %s", method)
						return nil, nil
					}
				},
			})
			cache, err := st.ModelFileAt(store.FileRef{ModelID: model.ID, StorageID: storage.ID, NodeID: older.ID})
			if err != nil {
				t.Fatal(err)
			}
			path := fmt.Sprintf("/api/v1/models/%d/nodes/%s?storage_id=%d&file_id=%d&expected_path=%s&expected_root=%s",
				model.ID, older.UUID, storage.ID, cache.ID, url.QueryEscape(cache.Path), url.QueryEscape(storage.CachePath))
			if shared {
				path = fmt.Sprintf("/api/v1/models/%d/storages/%d", model.ID, storage.ID)
			}
			got := modelEvictionRequest(t, router, token, path)
			if got.Code != http.StatusConflict || !strings.Contains(got.Body.String(), "AGENT_UPGRADE_REQUIRED") {
				t.Fatalf("old node response: %d %s", got.Code, got.Body)
			}
			rows, err := st.ModelFilesForModel(model.ID)
			if err != nil || len(rows) != 2 {
				t.Fatalf("rows: %v %v", rows, err)
			}
			if prepareCalls != 0 {
				t.Errorf("unsupported agent caused %d prepare RPCs", prepareCalls)
			}
			for _, row := range rows {
				if row.State != proto.MFPresent || row.TransferID != "" || row.Path != "weights" {
					t.Fatalf("unsupported agent changed a ready row: %+v", row)
				}
			}
		})
	}
}

func TestModelFileEvictionConflictListsDeploymentIDs(t *testing.T) {
	st := modelEvictionStore(t, "conflict")
	model, node := modelEvictionFixture(t, st)
	if _, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: node.ID, State: proto.MFPresent, Path: "org/model"}); err != nil {
		t.Fatal(err)
	}
	dep, err := createDeployment(st, &store.Deployment{ModelID: model.ID, NodeID: node.ID, State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	rpcCalled := false
	router, token := modelEvictionRouter(t, st, func(context.Context, string, string, any) (json.RawMessage, error) {
		rpcCalled = true
		return nil, nil
	})

	response := modelEvictionRequest(t, router, token, fmt.Sprintf("/api/v1/models/%d/nodes/%s", model.ID, node.UUID)+confirmedFileQuery(t, st, model.ID, node.ID))
	want := fmt.Sprintf("{\"code\":\"%s\",\"error\":\"model file is referenced by active deployments [%d]\",\"params\":{\"deployment_ids\":[%d]}}\n", ErrorModelInUse, dep.ID, dep.ID)
	if response.Code != http.StatusConflict || response.Body.String() != want || rpcCalled {
		t.Fatalf("conflict response=%d %s rpc=%v want=%s", response.Code, response.Body.String(), rpcCalled, want)
	}
}

func TestModelFileEvictionNotFoundWireContract(t *testing.T) {
	st := modelEvictionStore(t, "not_found")
	model, _ := modelEvictionFixture(t, st)
	router, token := modelEvictionRouter(t, st, nil)
	for _, path := range []string{
		"/api/v1/models/999999/nodes/missing-node",
		fmt.Sprintf("/api/v1/models/%d/nodes/missing-node", model.ID),
	} {
		response := modelEvictionRequest(t, router, token, path)
		if response.Code != http.StatusNotFound || response.Body.String() != "{\"code\":\"NOT_FOUND\",\"error\":\"not found\"}\n" {
			t.Fatalf("path=%s response=%d %s", path, response.Code, response.Body.String())
		}
	}
}

func modelEvictionStore(t *testing.T, suffix string) *store.Store {
	t.Helper()
	name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name() + "_" + suffix)
	st, err := store.Open(memdb.DSN(t, name), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func modelEvictionFixture(t *testing.T, st *store.Store) (*store.Model, *store.Node) {
	t.Helper()
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/model", Revision: "main", Name: "model"})
	if err != nil {
		t.Fatal(err)
	}
	node, err := st.RegisterNode("eviction-node", store.HashToken("token"), "eviction-node")
	if err != nil {
		t.Fatal(err)
	}
	return model, node
}

func modelEvictionSigner(t *testing.T) *auth.TokenSigner {
	t.Helper()
	signer, err := auth.NewTokenSigner("model-eviction-test-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func modelEvictionRouter(t *testing.T, st *store.Store, callNode func(context.Context, string, string, any) (json.RawMessage, error)) (http.Handler, string) {
	t.Helper()
	signer := modelEvictionSigner(t)
	token, err := managementSessionTestToken(t, st, signer, auth.Claims{UserID: 1, Username: "admin", Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	return Router(Deps{Store: st, AuthSigner: signer, CallNode: nodeRemovalTestRPC(callNode), NodeCaps: func(string) []string {
		return []string{proto.CapStorageRemoveConfirmed, proto.CapStorageRemovalTarget, proto.CapNodeFileRemovalMount, proto.CapNodeFileRemovalBoundRetry, proto.CapNodeFileRemovalPrepare}
	}}), token
}

const testNodeRemovalMount = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// nodeRemovalTestRPC answers the read-only observation for tests that
// exercise the delete request after preparation. The bound RPC still goes to
// each test's handler so it can assert the operation and acknowledgement.
func nodeRemovalTestRPC(call func(context.Context, string, string, any) (json.RawMessage, error)) func(context.Context, string, string, any) (json.RawMessage, error) {
	return func(ctx context.Context, node, method string, args any) (json.RawMessage, error) {
		if method != proto.RPCNodeFileRemovalPrepare {
			return call(ctx, node, method, args)
		}
		p := args.(proto.ModelEvictParams)
		if p.ObserveStandalone {
			return call(ctx, node, method, args)
		}
		identity := proto.StorageRemovalMount("test", p.StoragePath, p.ExpectedRoot, false)
		return json.Marshal(proto.NodeFileRemovalObservation{Identity: identity, Mount: testNodeRemovalMount})
	}
}

func confirmedFileQuery(t *testing.T, st *store.Store, modelID, nodeID uint) string {
	t.Helper()
	file, err := st.ModelFileByModelNode(modelID, nodeID)
	if err != nil {
		t.Fatal(err)
	}
	storage, err := st.StorageByID(file.StorageID)
	if err != nil {
		t.Fatal(err)
	}
	root := storage.Path
	if storage.Type == proto.StorageNFSCache {
		root = storage.CachePath
	}
	return fmt.Sprintf("?file_id=%d&expected_path=%s&expected_root=%s", file.ID, url.QueryEscape(file.Path), url.QueryEscape(root))
}

func modelEvictionRequest(t *testing.T, router http.Handler, token, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestModelFileEvictionChecksConfirmedDirectory(t *testing.T) {
	st := modelEvictionStore(t, "confirmation")
	model, node := modelEvictionFixture(t, st)
	if err := st.SetStorageNodePath(st.DefaultLocalStorageID(), node.ID, "/local"); err != nil {
		t.Fatal(err)
	}
	file, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: node.ID, State: proto.MFRegistered, Path: "/local/old"})
	if err != nil {
		t.Fatal(err)
	}
	oldID := file.ID
	if _, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: node.ID, State: proto.MFRegistered, Path: "/local/new"}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	router, token := modelEvictionRouter(t, st, func(_ context.Context, _ string, method string, params any) (json.RawMessage, error) {
		call, ok := params.(proto.ConfirmedNodeFileRemovalParams)
		if want := (proto.ModelEvictParams{StorageID: file.StorageID, StoragePath: "/local/new", ExpectedRoot: "/local"}); method != proto.RPCNodeFileRemoveConfirmed || !ok || call.EvictionID == "" || call.ModelEvictParams != want {
			t.Fatalf("unexpected eviction RPC %s: %+v", method, params)
		}
		calls++
		return acknowledgeCacheRemoval(params), nil
	})
	url := fmt.Sprintf("/api/v1/models/%d/nodes/%s?storage_id=%d", model.ID, node.UUID, file.StorageID)
	for _, query := range []string{"", fmt.Sprintf("&file_id=%d&expected_path=/local/old", oldID), fmt.Sprintf("&file_id=%d&expected_path=/local/new", oldID+1)} {
		response := modelEvictionRequest(t, router, token, url+query)
		if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "MODEL_FILE_CHANGED") || calls != 0 {
			t.Fatalf("stale confirmation: %d %s, %d RPCs", response.Code, response.Body, calls)
		}
	}
	response := modelEvictionRequest(t, router, token, url+fmt.Sprintf("&file_id=%d&expected_path=/local/new", oldID))
	if response.Code != http.StatusOK || calls != 1 {
		t.Fatalf("fresh confirmation: %d %s, %d RPCs", response.Code, response.Body, calls)
	}
}

func TestModelFileEvictionChecksAllCachesBeforeRPC(t *testing.T) {
	st := modelEvictionStore(t, "all-caches")
	model, node := modelEvictionFixture(t, st)
	cache, err := st.CreateStorage(&store.Storage{Name: "cache", Type: proto.StorageNFSCache, Path: "/library", CachePath: "/cache", Export: "example:/library", Enabled: true, AllNodes: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.RegisterNode("second", store.HashToken("second"), "second")
	if err != nil {
		t.Fatal(err)
	}
	other, err := st.UpsertModel(&store.Model{Source: "local", SourceID: "other", Revision: "local", Name: "other"})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []*store.Node{node, second} {
		if err := st.ApplyStorageStatus(n.ID, proto.StorageStatusReport{Storages: []proto.StorageStatus{{ID: cache.ID, Path: "/library", CachePath: "/cache", State: proto.StorageStateReady, Writable: true}}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []store.ModelFile{
		{ModelID: model.ID, StorageID: cache.ID, Path: "m"},
		{ModelID: model.ID, StorageID: cache.ID, NodeID: node.ID, Path: "/cache/m"},
		{ModelID: model.ID, StorageID: cache.ID, NodeID: second.ID, Path: "/cache/m"},
		{ModelID: other.ID, StorageID: st.DefaultLocalStorageID(), NodeID: second.ID, Path: "/cache/m"},
	} {
		row.State = proto.MFPresent
		if _, err := st.UpsertModelFile(&row); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	router, token := modelEvictionRouter(t, st, func(context.Context, string, string, any) (json.RawMessage, error) {
		calls++
		return json.RawMessage(`{}`), nil
	})
	resp := modelEvictionRequest(t, router, token, fmt.Sprintf("/api/v1/models/%d/storages/%d", model.ID, cache.ID))
	rows, err := st.ModelFilesForModel(model.ID)
	if resp.Code != 409 || !strings.Contains(resp.Body.String(), "MODEL_FILE_PATH_OCCUPIED") || calls != 0 || err != nil || len(rows) != 3 {
		t.Fatalf("delete %d %s, RPCs %d, remaining %d: %v", resp.Code, resp.Body, calls, len(rows), err)
	}
}

func TestModelFileEvictionRejectsChangedStorageRoot(t *testing.T) {
	st := modelEvictionStore(t, "changed-root")
	model, node := modelEvictionFixture(t, st)
	storage, err := st.CreateStorage(&store.Storage{Name: "old root", Type: proto.StorageLocal, AllNodes: true, Enabled: true, Path: "/review/old"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	file, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, StorageID: storage.ID, NodeID: node.ID, State: proto.MFRegistered, Path: "org/weights"})
	if err != nil {
		t.Fatal(err)
	}
	query := fmt.Sprintf("/api/v1/models/%d/nodes/%s%s&storage_id=%d", model.ID, node.UUID, confirmedFileQuery(t, st, model.ID, node.ID), storage.ID)
	newRoot := "/review/new"
	if _, err := st.UpdateStorage(storage.ID, store.StoragePatch{Path: &newRoot}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	router, token := modelEvictionRouter(t, st, func(context.Context, string, string, any) (json.RawMessage, error) {
		calls++
		return nil, errors.New("unexpected eviction")
	})
	resp := modelEvictionRequest(t, router, token, query)
	if resp.Code != http.StatusConflict || !strings.Contains(resp.Body.String(), "MODEL_FILE_CHANGED") || calls != 0 {
		t.Fatalf("changed root: %d %s, %d RPCs", resp.Code, resp.Body, calls)
	}
	if _, err := st.ModelFileByID(file.ID); err != nil {
		t.Fatal(err)
	}
}

func TestModelStorageDeleteIncludesCacheAddedDuringPeerProbe(t *testing.T) {
	st := modelEvictionStore(t, "cache-added")
	model, node := modelEvictionFixture(t, st)
	cache, err := st.CreateStorage(&store.Storage{Name: "cache", Type: proto.StorageNFSCache, Path: "/library", CachePath: "/cache", Export: "example:/library", Enabled: true, AllNodes: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyStorageStatus(node.ID, proto.StorageStatusReport{Storages: []proto.StorageStatus{{ID: cache.ID, Path: "/library", CachePath: "/cache", State: proto.StorageStateReady, Writable: true}}}); err != nil {
		t.Fatal(err)
	}
	ref := store.FileRef{ModelID: model.ID, StorageID: cache.ID, NodeID: node.ID}
	if _, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, StorageID: cache.ID, State: proto.MFPresent, Path: "weights"}); err != nil {
		t.Fatal(err)
	}
	var calls []string
	router, token := modelEvictionRouter(t, st, func(_ context.Context, _ string, method string, params any) (json.RawMessage, error) {
		calls = append(calls, method)
		switch method {
		case proto.RPCStoragePeers:
			if _, err := st.PrepareModelDownload(ref, "weights"); err != nil {
				t.Fatal(err)
			}
			return json.RawMessage(`{"peers":[]}`), nil
		case proto.RPCNodeFileRemoveConfirmed:
			if params.(proto.ConfirmedNodeFileRemovalParams).ModelEvictParams != (proto.ModelEvictParams{StorageID: cache.ID, ExpectedRoot: "/cache", StoragePath: "/cache/weights"}) {
				t.Fatalf("cache RPC: %#v", params)
			}
			return acknowledgeCacheRemoval(params), nil
		case proto.RPCStorageRemovalPrepare:
			return observeSharedRemoval(params), nil
		case proto.RPCStorageRemoveTarget:
			if _, err := st.EnsureModelAcquisition(ref, "weights", 0); !errors.Is(err, store.ErrCacheDeletionPending) {
				t.Fatalf("cache acquisition during deletion: %v", err)
			}
			return acknowledgeSharedRemoval(params), nil
		default:
			return nil, fmt.Errorf("unexpected RPC %s", method)
		}
	})
	resp := modelEvictionRequest(t, router, token, fmt.Sprintf("/api/v1/models/%d/storages/%d", model.ID, cache.ID))
	rows, err := st.ModelFilesForModel(model.ID)
	want := []string{proto.RPCStoragePeers, proto.RPCStorageRemovalPrepare, proto.RPCNodeFileRemoveConfirmed, proto.RPCStorageRemoveTarget}
	if resp.Code != http.StatusOK || !reflect.DeepEqual(calls, want) || err != nil || len(rows) != 0 {
		t.Fatalf("delete: %d %s, calls %v, %d rows: %v", resp.Code, resp.Body, calls, len(rows), err)
	}
}

func TestLocalModelPreviewReturnsSharedMountGuidance(t *testing.T) {
	st := modelEvictionStore(t, "shared-mount-code")
	_, node := modelEvictionFixture(t, st)
	router, token := modelEvictionRouter(t, st, func(_ context.Context, _ string, method string, _ any) (json.RawMessage, error) {
		if method != proto.RPCModelInspectDir {
			t.Fatalf("unexpected RPC: %s", method)
		}
		return nil, proto.RPCErrorFromWire("MODEL_FILE_SHARED_MOUNT", "directory overlaps shared storage mount", nil)
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/models/local/preview", strings.NewReader(fmt.Sprintf(`{"node_uuid":%q,"path":"/models/shared/model","storage_id":1}`, node.UUID)))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"MODEL_FILE_SHARED_MOUNT"`) {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body)
	}
}

func TestModelFileEvictionConflictNamesOnlyTheCallersTenant(t *testing.T) {
	for _, tc := range []struct {
		name string
		mine bool
	}{{"with a deployment of its own", true}, {"used only by another tenant", false}} {
		t.Run(tc.name, func(t *testing.T) {
			st := modelEvictionStore(t, "tenants")
			model, node := modelEvictionFixture(t, st)
			if _, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: node.ID, State: proto.MFPresent, Path: "org/model"}); err != nil {
				t.Fatal(err)
			}
			// The caller's account is the default tenant's account 1, so
			// the router (which makes it) comes before the second tenant.
			router, token := modelEvictionRouter(t, st, nil)
			var mine *store.Deployment
			if tc.mine {
				var err error
				if mine, err = createDeployment(st, &store.Deployment{Name: "mine", ModelID: model.ID, NodeID: node.ID, State: "active"}); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
				t.Fatal(err)
			}
			carol, _, err := st.InTenant(2).CreateExternalUser("carol", "acme", "corp:9")
			if err != nil {
				t.Fatal(err)
			}
			theirs, err := createDeployment(st, &store.Deployment{TenantID: 2, OwnerAccountID: carol.ID, Name: "their-secret", ModelID: model.ID, NodeID: node.ID, State: "active"})
			if err != nil {
				t.Fatal(err)
			}
			response := modelEvictionRequest(t, router, token, fmt.Sprintf("/api/v1/models/%d/nodes/%s", model.ID, node.UUID)+confirmedFileQuery(t, st, model.ID, node.ID))
			want := fmt.Sprintf("{\"code\":\"%s\",\"error\":\"model file is referenced by active deployments [] and 1 of other tenants\",\"params\":{\"deployment_ids\":[],\"other_tenants\":1}}\n", ErrorModelInUse)
			if mine != nil {
				want = fmt.Sprintf("{\"code\":\"%s\",\"error\":\"model file is referenced by active deployments [%d] and 1 of other tenants\",\"params\":{\"deployment_ids\":[%d],\"other_tenants\":1}}\n", ErrorModelInUse, mine.ID, mine.ID)
			}
			if response.Code != http.StatusConflict || response.Body.String() != want {
				t.Fatalf("conflict = %d %s\nwant %s (another tenant's deployment is %d)", response.Code, response.Body.String(), want, theirs.ID)
			}
		})
	}
}

func TestModelFileConflictLeavesOutADeploymentDeletedMeanwhile(t *testing.T) {
	referenced := &store.ModelFileReferencedError{
		DeploymentIDs: []uint{3, 4, 5},
		Tenants:       map[uint]store.TenantID{3: store.DefaultTenantID, 5: 2},
	}
	for _, c := range []struct {
		tenant uint
		want   string
	}{
		{uint(store.DefaultTenantID), `{"code":"MODEL_IN_USE","error":"model file is referenced by active deployments [3] and 1 of other tenants","params":{"deployment_ids":[3],"other_tenants":1}}`},
		{2, `{"code":"MODEL_IN_USE","error":"model file is referenced by active deployments [5] and 1 of other tenants","params":{"deployment_ids":[5],"other_tenants":1}}`},
		{3, `{"code":"MODEL_IN_USE","error":"model file is referenced by active deployments [] and 2 of other tenants","params":{"deployment_ids":[],"other_tenants":2}}`},
	} {
		r := as(httptest.NewRequest(http.MethodDelete, "/api/v1/models/1/nodes/n1", nil), auth.Claims{UserID: 1, Username: "admin", Role: auth.RoleAdmin, TenantID: c.tenant})
		rec := httptest.NewRecorder()
		writeModelFileReferenced(rec, r, fmt.Errorf("evict: %w", referenced))
		if rec.Code != http.StatusConflict || strings.TrimSpace(rec.Body.String()) != c.want {
			t.Errorf("tenant %d: %d %s, want 409 %s", c.tenant, rec.Code, rec.Body, c.want)
		}
	}
}
