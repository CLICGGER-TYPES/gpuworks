package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestRetiredNodeCacheRemovalWithoutSharedDeletion(t *testing.T) {
	for _, storageType := range []string{proto.StorageNFSCache, proto.StorageLocal} {
		t.Run(storageType, func(t *testing.T) { checkRetiredNodeFileRemoval(t, storageType) })
	}
}

func checkRetiredNodeFileRemoval(t *testing.T, storageType string) {
	t.Helper()
	st := modelEvictionStore(t, "retired-node-cache")
	model, node := modelEvictionFixture(t, st)
	peer, err := st.RegisterNode("cache-peer", store.HashToken("peer"), "peer")
	if err != nil {
		t.Fatal(err)
	}
	var lib *store.Storage
	root := t.TempDir()
	if storageType == proto.StorageNFSCache {
		lib = evictionStorage(t, st, proto.StorageNFSCache, node, peer)
		if _, err := st.UpdateStorage(lib.ID, store.StoragePatch{CachePath: &root}); err != nil {
			t.Fatal(err)
		}
	} else {
		lib, err = st.CreateStorage(&store.Storage{Name: "local", Type: proto.StorageLocal, Path: root, Enabled: true, AllNodes: true}, nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(root, "weights")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "model.safetensors"), []byte("verified media"), 0600); err != nil {
		t.Fatal(err)
	}
	put := func(nodeID uint, path string) *store.ModelFile {
		t.Helper()
		file, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, StorageID: lib.ID, NodeID: nodeID, Path: path, State: proto.MFPresent})
		if err != nil {
			t.Fatal(err)
		}
		return file
	}
	other := put(peer.ID, target)
	preserved := []uint{other.ID}
	if storageType == proto.StorageNFSCache {
		preserved = append(preserved, put(0, "weights").ID)
	}
	cache := put(node.ID, target)
	signer := modelEvictionSigner(t)
	token, err := managementSessionTestToken(t, st, signer, auth.Claims{UserID: 1, Username: "admin", Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	online := true
	var removalID string
	router := Router(Deps{
		Store: st, AuthSigner: signer, Online: func(uuid string) bool { return uuid != node.UUID || online },
		NodeCaps: func(string) []string {
			return []string{proto.CapStorageRemoveConfirmed, proto.CapStorageRemovalTarget, proto.CapNodeFileRemovalMount, proto.CapNodeFileRemovalBoundRetry, proto.CapNodeFileRemovalPrepare}
		},
		CallNode: func(_ context.Context, uuid, method string, arg any) (json.RawMessage, error) {
			if method == proto.RPCNodeFileRemovalPrepare {
				p := arg.(proto.ModelEvictParams)
				return json.Marshal(proto.NodeFileRemovalObservation{Identity: proto.StorageRemovalMount("test", p.StoragePath, p.ExpectedRoot, false), Mount: testNodeRemovalMount})
			}
			if uuid != node.UUID || method != proto.RPCNodeFileRemoveConfirmed || removalID != "" {
				t.Fatalf("unexpected RPC %s to %s", method, uuid)
			}
			removalID = arg.(proto.ConfirmedNodeFileRemovalParams).EvictionID
			if err := os.RemoveAll(target); err != nil {
				t.Fatal(err)
			}
			return nil, context.DeadlineExceeded
		},
	})
	path := fmt.Sprintf("/api/v1/models/%d/nodes/%s?storage_id=%d", model.ID, node.UUID, lib.ID)
	deletePath := path + "&file_id=" + strconv.Itoa(int(cache.ID)) + "&expected_path=" + url.QueryEscape(cache.Path)
	if got := modelEvictionRequest(t, router, token, deletePath); got.Code != 409 || removalID == "" {
		t.Fatal(got.Code, got.Body)
	}
	checkPending := func() {
		t.Helper()
		file, err := st.ModelFileByID(cache.ID)
		if err != nil || file.State != proto.MFDeleting || file.TransferID != removalID {
			t.Fatal(file, err)
		}
		if err := st.DeleteNode(node.UUID); !errors.Is(err, store.ErrCacheDeletionPending) {
			t.Fatal(err)
		}
	}
	checkPending()
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("evidence points to a directory still present: %v", err)
	}
	q := url.Values{
		"retired_node": {node.UUID}, "cache_disposition": {"verified_absent"},
		"cache_file_id": {strconv.Itoa(int(cache.ID))}, "cache_path": {cache.Path},
		"cache_removal_id": {removalID}, "cache_evidence": {"media-42"},
	}
	recover := func() int { return modelEvictionRequest(t, router, token, path+"&"+q.Encode()).Code }
	if got := recover(); got != 409 {
		t.Fatal("online writer accepted", got)
	}
	online = false
	got := modelEvictionRequest(t, router, token, deletePath)
	if got.Code != 409 || !strings.Contains(got.Body.String(), "RETIRED_CACHE_UNVERIFIED") ||
		!strings.Contains(got.Body.String(), removalID) {
		t.Fatal(got.Code, got.Body)
	}
	for _, key := range []string{"retired_node", "cache_removal_id", "cache_evidence"} {
		value := q.Get(key)
		q.Set(key, "")
		if got := recover(); got != 409 {
			t.Fatal(key, got)
		}
		checkPending()
		q.Set(key, value)
	}
	if got := recover(); got != 200 {
		t.Fatal(got)
	}
	if _, err := st.ModelFileByID(cache.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	if err := st.DeleteNode(node.UUID); err != nil {
		t.Fatal(err)
	}
	for _, id := range preserved {
		if file, err := st.ModelFileByID(id); err != nil || file.State != proto.MFPresent {
			t.Fatal(file, err)
		}
	}
	audit, err := st.RetiredCacheDispositions("")
	if err != nil || len(audit) != 1 || audit[0].FileID != cache.ID || audit[0].CacheOperationID != removalID || audit[0].Evidence != "media-42" {
		t.Fatal(audit, err)
	}
}
