package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestSharedModelRemovalReadOnlyWriter(t *testing.T) {
	st := modelEvictionStore(t, "readonly")
	model, writer := modelEvictionFixture(t, st)
	lib := evictionStorage(t, st, proto.StorageNFS, writer)
	row, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, StorageID: lib.ID, Path: "weights", State: proto.MFPresent})
	if err != nil {
		t.Fatal(err)
	}
	var intent proto.ConfirmedStorageRemoveParams
	probes := 0
	router, token := modelEvictionRouter(t, st, func(_ context.Context, uuid, method string, arg any) (json.RawMessage, error) {
		switch method {
		case proto.RPCStoragePeers:
			if intent.RemovalID != "" {
				t.Fatal("read-only retry refreshed heartbeat")
			}
			return json.RawMessage(`{"peers":[]}`), nil
		case proto.RPCStorageRemovalPrepare:
			return observeSharedRemoval(arg), nil
		case proto.RPCStorageRemoveTarget:
			if intent.RemovalID != "" {
				t.Fatal("delete replayed on read-only mount")
			}
			intent = arg.(proto.ConfirmedStorageRemoveParams)
			return nil, context.DeadlineExceeded
		case proto.RPCStorageRemovalVerify:
			if uuid != writer.UUID || arg.(proto.ConfirmedStorageRemoveParams) != intent {
				t.Fatalf("incorrect verification: %s %+v", uuid, arg)
			}
			probes++
			if probes == 1 {
				return nil, &proto.RPCError{Code: proto.ErrorModelFileChanged, Message: "staged data remains"}
			}
			return acknowledgeSharedRemoval(arg), nil
		}
		t.Fatalf("unexpected RPC: %s", method)
		return nil, nil
	})
	path := fmt.Sprintf("/api/v1/models/%d/storages/%d", model.ID, lib.ID)
	if got := modelEvictionRequest(t, router, token, path); got.Code != 409 {
		t.Fatal(got.Code, got.Body)
	}
	if err := st.ApplyStorageStatus(writer.ID, proto.StorageStatusReport{Storages: []proto.StorageStatus{{ID: lib.ID, Path: lib.Path, State: proto.StorageStateReady, Writable: false}}}); err != nil {
		t.Fatal(err)
	}
	if got := modelEvictionRequest(t, router, token, path); got.Code != 409 || probes != 1 {
		t.Fatalf("verify with data: %d %s, probes=%d", got.Code, got.Body, probes)
	}
	if f, err := st.ModelFileByID(row.ID); err != nil || f.State != proto.MFDeleting {
		t.Fatal(f, err)
	}
	if got := modelEvictionRequest(t, router, token, path); got.Code != 200 || probes != 2 {
		t.Fatalf("absent: %d %s, probes=%d", got.Code, got.Body, probes)
	}
	if _, err := st.ModelFileByID(row.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestRetiredWriterCacheDisposition(t *testing.T) {
	for _, scenario := range []string{"untouched survivor", "lost reply on writer", "untouched writer", "suspended writer"} {
		t.Run(scenario, func(t *testing.T) {
			st := modelEvictionStore(t, "disposition")
			model, writer := modelEvictionFixture(t, st)
			peer, err := st.RegisterNode("cache-survivor", store.HashToken("peer"), "peer")
			if err != nil {
				t.Fatal(err)
			}
			lib := evictionStorage(t, st, proto.StorageNFSCache, writer, peer)
			owner := writer
			if scenario == "untouched survivor" {
				owner = peer
			}
			cache, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, StorageID: lib.ID, NodeID: owner.ID, Path: "/cache-old/weights", State: proto.MFPresent})
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "suspended writer" {
				cache.State, cache.Acquisition, cache.TransferID = proto.MFDownloading, proto.ModelAcquireCopy, "running-copy"
				cache, err = st.UpsertModelFile(cache)
				if err != nil {
					t.Fatal(err)
				}
				if err := st.SuspendCacheCopy(cache.ID, cache.TransferID); err != nil {
					t.Fatal(err)
				}
				cache, err = st.ModelFileByID(cache.ID)
				if err != nil || cache.State != proto.MFAbsent || cache.TransferID == "" || cache.TransferID == "running-copy" {
					t.Fatal(cache, err)
				}
			}
			row, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, StorageID: lib.ID, Path: "weights", State: proto.MFPresent})
			if err != nil {
				t.Fatal(err)
			}
			signer := modelEvictionSigner(t)
			token, err := managementSessionTestToken(t, st, signer, auth.Claims{UserID: 1, Username: "admin", Role: "admin"})
			if err != nil {
				t.Fatal(err)
			}
			online, verified, probes := true, false, 0
			var explicitID string
			cacheID := cache.TransferID
			router := Router(Deps{
				Store: st, AuthSigner: signer, Log: slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelWarn})),
				Online: func(uuid string) bool { return uuid != writer.UUID || online },
				NodeCaps: func(string) []string {
					return []string{proto.CapStorageRemoveConfirmed, proto.CapStorageRemovalTarget, proto.CapNodeFileRemovalMount, proto.CapNodeFileRemovalBoundRetry, proto.CapNodeFileRemovalPrepare}
				},
				CallNode: func(_ context.Context, uuid, method string, arg any) (json.RawMessage, error) {
					if method == proto.RPCNodeFileRemovalPrepare {
						p := arg.(proto.ModelEvictParams)
						return json.Marshal(proto.NodeFileRemovalObservation{Identity: proto.StorageRemovalMount("test", p.StoragePath, p.ExpectedRoot, false), Mount: testNodeRemovalMount})
					}
					switch method {
					case proto.RPCStoragePeers:
						return json.RawMessage(`{"peers":[]}`), nil
					case proto.RPCStorageRemovalPrepare:
						return observeSharedRemoval(arg), nil
					case proto.RPCNodeFileRemoveConfirmed:
						req := arg.(proto.ConfirmedNodeFileRemovalParams)
						if scenario == "untouched survivor" && uuid == peer.UUID {
							if req.EvictionID == "" || req.StoragePath != "/cache-old/weights" {
								t.Fatal(req)
							}
							f, err := st.ModelFileByID(cache.ID)
							if err != nil || f.State != proto.MFDeleting || f.TransferID != req.EvictionID || f.Path != req.StoragePath {
								t.Fatal(f, err)
							}
							if explicitID == "" {
								explicitID = req.EvictionID
								return nil, context.DeadlineExceeded
							}
							if req.EvictionID != explicitID {
								t.Fatal("retry must use receipt for the original copy")
							}
							return json.Marshal(proto.CacheEvictResult{Removed: true, Path: req.StoragePath, EvictionID: explicitID})
						}
						if !online || uuid != writer.UUID || scenario != "lost reply on writer" {
							t.Fatalf("recovery sent eviction to %s", uuid)
						}
						cacheID = arg.(proto.ConfirmedNodeFileRemovalParams).EvictionID
						return nil, context.DeadlineExceeded
					case proto.RPCStorageRemovalVerify:
						if uuid != peer.UUID {
							t.Fatal(uuid, method)
						}
						probes++
						if !verified {
							return nil, &proto.RPCError{Code: proto.ErrorModelFileChanged, Message: "still present"}
						}
						return acknowledgeSharedRemoval(arg), nil
					}
					t.Fatalf("unexpected RPC %s", method)
					return nil, nil
				}})
			path := fmt.Sprintf("/api/v1/models/%d/storages/%d", model.ID, lib.ID)
			if scenario == "lost reply on writer" {
				if got := modelEvictionRequest(t, router, token, path); got.Code != 409 || cacheID == "" {
					t.Fatal(got.Code, got.Body)
				}
			} else {
				if _, err := st.BeginStorageFileRemoval(lib, row, writer.ID, strings.Repeat("b", 64), "shared-intent"); err != nil {
					t.Fatal(err)
				}
			}
			row, err = st.ModelFileByID(row.ID)
			if err != nil {
				t.Fatal(err)
			}
			online = false
			recovery := path + "?retired_node=" + writer.UUID + "&removal_id=" + row.TransferID
			got := modelEvictionRequest(t, router, token, recovery)
			var conflict struct {
				Code   string
				Params struct {
					FileID         uint   `json:"file_id"`
					CacheRemovalID string `json:"cache_removal_id"`
					Path           string
					Node           string
					StagedPath     string `json:"staged_path"`
				}
			}
			if err := json.Unmarshal(got.Body.Bytes(), &conflict); err != nil {
				t.Fatal(err)
			}
			if got.Code != 409 || conflict.Params.FileID != cache.ID || conflict.Params.Node != owner.UUID || conflict.Params.Path != cache.Path || probes != 0 {
				t.Fatalf("recovery response: %d %s probes=%d", got.Code, got.Body, probes)
			}
			if f, err := st.ModelFileByID(cache.ID); err != nil || f.TransferID != cacheID {
				t.Fatal(f, err)
			}
			if scenario == "untouched survivor" {
				if conflict.Code != "CACHE_REMOVAL_NOT_STARTED" {
					t.Fatal(conflict.Code)
				}
				explicit := fmt.Sprintf("/api/v1/models/%d/nodes/%s?storage_id=%d&file_id=%d&expected_path=%s", model.ID, peer.UUID, lib.ID, cache.ID, url.QueryEscape(cache.Path))
				if got := modelEvictionRequest(t, router, token, explicit); got.Code != 409 || explicitID == "" {
					t.Fatal(got.Code, got.Body)
				}
				if got := modelEvictionRequest(t, router, token, explicit); got.Code != 200 {
					t.Fatal(got.Code, got.Body)
				}
			} else {
				if conflict.Code != "RETIRED_CACHE_UNVERIFIED" || conflict.Params.CacheRemovalID != cacheID || (scenario == "lost reply on writer" && conflict.Params.StagedPath != filepath.Join(filepath.Dir(cache.Path), ".gpuworks-evictions", proto.EvictionReceiptName(cache.Path, cacheID), "data")) {
					t.Fatal(got.Body)
				}
				q := url.Values{
					"cache_disposition": {"verified_absent"}, "cache_file_id": {strconv.Itoa(int(cache.ID))},
					"cache_path": {cache.Path}, "cache_removal_id": {cacheID}, "cache_evidence": {"asset-check-42"},
				}
				for _, key := range []string{"cache_path", "cache_file_id", "cache_removal_id", "cache_evidence", "cache_disposition"} {
					v := q.Get(key)
					q.Del(key)
					if got := modelEvictionRequest(t, router, token, recovery+"&"+q.Encode()); got.Code != 409 || probes != 0 {
						t.Fatal(key, got.Code, got.Body, probes)
					}
					q.Set(key, v)
				}
				if f, err := st.ModelFileByID(cache.ID); err != nil || f.TransferID != cacheID {
					t.Fatal(f, err)
				}
				if err := st.DB().Exec(`CREATE TRIGGER reject_cache_evidence BEFORE INSERT ON retired_cache_dispositions BEGIN SELECT RAISE(ABORT, 'test audit write failure'); END`).Error; err != nil {
					t.Fatal(err)
				}
				if got := modelEvictionRequest(t, router, token, recovery+"&"+q.Encode()); got.Code >= 300 && probes == 0 {
					if f, err := st.ModelFileByID(cache.ID); err != nil || f.TransferID != cacheID {
						t.Fatal(f, err)
					}
				} else {
					t.Fatal(got.Code, got.Body, probes)
				}
				if err := st.DB().Exec("DROP TRIGGER reject_cache_evidence").Error; err != nil {
					t.Fatal(err)
				}
				if got := modelEvictionRequest(t, router, token, recovery+"&"+q.Encode()); got.Code != 409 || probes != 1 {
					t.Fatal(got.Code, got.Body, probes)
				}
				records, err := st.RetiredCacheDispositions(row.TransferID)
				if err != nil || len(records) != 1 || records[0].Evidence != "asset-check-42" ||
					records[0].Actor != "admin" || records[0].FileID != cache.ID ||
					records[0].CacheOperationID != cacheID || records[0].NodeUUID != writer.UUID {
					t.Fatal(records, err)
				}
			}
			if _, err := st.ModelFileByID(cache.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatal(err)
			}
			if err := st.DeleteNode(writer.UUID); !errors.Is(err, store.ErrCacheDeletionPending) {
				t.Fatal(err)
			}
			verified = true
			if got := modelEvictionRequest(t, router, token, recovery); got.Code != 200 {
				t.Fatal(got.Code, got.Body)
			}
			if err := st.DeleteNode(writer.UUID); err != nil {
				t.Fatal(err)
			}
		})
	}
}
