package api

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func (a *apiHandlers) checkModelStorageRevision(storage *store.Storage) error {
	current, err := a.d.Store.StorageByID(storage.ID)
	if err != nil {
		return err
	}
	if !current.UpdatedAt.Equal(storage.UpdatedAt) {
		return store.ErrStateChanged
	}
	return nil
}

type modelCacheEviction struct {
	file   store.ModelFile
	node   *store.Node
	params proto.ModelEvictParams
}

// Resolve every target and check its protocol before withdrawing the shared
// file or any cache. The resulting bindings also fence changes to the roots.
func (a *apiHandlers) prepareSharedCacheEvictions(storage *store.Storage, files []store.ModelFile) ([]modelCacheEviction, error) {
	if a.d.CallNode == nil {
		return nil, productError(ErrorNodeRPCUnavailable, "node RPC is not configured", nil)
	}
	var caches []modelCacheEviction
	for _, file := range files {
		if file.NodeID == 0 {
			continue
		}
		cache := modelCacheEviction{file: file}
		if file.Path != "" {
			node, err := a.d.Store.NodeByID(file.NodeID)
			if err != nil {
				return nil, err
			}
			if err := a.checkNodeFileRemovalMutation(node.UUID, file.State != proto.MFDeleting); err != nil {
				return nil, err
			}
			cache.node = node
			cache.params, err = a.modelNodeEvictionParams(storage, node, file.Path)
			if err != nil {
				return nil, err
			}
		}
		caches = append(caches, cache)
	}
	return caches, nil
}

func (a *apiHandlers) evictSharedModelCaches(ctx context.Context, storage *store.Storage, caches []modelCacheEviction) error {
	var bindings []store.CacheEvictionPath
	for _, cache := range caches {
		if cache.node != nil && !filepath.IsAbs(cache.file.Path) {
			bindings = append(bindings, store.CacheEvictionPath{File: cache.file, Absolute: cache.params.StoragePath})
		}
	}
	if err := a.d.Store.BindCacheEvictionPaths(storage, bindings); err != nil {
		return err
	}
	for _, cache := range caches {
		if err := a.checkModelStorageRevision(storage); err != nil {
			return err
		}
		if cache.node != nil {
			if err := a.evictModelCache(ctx, storage, cache); err != nil {
				return err
			}
			continue
		}
		if err := a.d.Store.DeleteModelFileRow(cache.file.ID); err != nil {
			return err
		}
	}
	return nil
}

func (a *apiHandlers) evictModelCache(ctx context.Context, storage *store.Storage, cache modelCacheEviction) error {
	node, err := a.d.Store.NodeByID(cache.file.NodeID)
	if errors.Is(err, store.ErrNotFound) {
		return store.ErrStateChanged
	}
	if err != nil {
		return err
	}
	current, err := a.modelNodeEvictionParams(storage, node, cache.file.Path)
	if err != nil {
		return err
	}
	if node.UUID != cache.node.UUID || current != cache.params {
		return store.ErrStateChanged
	}
	// Whole-storage removal froze any legacy path before this loop.
	if !filepath.IsAbs(cache.file.Path) {
		cache.file.Path = cache.params.StoragePath
	}
	return a.removeNodeStorageCopy(ctx, storage, &cache.file, node, cache.params, proto.NodeFileRemovalObservation{})
}

func (a *apiHandlers) checkNodeFileRemovalCapabilities(node string, required ...string) error {
	if a.d.Online != nil && !a.d.Online(node) {
		return productError(ErrorNodeOffline, "node is offline", map[string]any{"node": node})
	}
	var caps []string
	if a.d.NodeCaps != nil {
		caps = a.d.NodeCaps(node)
	}
	for _, capability := range required {
		if !slices.Contains(caps, capability) {
			return productError(messages.ErrorAgentUpgradeRequired, "upgrade the agent on this node to confirm storage file removal", map[string]any{"node": node})
		}
	}
	return nil
}

// A new operation needs preparation before canceling a transfer or creating
// an intent. A pending operation already carries the preparation result.
func (a *apiHandlers) checkNodeFileRemovalMutation(node string, preparing bool) error {
	if preparing {
		return a.checkNodeFileRemovalCapabilities(node, proto.CapNodeFileRemovalPrepare, proto.CapNodeFileRemovalBoundRetry)
	}
	return a.checkNodeFileRemovalCapabilities(node, proto.CapNodeFileRemovalBoundRetry)
}

func (a *apiHandlers) observeNodeStorageCopy(ctx context.Context, uuid string, params proto.ModelEvictParams) (proto.NodeFileRemovalObservation, error) {
	if err := a.checkNodeFileRemovalMutation(uuid, true); err != nil {
		return proto.NodeFileRemovalObservation{}, err
	}
	raw, err := a.d.CallNode(ctx, uuid, proto.RPCNodeFileRemovalPrepare, params)
	if errors.Is(err, proto.ErrRPCUnknownMethod) {
		return proto.NodeFileRemovalObservation{}, messages.WrapProductError(messages.ErrorAgentUpgradeRequired, "upgrade the agent on this node to confirm storage file removal", map[string]any{"node": uuid}, err)
	}
	if err != nil {
		return proto.NodeFileRemovalObservation{}, err
	}
	var observed proto.NodeFileRemovalObservation
	if json.Unmarshal(raw, &observed) != nil || len(observed.Identity) != 64 {
		return proto.NodeFileRemovalObservation{}, errors.New("node did not identify the storage copy")
	}
	if observed.Mount == "" || (params.ObserveStandalone && observed.Directory == "") {
		return proto.NodeFileRemovalObservation{}, productError(messages.ErrorAgentUpgradeRequired, "upgrade the agent to identify the storage mount and directory", map[string]any{"node": uuid})
	}
	return observed, nil
}

func (a *apiHandlers) removeNodeStorageCopy(ctx context.Context, storage *store.Storage, file *store.ModelFile, node *store.Node, params proto.ModelEvictParams, observation proto.NodeFileRemovalObservation) error {
	if err := a.checkNodeFileRemovalMutation(node.UUID, file.State != proto.MFDeleting); err != nil {
		return err
	}
	token := file.TransferID
	configuration := proto.StorageRemovalMount(storage.Type, params.ExpectedRoot, "", false)
	binding := file.RemovalMount
	if file.State != proto.MFDeleting {
		if observation.Identity == "" {
			var err error
			observation, err = a.observeNodeStorageCopy(ctx, node.UUID, params)
			if err != nil {
				return err
			}
		}
		var err error
		token, err = proto.NewNodeFileRemovalID(observation.Mount)
		if err != nil {
			return err
		}
		binding = observation.Identity
	}
	if len(binding) != 64 {
		return store.ErrStateChanged
	}
	// Preview intents saved only the configuration hash. They can confirm
	// an existing receipt, but cannot authorize a first detach.
	bound := binding != configuration
	pending, err := a.d.Store.BeginNodeFileRemoval(storage, file, binding, token, params.StoragePath)
	if err != nil {
		return err
	}
	request := proto.ConfirmedNodeFileRemovalParams{
		StorageCacheEvictParams: proto.StorageCacheEvictParams{ModelEvictParams: params, EvictionID: pending.TransferID},
		RequireStandalone:       operatorDirectory(file), ReceiptOnly: !bound,
	}
	if bound {
		request.Identity = binding
	}
	return a.confirmNodeStorageCopy(ctx, node, pending, request.StoragePath, proto.RPCNodeFileRemoveConfirmed, request)
}

func (a *apiHandlers) verifyNodeStorageCopy(ctx context.Context, file *store.ModelFile, node *store.Node, params proto.ModelEvictParams) error {
	if proto.NodeFileRemovalMount(file.TransferID) == "" {
		return productError(proto.ErrorModelFileChanged, "this operation has no original mount witness, so absence cannot confirm it", map[string]any{"path": file.Path, "removal_id": file.TransferID})
	}
	if err := a.checkNodeFileRemovalCapabilities(node.UUID, proto.CapNodeFileRemovalMount); err != nil {
		return err
	}
	request := proto.StorageCacheEvictParams{ModelEvictParams: params, EvictionID: file.TransferID}
	return a.confirmNodeStorageCopy(ctx, node, file, params.StoragePath, proto.RPCNodeFileRemovalVerify, request)
}

func (a *apiHandlers) confirmNodeStorageCopy(ctx context.Context, node *store.Node, pending *store.ModelFile, path, method string, request any) error {
	raw, err := a.d.CallNode(ctx, node.UUID, method, request)
	if errors.Is(err, proto.ErrRPCUnknownMethod) {
		return messages.WrapProductError(messages.ErrorAgentUpgradeRequired, "upgrade the agent to confirm storage file removal", map[string]any{"node": node.UUID}, err)
	}
	if err != nil {
		var changed *proto.RPCError
		if errors.As(err, &changed) && changed.Code == proto.ErrorModelFileChanged {
			params := map[string]any{"path": path, "removal_id": pending.TransferID}
			for key, value := range changed.Params {
				params[key] = value
			}
			return &proto.RPCError{Code: changed.Code, Message: changed.Message, Params: params}
		}
		return err
	}
	var result proto.CacheEvictResult
	if json.Unmarshal(raw, &result) != nil || !result.Removed || result.Path != path || result.EvictionID != pending.TransferID {
		return errors.New("node did not confirm removal of the storage copy")
	}
	return a.d.Store.CompleteCacheDeletion(pending)
}
