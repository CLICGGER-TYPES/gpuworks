package api

import (
	"errors"
	"fmt"
	"net/http"
	"path/filepath"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func modelNodeDeleteRoot(effective store.EffectiveStorage) string {
	root := effective.Path
	if effective.Storage.Type == proto.StorageNFSCache {
		root = effective.CachePath
	}
	if !filepath.IsAbs(root) {
		return ""
	}
	return filepath.Clean(root)
}

// Load configured roots in one batch for rows that need them for confirmation.
func modelNodeDeleteRoots(s *store.Store, files []store.ModelFile, nodeOf func(uint) *store.Node) (map[store.FileRef]string, error) {
	seen := map[uint]bool{}
	var nodes []*store.Node
	for _, file := range files {
		if file.NodeID == 0 || filepath.IsAbs(file.Path) || seen[file.NodeID] {
			continue
		}
		seen[file.NodeID] = true
		if node := nodeOf(file.NodeID); node != nil {
			nodes = append(nodes, node)
		}
	}
	effective, err := s.EffectiveStorages(nodes)
	if err != nil {
		return nil, fmt.Errorf("load storage roots for model file confirmation: %w", err)
	}
	roots := map[store.FileRef]string{}
	for id, storages := range effective {
		for _, storage := range storages {
			roots[store.FileRef{StorageID: storage.Storage.ID, NodeID: id}] = modelNodeDeleteRoot(storage)
		}
	}
	return roots, nil
}

func modelNodeFileDeleteRoot(roots map[store.FileRef]string, file store.ModelFile) string {
	if filepath.IsAbs(file.Path) {
		return ""
	}
	return roots[store.FileRef{StorageID: file.StorageID, NodeID: file.NodeID}]
}

func writeModelFileChanged(w http.ResponseWriter) {
	writeProductError(w, http.StatusConflict, messages.ErrorModelFileChanged, "the model file changed; refresh before deleting", nil)
}

func (a *apiHandlers) modelNodeEvictionParams(storage *store.Storage, node *store.Node, path string) (proto.ModelEvictParams, error) {
	effective, applies, err := a.d.Store.EffectiveStorageForNode(storage, node)
	if err != nil {
		return proto.ModelEvictParams{}, err
	}
	root := modelNodeDeleteRoot(effective)
	if !applies || root == "" {
		return proto.ModelEvictParams{}, store.ErrStateChanged
	}
	if !filepath.IsAbs(path) {
		path, err = proto.JoinWithin(root, path)
		if err != nil {
			return proto.ModelEvictParams{}, store.ErrStateChanged
		}
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return proto.ModelEvictParams{}, store.ErrStateChanged
	}
	return proto.ModelEvictParams{StorageID: storage.ID, StoragePath: filepath.Clean(path), ExpectedRoot: root}, nil
}

func writeModelStorageEvictionCheck(w http.ResponseWriter, r *http.Request, err error) bool {
	if err == nil {
		return true
	}
	var occupied *store.ModelFilePathOccupiedError
	switch {
	case errors.As(err, &occupied), errors.Is(err, store.ErrSharedStorageBoundary), errors.Is(err, store.ErrStateChanged):
		writeErr(w, http.StatusConflict, deployment.ModelFilePathProductError(err))
	case errors.Is(err, store.ErrReferenced):
		writeModelFileReferenced(w, r, err)
	case errors.Is(err, store.ErrCacheDeletionPending):
		writeStoreErr(w, r, err)
	default:
		writeErr(w, http.StatusInternalServerError, err)
	}
	return false
}
