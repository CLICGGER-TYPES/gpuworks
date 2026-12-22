package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func acknowledgeSharedRemoval(params any) json.RawMessage {
	p := params.(proto.ConfirmedStorageRemoveParams)
	raw, _ := json.Marshal(proto.ConfirmedStorageRemoveResult{Removed: p.RelPath, RemovalID: p.RemovalID})
	return raw
}

func TestSharedRemovalUsesOldAgentOnlyForVerification(t *testing.T) {
	st := modelEvictionStore(t, "legacy-shared-agent")
	model, node := modelEvictionFixture(t, st)
	storage := evictionStorage(t, st, proto.StorageNFS, node)
	row, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, StorageID: storage.ID, Path: "weights", State: proto.MFPresent})
	if err != nil {
		t.Fatal(err)
	}
	verified, rejectedPrepare, rejected, current := 0, 0, 0, false
	a := apiHandlers{d: Deps{
		Store:  st,
		Online: func(uuid string) bool { return uuid == node.UUID },
		NodeCaps: func(string) []string {
			if current {
				return []string{proto.CapStorageRemoveConfirmed, proto.CapStorageRemovalTarget}
			}
			return []string{proto.CapStorageRemoveConfirmed}
		},
		CallNode: func(_ context.Context, uuid, method string, params any) (json.RawMessage, error) {
			if uuid != node.UUID {
				t.Fatalf("old writer received %s on %s", method, uuid)
			}
			switch method {
			case "storage.remove.prepare-target":
				current = false
				rejectedPrepare++
				return nil, proto.ErrRPCUnknownMethod
			case "storage.remove.target-bound":
				// The older connection replaced the writer after selection.
				current = false
				rejected++
				return nil, proto.ErrRPCUnknownMethod
			case proto.RPCStorageRemovalVerify:
				verified++
				return acknowledgeSharedRemoval(params), nil
			default:
				t.Fatalf("old writer received %s", method)
				return nil, nil
			}
		},
	}}
	if _, err := a.sharedModelRemovalNode(storage, row); err == nil {
		t.Fatal("old agent can begin a shared removal")
	}
	removal := removeDir
	current = true
	if err := a.removeSharedModel(context.Background(), storage, row, node, []store.ModelFile{*row}, &removal); !errors.Is(err, proto.ErrRPCUnknownMethod) || rejectedPrepare != 1 {
		t.Fatalf("downgraded during preparation: calls=%d %v", rejectedPrepare, err)
	}
	got, err := st.ModelFileByID(row.ID)
	if err != nil || got.State != proto.MFPresent || got.TransferID != "" {
		t.Fatalf("unprepared operation changed row: %+v %v", got, err)
	}
	pending, err := st.BeginStorageFileRemoval(storage, row, node.ID, strings.Repeat("b", 64), "recorded-operation")
	if err != nil {
		t.Fatal(err)
	}
	writer, err := a.sharedModelRemovalNode(storage, pending)
	if err != nil {
		t.Fatal(err)
	}
	remove := func() error {
		return a.removeSharedModel(context.Background(), storage, pending, writer, []store.ModelFile{*pending}, &removal)
	}
	current = true
	if err := remove(); err == nil || verified != 0 || rejected != 1 {
		t.Fatalf("downgraded writer: rejected=%d verified=%d %v", rejected, verified, err)
	}
	if err := remove(); err != nil || verified != 1 {
		t.Fatalf("old agent acknowledgement: calls=%d %v", verified, err)
	}
}

func TestSharedModelRemovalRemainsUnavailableAfterRPCTimeout(t *testing.T) {
	st := modelEvictionStore(t, "shared-timeout")
	model, node := modelEvictionFixture(t, st)
	storage := evictionStorage(t, st, proto.StorageNFS, node)
	file, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, StorageID: storage.ID, Path: "weights", State: proto.MFPresent})
	if err != nil {
		t.Fatal(err)
	}
	var first proto.ConfirmedStorageRemoveParams
	finished := make(chan struct{})
	router, token := modelEvictionRouter(t, st, func(_ context.Context, uuid, method string, params any) (json.RawMessage, error) {
		switch method {
		case proto.RPCStoragePeers:
			return json.RawMessage(`{"peers":[]}`), nil
		case proto.RPCStorageRemovalPrepare:
			return observeSharedRemoval(params), nil
		case proto.RPCStorageRemoveTarget:
			p := params.(proto.ConfirmedStorageRemoveParams)
			if uuid != node.UUID || p.Mount != strings.Repeat("b", 64) || p.RemovalID == "" {
				t.Fatalf("unbound removal: %s %+v", uuid, p)
			}
			if first.RemovalID == "" {
				first = p
				return nil, context.DeadlineExceeded
			}
			if first != p {
				t.Fatalf("retry changed removal: first=%+v retry=%+v", first, p)
			}
			select {
			case <-finished:
				return nil, &proto.RPCError{Code: proto.ErrorModelFileChanged, Message: "remounted"}
			default:
				return nil, context.DeadlineExceeded
			}
		case proto.RPCStorageRemovalVerify:
			if uuid != node.UUID || params.(proto.ConfirmedStorageRemoveParams) != first {
				t.Fatalf("read-only confirmation used a different operation: %s %+v", uuid, params)
			}
			return acknowledgeSharedRemoval(params), nil
		default:
			t.Fatalf("unexpected RPC %s", method)
			return nil, nil
		}
	})
	path := fmt.Sprintf("/api/v1/models/%d/storages/%d", model.ID, storage.ID)
	for range 2 {
		if got := modelEvictionRequest(t, router, token, path); got.Code != http.StatusConflict {
			t.Fatalf("pending removal: %d %s", got.Code, got.Body)
		}
		if persisted, err := st.ModelFileByID(file.ID); err != nil || persisted.State != proto.MFDeleting || persisted.TransferID != first.RemovalID {
			t.Fatalf("pending record: %+v %v", persisted, err)
		}
		if location, err := st.ModelLocation(model.ID, storage.ID, node.ID); err != nil || location.Ready {
			t.Fatalf("pending file offered to deployment: %+v %v", location, err)
		}
		if err := st.CreateInstances(context.Background(), []*store.Instance{{UUID: "late", NodeID: node.ID}}, [][]store.InstanceModelFile{{{
			ModelID: model.ID, ModelFileID: file.ID, HostPath: "/library/weights",
		}}}); !errors.Is(err, store.ErrCacheDeletionPending) {
			t.Fatalf("pending file accepted for a new instance: %v", err)
		}
	}
	close(finished)
	if got := modelEvictionRequest(t, router, token, path); got.Code != http.StatusOK {
		t.Fatalf("confirmed removal: %d %s", got.Code, got.Body)
	}
	if _, err := st.ModelFileByID(file.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("confirmed removal left a row: %v", err)
	}
}

func observeSharedRemoval(params any) json.RawMessage {
	p := params.(proto.ConfirmedStorageRemoveParams)
	raw, _ := json.Marshal(proto.StorageRemovalObservation{Mount: strings.Repeat("b", 64), RemovalID: p.RemovalID})
	return raw
}
func acknowledgeCacheRemoval(params any) json.RawMessage {
	p := params.(proto.ConfirmedNodeFileRemovalParams)
	raw, _ := json.Marshal(proto.CacheEvictResult{Removed: true, Path: p.StoragePath, EvictionID: p.EvictionID})
	return raw
}

func TestCacheRemovalLostReplyWithdrawsDeletedWeights(t *testing.T) {
	st := modelEvictionStore(t, "cache-lost-reply")
	model, node := modelEvictionFixture(t, st)
	lib := evictionStorage(t, st, proto.StorageNFSCache, node)
	root := t.TempDir()
	if _, err := st.UpdateStorage(lib.ID, store.StoragePatch{CachePath: &root}); err != nil {
		t.Fatal(err)
	}
	file := &store.ModelFile{ModelID: model.ID, StorageID: lib.ID, Path: "weights", State: proto.MFPresent}
	if _, err := st.UpsertModelFile(file); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "weights")
	if err := os.WriteFile(target, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	cache, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, StorageID: lib.ID, NodeID: node.ID, Path: target, State: proto.MFPresent})
	if err != nil {
		t.Fatal(err)
	}
	var id string
	router, token := modelEvictionRouter(t, st, func(_ context.Context, _ string, method string, params any) (json.RawMessage, error) {
		switch method {
		case proto.RPCStoragePeers:
			return json.RawMessage(`{"peers":[]}`), nil
		case proto.RPCNodeFileRemoveConfirmed:
			p := params.(proto.ConfirmedNodeFileRemovalParams)
			if p.StoragePath != target || p.ExpectedRoot != root || p.EvictionID == "" {
				t.Fatalf("cache request %+v", p)
			}
			if id == "" {
				id = p.EvictionID
				if err := os.Remove(target); err != nil {
					t.Fatal(err)
				}
				return nil, context.DeadlineExceeded
			}
			if p.EvictionID != id {
				t.Fatalf("new operation %s, want %s", p.EvictionID, id)
			}
			return acknowledgeCacheRemoval(p), nil
		case proto.RPCStorageRemovalPrepare:
			return observeSharedRemoval(params), nil
		case proto.RPCStorageRemoveTarget:
			return acknowledgeSharedRemoval(params), nil
		default:
			t.Fatalf("unexpected RPC %s", method)
			return nil, nil
		}
	})
	path := fmt.Sprintf("/api/v1/models/%d/storages/%d", model.ID, lib.ID)
	if got := modelEvictionRequest(t, router, token, path); got.Code != 409 {
		t.Fatalf("%d %s", got.Code, got.Body)
	}
	current, err := st.ModelFileByID(cache.ID)
	if err != nil || current.State != proto.MFDeleting || current.TransferID != id {
		t.Fatalf("lost reply: %+v %v", current, err)
	}
	if loc, err := st.ModelLocation(model.ID, lib.ID, node.ID); err != nil || loc.Ready {
		t.Fatalf("ready after loss: %+v %v", loc, err)
	}
	if err := st.CreateInstances(context.Background(), []*store.Instance{{UUID: "stale", NodeID: node.ID}}, [][]store.InstanceModelFile{{{ModelID: model.ID, ModelFileID: cache.ID, HostPath: target}}}); !errors.Is(err, store.ErrCacheDeletionPending) {
		t.Fatalf("stale plan: %v", err)
	}
	other, err := st.RegisterNode("cache-peer", store.HashToken("cache-peer"), "cache-peer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PrepareModelCopy(store.FileRef{ModelID: model.ID, StorageID: lib.ID, NodeID: other.ID}, "weights"); !errors.Is(err, store.ErrCacheDeletionPending) {
		t.Fatalf("new cache admitted during pending shared removal: %v", err)
	}
	if got := modelEvictionRequest(t, router, token, path); got.Code != 200 {
		t.Fatalf("%d %s", got.Code, got.Body)
	}
}

func TestRetiredWriterRecoveryRequiresExactOperationAndVerifiedAbsence(t *testing.T) {
	st := modelEvictionStore(t, "retired")
	model, writer := modelEvictionFixture(t, st)
	peer, err := st.RegisterNode("survivor", store.HashToken("peer"), "survivor")
	if err != nil {
		t.Fatal(err)
	}
	lib := evictionStorage(t, st, proto.StorageNFSCache, writer, peer)
	cacheRoot := t.TempDir()
	if _, err := st.UpdateStorage(lib.ID, store.StoragePatch{CachePath: &cacheRoot}); err != nil {
		t.Fatal(err)
	}
	cache, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, StorageID: lib.ID, NodeID: peer.ID, Path: filepath.Join(cacheRoot, "weights"), State: proto.MFPresent, SizeBytes: 64})
	if err != nil {
		t.Fatal(err)
	}
	row, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, StorageID: lib.ID, Path: "weights", State: proto.MFPresent})
	if err != nil {
		t.Fatal(err)
	}
	var pending proto.ConfirmedStorageRemoveParams
	online, present, probes := true, true, 0
	var cacheID string
	var cacheCalls int
	signer := modelEvictionSigner(t)
	token, err := managementSessionTestToken(t, st, signer, auth.Claims{UserID: 1, Username: "admin", Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	router := Router(Deps{Store: st, AuthSigner: signer, Online: func(uuid string) bool { return uuid == peer.UUID || online }, NodeCaps: func(string) []string {
		return []string{proto.CapStorageRemoveConfirmed, proto.CapStorageRemovalTarget, proto.CapNodeFileRemovalMount, proto.CapNodeFileRemovalBoundRetry, proto.CapNodeFileRemovalPrepare}
	}, CallNode: func(_ context.Context, uuid, method string, arg any) (json.RawMessage, error) {
		if method == proto.RPCNodeFileRemovalPrepare {
			p := arg.(proto.ModelEvictParams)
			return json.Marshal(proto.NodeFileRemovalObservation{Identity: proto.StorageRemovalMount("test", p.StoragePath, p.ExpectedRoot, false), Mount: testNodeRemovalMount})
		}
		switch method {
		case proto.RPCStoragePeers:
			return json.RawMessage(`{"peers":[]}`), nil
		case proto.RPCStorageRemovalPrepare:
			pending = arg.(proto.ConfirmedStorageRemoveParams)
			pending.Mount = strings.Repeat("b", 64)
			return observeSharedRemoval(arg), nil
		case proto.RPCNodeFileRemoveConfirmed:
			p := arg.(proto.ConfirmedNodeFileRemovalParams)
			if uuid != peer.UUID || p.StoragePath != cache.Path || p.EvictionID == "" {
				t.Fatalf("wrong cache target: %s %+v", uuid, p)
			}
			cacheCalls++
			if cacheCalls == 1 {
				cacheID = p.EvictionID
				online = false
				return nil, context.DeadlineExceeded
			}
			if cacheCalls != 2 || p.EvictionID != cacheID {
				t.Fatalf("cache retry changed identity: %+v", p)
			}
			return acknowledgeCacheRemoval(p), nil
		case proto.RPCStorageRemoveTarget:
			if uuid != writer.UUID {
				t.Fatal("peer received destructive RPC")
			}
			t.Fatal("shared delete must not run after a lost cache reply")
			return nil, nil
		case proto.RPCStorageRemovalVerify:
			probes++
			if uuid != peer.UUID || arg.(proto.ConfirmedStorageRemoveParams) != pending {
				t.Fatalf("unbound probe: %s %+v", uuid, arg)
			}
			if present {
				return nil, &proto.RPCError{Code: proto.ErrorModelFileChanged, Message: "still present"}
			}
			return acknowledgeSharedRemoval(arg), nil
		}
		return nil, fmt.Errorf("unexpected RPC %s", method)
	}})
	path := fmt.Sprintf("/api/v1/models/%d/storages/%d", model.ID, lib.ID)
	call := func(query string, code int) string {
		got := modelEvictionRequest(t, router, token, path+query)
		if got.Code != code {
			t.Fatalf("%s: %d %s", query, got.Code, got.Body)
		}
		return got.Body.String()
	}
	call("", 409)
	query := "?retired_node=" + writer.UUID + "&removal_id="
	online = true
	call(query+pending.RemovalID, 409)
	online = false
	pendingCaches, err := st.PendingCacheDeletions(lib.ID, peer.ID)
	if err != nil || len(pendingCaches) != 0 {
		t.Errorf("manual deletion reached automatic cleanup: %v %v", pendingCaches, err)
	}
	cacheEntries, err := st.NodeCacheEntries(lib.ID, peer.ID)
	if err != nil || len(cacheEntries) != 1 || cacheEntries[0].ID != cache.ID || cacheEntries[0].SizeBytes != 64 {
		t.Fatalf("pending cache must still reserve capacity: %v %v", cacheEntries, err)
	}
	if msg := call("", 409); !strings.Contains(msg, writer.UUID) || !strings.Contains(msg, pending.RemovalID) {
		t.Fatal(msg)
	}
	call(query+"stale", 409)
	if probes != 0 {
		t.Fatal("invalid confirmation reached agent")
	}
	call(query+pending.RemovalID, 409)
	if cacheCalls != 2 || probes != 1 {
		t.Fatalf("cache confirmation calls=%d, share verify calls=%d", cacheCalls, probes)
	}
	if _, err := st.ModelFileByID(cache.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("acknowledged cache remains: %v", err)
	}
	if f, err := st.ModelFileByID(row.ID); err != nil || f.State != proto.MFDeleting {
		t.Fatalf("lost guard %+v %v", f, err)
	}
	if err := st.DeleteNode(writer.UUID); !errors.Is(err, store.ErrCacheDeletionPending) {
		t.Fatalf("retired node lost its guard: %v", err)
	}
	present = false
	call(query+pending.RemovalID, 200)
	if _, err := st.ModelFileByID(row.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	if err := st.DeleteNode(writer.UUID); err != nil {
		t.Fatalf("verified operation still blocks node retirement: %v", err)
	}
}

func TestLegacySharedRemovalUsesReadOnlyVerificationOnOriginalWriter(t *testing.T) {
	st := modelEvictionStore(t, "legacy-retry")
	model, node := modelEvictionFixture(t, st)
	storage := evictionStorage(t, st, proto.StorageNFS, node)
	file, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, StorageID: storage.ID, Path: "weights", State: proto.MFPresent})
	if err != nil {
		t.Fatal(err)
	}
	mount := proto.StorageRemovalMount(storage.Type, storage.Path, storage.Export, false)
	if _, err := st.BeginStorageFileRemoval(storage, file, node.ID, mount, "legacy-token"); err != nil {
		t.Fatal(err)
	}
	router, token := modelEvictionRouter(t, st, func(_ context.Context, uuid, method string, params any) (json.RawMessage, error) {
		switch method {
		case proto.RPCStoragePeers:
			return json.RawMessage(`{"peers":[]}`), nil
		case proto.RPCStorageRemovalVerify:
			p := params.(proto.ConfirmedStorageRemoveParams)
			if uuid != node.UUID || p.Mount != mount || p.RemovalID != "legacy-token" || p.LegacyTarget != "/library/weights" {
				t.Fatalf("verification targeted %s with %+v", uuid, p)
			}
			return nil, &proto.RPCError{Code: proto.ErrorModelFileChanged, Message: "journal missing"}
		default:
			t.Fatalf("unexpected or destructive RPC %s", method)
			return nil, nil
		}
	})
	path := fmt.Sprintf("/api/v1/models/%d/storages/%d", model.ID, storage.ID)
	got := modelEvictionRequest(t, router, token, path)
	if got.Code != 409 || !strings.Contains(got.Body.String(), "STORAGE_REMOVAL_PENDING") || !strings.Contains(got.Body.String(), "verification_directory") {
		t.Fatalf("missing recovery guidance: %d %s", got.Code, got.Body)
	}
	if row, err := st.ModelFileByID(file.ID); err != nil || row.State != proto.MFDeleting {
		t.Fatalf("legacy intent was cleared: %+v %v", row, err)
	}
}
