package api

import (
	"errors"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// evictModelNode removes a model's files from one node: its copy in a local
// storage, or its cache entry of an nfs_cache storage.
func (a *apiHandlers) evictModelNode(w http.ResponseWriter, r *http.Request) {
	modelID := parseUint(chi.URLParam(r, "id"))
	if modelID == 0 {
		writeProductError(w, http.StatusBadRequest, ErrorModelIDInvalid, "invalid model id", nil)
		return
	}
	if _, err := a.d.Store.GetModel(modelID); err != nil {
		writeStoreErr(w, r, err)
		return
	}
	node, err := a.d.Store.NodeByUUID(chi.URLParam(r, "uuid"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, err)
		} else {
			writeErr(w, http.StatusBadRequest, err)
		}
		return
	}
	storage, err := a.localStorageForNode(modelID, node, storageRefFromQuery(r))
	if err != nil {
		writeStoreErr(w, r, err)
		return
	}
	if !store.NodeFilesDeletable(storage) {
		writeStorageWriteErr(w, r, storage, store.ErrStorageDisabled)
		return
	}
	ref := store.FileRef{ModelID: modelID, StorageID: storage.ID, NodeID: node.ID}
	release, err := a.d.Store.ReserveModelFileDeletion(ref)
	if err != nil {
		writeStoreErr(w, r, err)
		return
	}
	defer release()
	mf, err := a.d.Store.ModelFileAt(ref)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	q := r.URL.Query()
	resumingRemoval := hasNodeFileRemoval(mf)
	if q.Has("retired_node") || hasCacheDisposition(q) {
		if q.Has("verify_removal_id") {
			writeModelFileChanged(w)
			return
		}
		if err := a.recoverRetiredNodeCache(r, storage, node, mf); err != nil {
			writeSharedModelRemovalError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, dto.ModelFileEviction{LogicalBytes: mf.SizeBytes, PhysicalBytes: mf.Downloaded})
		return
	}
	expectedPath := q.Get("expected_path")
	if resumingRemoval && !filepath.IsAbs(expectedPath) && q.Get("expected_root") != "" {
		expectedPath, _ = proto.JoinWithin(q.Get("expected_root"), expectedPath)
	}
	if mf != nil || q.Has("file_id") || q.Has("expected_path") || q.Has("verify_removal_id") {
		if mf == nil || parseUint(q.Get("file_id")) != mf.ID || !q.Has("expected_path") || expectedPath != mf.Path {
			writeModelFileChanged(w)
			return
		}
	}
	var params proto.ModelEvictParams
	registrationOnly := false
	if mf != nil {
		confirmedRoot := q.Get("expected_root")
		params, err = a.modelNodeEvictionParams(storage, node, mf.Path)
		if errors.Is(err, store.ErrStateChanged) {
			// Older local registrations could name an absolute path outside
			// the configured root. The inspection can justify dropping the
			// registration, but it cannot authorize deleting those files.
			registrationOnly = storage.Type == proto.StorageLocal && operatorDirectory(mf) && filepath.IsAbs(mf.Path) && confirmedRoot == ""
			if !registrationOnly {
				writeModelFileChanged(w)
				return
			}
		} else if err != nil {
			writeStoreErr(w, r, err)
			return
		}
		if (confirmedRoot != "" && confirmedRoot != params.ExpectedRoot) || (!filepath.IsAbs(mf.Path) && confirmedRoot == "") {
			writeModelFileChanged(w)
			return
		}
	}
	if resumingRemoval && !q.Has("verify_removal_id") && a.d.Online != nil && !a.d.Online(node.UUID) {
		writeSharedModelRemovalError(w, r, a.attestRetiredCache(r, storage, node, nil, mf))
		return
	}
	if err := a.d.Store.CheckModelFileEviction(ref); err != nil && !(resumingRemoval && errors.Is(err, store.ErrCacheDeletionPending)) {
		var occupied *store.ModelFilePathOccupiedError
		if errors.As(err, &occupied) || errors.Is(err, store.ErrStateChanged) || errors.Is(err, store.ErrSharedStorageBoundary) {
			writeErr(w, http.StatusConflict, deployment.ModelFilePathProductError(err))
		} else if errors.Is(err, store.ErrReferenced) {
			writeModelFileReferenced(w, r, err)
		} else if errors.Is(err, store.ErrCacheDeletionPending) {
			writeStoreErr(w, r, err)
		} else {
			writeErr(w, http.StatusInternalServerError, err)
		}
		return
	}
	if mf == nil {
		writeJSON(w, http.StatusOK, dto.ModelFileEviction{})
		return
	}
	if q.Has("verify_removal_id") {
		if !resumingRemoval || q.Get("verify_removal_id") != mf.TransferID || registrationOnly {
			writeModelFileChanged(w)
			return
		}
		if a.d.CallNode == nil {
			writeUnavailable(w, ErrorNodeRPCUnavailable, "node RPC is not configured", nil)
			return
		}
		if err := a.verifyNodeStorageCopy(r.Context(), mf, node, params); err != nil {
			writeSharedModelRemovalError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, dto.ModelFileEviction{LogicalBytes: mf.SizeBytes, PhysicalBytes: mf.Downloaded})
		return
	}
	if a.d.CallNode == nil {
		writeUnavailable(w, ErrorNodeRPCUnavailable, "node RPC is not configured", nil)
		return
	}
	if mf.State == proto.MFSyncing && a.d.ModelTransfers != nil {
		if err := a.checkNodeFileRemovalMutation(node.UUID, true); err != nil {
			writeSharedModelRemovalError(w, r, err)
			return
		}
		updated, err := a.d.ModelTransfers.Cancel(r.Context(), modelID, node.UUID)
		if err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		if updated == nil || updated.ID != mf.ID || updated.ModelID != mf.ModelID || updated.NodeID != mf.NodeID ||
			updated.StorageID != mf.StorageID || updated.Path != mf.Path || updated.TransferID != mf.TransferID || updated.State != proto.MFDownloadRequired {
			writeModelFileChanged(w)
			return
		}
		mf = updated
	}
	removal := removeDir
	var observation proto.NodeFileRemovalObservation
	if operatorDirectory(mf) && !resumingRemoval {
		if registrationOnly {
			removal, err = a.operatorDirRemoval(r.Context(), node.UUID, mf.Path, 0, storage.Type == proto.StorageLocal)
			if err != nil {
				writeSharedModelRemovalError(w, r, err)
				return
			}
			if removal == removeDir {
				writeModelFileChanged(w)
				return
			}
		} else {
			probe := params
			probe.ObserveStandalone = true
			observed, err := a.observeNodeStorageCopy(r.Context(), node.UUID, probe)
			if err != nil {
				writeSharedModelRemovalError(w, r, err)
				return
			}
			switch observed.Directory {
			case proto.NodeRemovalStandalone:
				observation = observed
			case proto.NodeRemovalMissing:
				removal = dirGone
			case proto.NodeRemovalKeep:
				removal = keepDir
			default:
				writeModelFileChanged(w)
				return
			}
		}
	}
	if removal == removeDir {
		if err := a.removeNodeStorageCopy(r.Context(), storage, mf, node, params, observation); err != nil {
			writeSharedModelRemovalError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, dto.ModelFileEviction{LogicalBytes: mf.SizeBytes, PhysicalBytes: mf.Downloaded})
		return
	}
	result, err := a.d.Store.EvictConfirmedModelFile(ref, mf)
	if errors.Is(err, store.ErrStateChanged) {
		writeModelFileChanged(w)
		return
	}
	if err != nil {
		if errors.Is(err, store.ErrReferenced) {
			writeModelFileReferenced(w, r, err)
		} else if errors.Is(err, store.ErrCacheDeletionPending) {
			writeStoreErr(w, r, err)
		} else {
			writeErr(w, http.StatusInternalServerError, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, dto.ModelFileEviction{LogicalBytes: result.LogicalBytes, PhysicalBytes: result.PhysicalBytes, FilesKept: removal == keepDir})
}

// deleteModelInStorage removes a model from a shared storage: the one copy
// every node reads, and, for nfs_cache, every node's cache of it. Another
// gpuworks using the same storage is warned about and needs force.
func (a *apiHandlers) deleteModelInStorage(w http.ResponseWriter, r *http.Request) {
	modelID := parseUint(chi.URLParam(r, "id"))
	storage, err := a.d.Store.StorageByID(parseUint(chi.URLParam(r, "storage_id")))
	if err != nil {
		writeStoreErr(w, r, err)
		return
	}
	if !proto.StorageShared(storage.Type) {
		writeProductError(w, http.StatusBadRequest, ErrorStorageTypeInvalid, "a local storage's files are deleted per node", nil)
		return
	}
	ref := store.FileRef{ModelID: modelID, StorageID: storage.ID}
	initial, err := a.d.Store.ModelFileAt(ref)
	if err != nil {
		writeStoreErr(w, r, err)
		return
	}
	if r.URL.Query().Has("retired_node") || r.URL.Query().Has("removal_id") || hasCacheDisposition(r.URL.Query()) {
		a.verifyPendingModelRemoval(w, r, storage, initial, true)
		return
	}
	if initial.State == proto.MFDeleting {
		if _, err := a.sharedModelRemovalNode(storage, initial); err != nil {
			a.verifyPendingModelRemoval(w, r, storage, initial, false)
			return
		}
	}
	if err := a.d.Store.StorageAcceptsWrites(storage); err != nil {
		writeStorageWriteErr(w, r, storage, err)
		return
	}
	if !writeModelStorageEvictionCheck(w, r, a.d.Store.CheckModelFilesInStorage(modelID, storage.ID)) {
		return
	}
	force := r.URL.Query().Get("force") == "1" || strings.EqualFold(r.URL.Query().Get("force"), "true")
	peers, err := a.storagePeers().Refresh(r.Context(), storage)
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	var inUse []map[string]any
	for _, peer := range peers {
		if peer.Fresh {
			inUse = append(inUse, map[string]any{"id": peer.ID, "name": peer.Name, "last_seen_seconds": peer.LastSeenSeconds})
		}
	}
	if len(inUse) > 0 && !force {
		writeProductError(w, http.StatusConflict, ErrorStorageSharedByOtherControlPlanes,
			"other gpuworks installations use this storage; delete with force to remove the files anyway",
			map[string]any{"control_planes": inUse, "storage": storage.Name})
		return
	}
	release, err := a.d.Store.ReserveModelFileDeletion(ref)
	if err != nil {
		writeStoreErr(w, r, err)
		return
	}
	defer release()
	if err := a.checkModelStorageRevision(storage); err != nil {
		if errors.Is(err, store.ErrStateChanged) {
			writeModelFileChanged(w)
		} else {
			writeStoreErr(w, r, err)
		}
		return
	}
	// Read the authoritative row and caches after the peer probe. The
	// reservation prevents a transfer from adding a cache during deletion.
	files, err := a.d.Store.ModelFilesForStorageEviction(modelID, storage.ID)
	if !writeModelStorageEvictionCheck(w, r, err) {
		return
	}
	var row *store.ModelFile
	for i := range files {
		if files[i].NodeID == 0 {
			row = &files[i]
			break
		}
	}
	if row == nil {
		writeStoreErr(w, r, store.ErrNotFound)
		return
	}
	writer, err := a.sharedModelRemovalNode(storage, row)
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	var removal dirRemoval
	if err := a.removeSharedModel(r.Context(), storage, row, writer, files, &removal); err != nil {
		writeSharedModelRemovalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, dto.StorageModelDeleted{Deleted: row.Path, SizeBytes: row.SizeBytes, FilesKept: removal == keepDir})
}

func writeSharedModelRemovalError(w http.ResponseWriter, r *http.Request, err error) {
	var rpc *proto.RPCError
	if errors.As(err, &rpc) && (rpc.Code == proto.ErrorModelFileChanged || rpc.Code == proto.ErrorModelFileSharedMount) {
		writeProductError(w, http.StatusConflict, rpc.Code, rpc.Message, rpc.Params)
	} else if errors.Is(err, store.ErrStateChanged) {
		writeModelFileChanged(w)
	} else if errors.Is(err, store.ErrReferenced) {
		writeModelFileReferenced(w, r, err)
	} else {
		writeErr(w, http.StatusConflict, err)
	}
}
