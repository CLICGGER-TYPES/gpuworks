package api

import (
	"errors"
	"net/http"
	"sort"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// storageModelFiles lists the model files a storage holds, for its detail
// page: the shared copy of each model first, then node rows (local copies or
// nfs_cache node caches) by model and node name.
func (a *apiHandlers) storageModelFiles(w http.ResponseWriter, r *http.Request) {
	row, err := a.d.Store.StorageByID(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeStoreErr(w, r, err)
		return
	}
	files, err := a.d.Store.ModelFilesInStorage(row.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	deployments, err := a.d.Store.DeploymentsReadingFiles(row.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	models := map[uint]*store.Model{}
	nodes := map[uint]*store.Node{}
	for _, file := range files {
		for _, id := range []uint{file.NodeID, file.WriterNodeID} {
			if _, loaded := nodes[id]; id == 0 || loaded {
				continue
			}
			node, err := a.d.Store.NodeByID(id)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				if a.d.Log != nil {
					a.d.Log.Error("load node for storage model files", "storage_id", row.ID, "node_id", id, "error", err)
				}
				writeErr(w, http.StatusInternalServerError, err)
				return
			}
			nodes[id] = node
		}
	}
	roots, err := modelNodeDeleteRoots(a.d.Store, files, func(id uint) *store.Node { return nodes[id] })
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	out := make([]dto.StorageModelFile, 0, len(files))
	for _, mf := range files {
		node := nodes[mf.NodeID]
		// An orphaned node copy has no safe target for a file action.
		if mf.NodeID != 0 && (node == nil || node.UUID == "") {
			continue
		}
		model, ok := models[mf.ModelID]
		if !ok {
			if m, err := a.d.Store.GetModel(mf.ModelID); err == nil {
				model = m
			}
			models[mf.ModelID] = model
		}
		item := dto.StorageModelFile{
			DeleteRoot: modelNodeFileDeleteRoot(roots, mf),
			ID:         mf.ID, ModelID: mf.ModelID, Path: mf.Path, State: mf.State, Message: mf.Message,
			Acquisition: mf.Acquisition, SizeBytes: mf.SizeBytes, Downloaded: mf.Downloaded,
			Progress: deployment.TransferProgress(mf.Downloaded, mf.SizeBytes), LastUsedAt: mf.LastUsedAt,
			Cache:         mf.NodeID != 0 && row.Type == proto.StorageNFSCache,
			DeploymentIDs: append([]uint{}, deployments[mf.ID]...),
		}
		if model != nil {
			item.ModelName, item.Source, item.SourceID = model.Name, model.Source, model.SourceID
			if item.ModelName == "" {
				item.ModelName = model.SourceID
			}
		}
		if node != nil {
			item.NodeUUID, item.NodeName = node.UUID, nodeDisplayName(node)
		}
		if n := nodes[mf.WriterNodeID]; n != nil {
			item.WriterNode = nodeDisplayName(n)
		}
		out = append(out, item)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].NodeUUID == "") != (out[j].NodeUUID == "") {
			return out[i].NodeUUID == ""
		}
		if out[i].ModelName != out[j].ModelName {
			return out[i].ModelName < out[j].ModelName
		}
		return out[i].NodeName < out[j].NodeName
	})
	writeJSON(w, http.StatusOK, dto.NewList(out))
}
