package api

import (
	"net/http"
	"net/url"
	"path/filepath"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func hasCacheDisposition(q url.Values) bool {
	return q.Has("cache_disposition") || q.Has("cache_file_id") || q.Has("cache_path") || q.Has("cache_removal_id") || q.Has("cache_evidence")
}

// The removal ID, owner and absolute target distinguish a durable node file
// removal from a transfer or the ordinary cache maintenance queue.
func hasNodeFileRemoval(file *store.ModelFile) bool {
	return file != nil && file.NodeID != 0 && file.State == proto.MFDeleting && file.TransferID != "" &&
		file.RemovalNodeID == file.NodeID && file.RemovalMount != "" && filepath.IsAbs(file.Path)
}

func (a *apiHandlers) recoverRetiredNodeCache(r *http.Request, storage *store.Storage, writer *store.Node, cache *store.ModelFile) error {
	if (storage.Type != proto.StorageNFSCache && storage.Type != proto.StorageLocal) || !hasNodeFileRemoval(cache) ||
		r.URL.Query().Get("retired_node") != writer.UUID || a.d.Online == nil || a.d.Online(writer.UUID) {
		return store.ErrStateChanged
	}
	return a.attestRetiredCache(r, storage, writer, nil, cache)
}

// Only the original delete workflow creates cache eviction intents. Recovery
// may resume a committed intent or accept an administrator's separate
// attestation for the fenced writer's own disk.
func (a *apiHandlers) recoverRemovalCaches(r *http.Request, storage *store.Storage, shared *store.ModelFile, files []store.ModelFile, writer *store.Node, retired bool) error {
	dispose := hasCacheDisposition(r.URL.Query())
	var retiredCache *store.ModelFile
	var pending []store.ModelFile
	for i := range files {
		f := &files[i]
		if f.NodeID == 0 {
			continue
		}
		started := hasNodeFileRemoval(f)
		if retired && f.NodeID == writer.ID {
			paused := f.State == proto.MFAbsent && f.Acquisition == proto.ModelAcquireCopy && f.TransferID != "" && filepath.IsAbs(f.Path)
			if !started && !paused && f.State != proto.MFPresent {
				return store.ErrStateChanged
			}
			retiredCache = f
			continue
		}
		if !started {
			node, err := a.d.Store.NodeByID(f.NodeID)
			if err != nil {
				return err
			}
			return productError(messages.ErrorCacheRemovalNotStarted, "Review and explicitly delete this node copy before continuing removal", map[string]any{"node": node.UUID, "file_id": f.ID, "path": f.Path})
		}
		pending = append(pending, *f)
	}
	if dispose && retiredCache == nil {
		return store.ErrStateChanged
	}
	var caches []modelCacheEviction
	if len(pending) != 0 {
		var err error
		caches, err = a.prepareSharedCacheEvictions(storage, pending)
		if err != nil {
			return err
		}
	}
	if retiredCache != nil {
		if err := a.attestRetiredCache(r, storage, writer, shared, retiredCache); err != nil {
			return err
		}
	}
	if len(pending) == 0 {
		return nil
	}
	return a.evictSharedModelCaches(r.Context(), storage, caches)
}

func (a *apiHandlers) attestRetiredCache(r *http.Request, storage *store.Storage, writer *store.Node, shared, cache *store.ModelFile) error {
	// A committed intent already holds the absolute location on the retired
	// disk. Its verification does not depend on today's cache configuration.
	path := cache.Path
	if !filepath.IsAbs(path) {
		target, err := a.modelNodeEvictionParams(storage, writer, path)
		if err != nil {
			return err
		}
		path = target.StoragePath
	}
	stagedPath := ""
	if cache.State == proto.MFDeleting {
		stagedPath = filepath.Join(filepath.Dir(path), ".gpuworks-evictions", proto.EvictionReceiptName(path, cache.TransferID), "data")
	}
	q := r.URL.Query()
	if !hasCacheDisposition(q) {
		params := map[string]any{"node": writer.UUID, "file_id": cache.ID, "path": path, "cache_removal_id": cache.TransferID}
		if stagedPath != "" {
			params["staged_path"] = stagedPath
		}
		return productError(messages.ErrorRetiredCacheUnverified, "The fenced node's storage copy requires independent verification", params)
	}
	evidence := strings.TrimSpace(q.Get("cache_evidence"))
	if evidence == "" || len(evidence) > 256 || q.Get("cache_disposition") != "verified_absent" ||
		parseUint(q.Get("cache_file_id")) != cache.ID || q.Get("cache_path") != path ||
		!q.Has("cache_removal_id") || q.Get("cache_removal_id") != cache.TransferID || a.d.Online == nil || a.d.Online(writer.UUID) {
		return store.ErrStateChanged
	}

	claims, ok := a.claimsFromRequest(r)
	if !ok {
		return store.ErrStateChanged
	}
	return a.d.Store.RecordRetiredCacheDisposition(storage, shared, cache, store.RetiredCacheDisposition{
		ActorID: claims.UserID, Actor: claims.Username, NodeUUID: writer.UUID,
		Path: path, StagedPath: stagedPath, Evidence: evidence,
	})
}
