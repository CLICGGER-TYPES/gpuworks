package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func (a *apiHandlers) sharedModelRemovalNode(storage *store.Storage, file *store.ModelFile) (*store.Node, error) {
	if a.d.CallNode == nil {
		return nil, productError(ErrorNodeRPCUnavailable, "node RPC is not configured", nil)
	}
	node, err := a.pickStorageNode(storage, true, func(node *store.Node) bool {
		if a.d.NodeCaps == nil {
			return false
		}
		caps := a.d.NodeCaps(node.UUID)
		return (file.RemovalNodeID == 0 || file.RemovalNodeID == node.ID) &&
			slices.Contains(caps, proto.CapStorageRemoveConfirmed) &&
			(file.State == proto.MFDeleting || slices.Contains(caps, proto.CapStorageRemovalTarget))
	})
	if err != nil && file.RemovalNodeID != 0 {
		return nil, a.pendingRemovalError(file)
	}
	return node, err
}

func (a *apiHandlers) pendingRemovalError(file *store.ModelFile) error {
	node, err := a.d.Store.NodeByID(file.RemovalNodeID)
	if err != nil {
		return err
	}
	params := map[string]any{"node": node.UUID, "removal_id": file.TransferID, "path": file.Path}
	target, err := a.legacyRemovalTarget(file, node)
	if err != nil {
		return err
	}
	if target != "" {
		params["verification_directory"] = filepath.Join(filepath.Dir(file.Path), ".gpuworks-evictions", proto.EvictionReceiptName(target, file.TransferID))
	}
	return productError(messages.ErrorStorageRemovalPending,
		fmt.Sprintf("Waiting for node %s to confirm removal %s", node.UUID, file.TransferID), params)
}

// Older removal intents stored the configuration hash and the writer's
// absolute path was the input to the journal name. The pending row fences
// configuration edits, so that path can still be derived.
func (a *apiHandlers) legacyRemovalTarget(file *store.ModelFile, node *store.Node) (string, error) {
	storage, err := a.d.Store.StorageByID(file.StorageID)
	if err != nil {
		return "", err
	}
	eff, applies, err := a.d.Store.EffectiveStorageForNode(storage, node)
	if err != nil {
		return "", err
	}
	if !applies {
		return "", store.ErrStateChanged
	}
	if file.RemovalMount != proto.StorageRemovalMount(storage.Type, eff.Path, storage.Export, eff.Existing) {
		return "", nil
	}
	return proto.JoinWithin(eff.Path, file.Path)
}

func (a *apiHandlers) removeSharedModel(ctx context.Context, storage *store.Storage, row *store.ModelFile, node *store.Node, files []store.ModelFile, removal *dirRemoval) error {
	if strings.HasPrefix(filepath.Clean(row.Path), proto.StorageMetaDir) {
		return store.ErrStateChanged
	}
	var caches []modelCacheEviction
	var err error
	if storage.Type == proto.StorageNFSCache {
		caches, err = a.prepareSharedCacheEvictions(storage, files)
		if err != nil {
			return err
		}
	}

	p := proto.ConfirmedStorageRemoveParams{StorageRemoveParams: proto.StorageRemoveParams{StorageID: storage.ID, RelPath: row.Path}, Mount: row.RemovalMount, RemovalID: row.TransferID}
	var config, target string
	if row.State == proto.MFDeleting {
		eff, applies, err := a.d.Store.EffectiveStorageForNode(storage, node)
		if err != nil {
			return err
		}
		if !applies || !filepath.IsAbs(eff.Path) {
			return store.ErrStateChanged
		}
		target, err = proto.JoinWithin(eff.Path, row.Path)
		if err != nil {
			return store.ErrStateChanged
		}
		config = proto.StorageRemovalMount(storage.Type, eff.Path, storage.Export, eff.Existing)
	} else {
		node, p, *removal, err = a.prepareSharedModelRemoval(ctx, storage, row, node, p)
		if err != nil {
			return err
		}
		if *removal != removeDir {
			if storage.Type == proto.StorageNFSCache {
				if err := a.evictSharedModelCaches(ctx, storage, caches); err != nil {
					return err
				}
			}
			if err := a.checkModelStorageRevision(storage); err != nil {
				return err
			}
			return a.d.Store.DeleteModelFileRow(row.ID)
		}
	}
	pending, err := a.d.Store.BeginStorageFileRemoval(storage, row, node.ID, p.Mount, p.RemovalID)
	if err != nil {
		return err
	}
	if storage.Type == proto.StorageNFSCache {
		if err := a.evictSharedModelCaches(ctx, storage, caches); err != nil {
			return err
		}
	}
	if err := a.checkModelStorageRevision(storage); err != nil {
		return err
	}
	// Pre-upgrade rows have only the configuration hash. Never send them to
	// a writer that might accept its local receipt on a replacement share.
	if row.State == proto.MFDeleting && p.Mount == config {
		p.LegacyTarget = target
	} else if slices.Contains(a.d.NodeCaps(node.UUID), proto.CapStorageRemovalTarget) {
		err = a.confirmRemoval(ctx, node, pending, p, proto.RPCStorageRemoveTarget)
		if !errors.Is(err, &proto.RPCError{Code: proto.ErrorModelFileChanged}) || row.State != proto.MFDeleting {
			return err
		}
	}
	// The share may have been remounted since removal. Verify the original
	// witness and absence of live and staged data without replaying the delete.
	err = a.confirmRemoval(ctx, node, pending, p, proto.RPCStorageRemovalVerify)
	if p.LegacyTarget != "" && errors.Is(err, &proto.RPCError{Code: proto.ErrorModelFileChanged}) {
		return a.pendingRemovalError(pending)
	}
	return err
}

// An imported directory has to be inspected through the same writer and
// observed mount that will perform the deletion. Try the next compatible
// writer only during preflight, before recording or issuing a deletion.
func (a *apiHandlers) prepareSharedModelRemoval(ctx context.Context, storage *store.Storage, row *store.ModelFile, node *store.Node, p proto.ConfirmedStorageRemoveParams) (*store.Node, proto.ConfirmedStorageRemoveParams, dirRemoval, error) {
	writers := []*store.Node{node}
	inspect := operatorDirectory(row)
	if inspect {
		var err error
		writers, err = a.onlineStorageNodes(storage, true)
		if err != nil {
			return nil, p, keepDir, err
		}
	}
	var refusal error
	for _, writer := range writers {
		if a.d.NodeCaps == nil || !slices.Contains(a.d.NodeCaps(writer.UUID), proto.CapStorageRemovalTarget) {
			continue
		}
		effective, applies, err := a.d.Store.EffectiveStorageForNode(storage, writer)
		if err != nil {
			return nil, p, keepDir, err
		}
		if !applies || !filepath.IsAbs(effective.Path) {
			return nil, p, keepDir, store.ErrStateChanged
		}
		var host string
		if inspect {
			state, err := a.d.Store.StorageNodeStateFor(storage.ID, writer.ID)
			if err != nil {
				return nil, p, keepDir, err
			}
			var ok bool
			host, ok = store.SharedHostPath(state.Path, row.Path)
			if !ok || filepath.Clean(state.Path) != filepath.Clean(effective.Path) {
				refusal = productError(ErrorStorageUnavailableOnNode, "cannot resolve the model directory on the storage's write node", map[string]any{"storage": storage.Name, "node": writer.UUID})
				continue
			}
		}
		p.Mount = proto.StorageRemovalMount(storage.Type, effective.Path, storage.Export, effective.Existing)
		p.RemovalID = auth.NewUUID()
		p.RequireStandalone = inspect
		probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		raw, err := a.d.CallNode(probeCtx, writer.UUID, proto.RPCStorageRemovalPrepare, p)
		cancel()
		if err != nil {
			return nil, p, keepDir, err
		}
		var observed proto.StorageRemovalObservation
		if json.Unmarshal(raw, &observed) != nil || len(observed.Mount) != 64 || observed.Mount == p.Mount || observed.RemovalID != p.RemovalID {
			return nil, p, keepDir, fmt.Errorf("node did not identify the selected shared mount")
		}
		p.Mount = observed.Mount
		p.RequireStandalone = false // The writer persisted it in the preparation.
		if !inspect {
			return writer, p, removeDir, nil
		}
		removal, err := a.operatorDirRemoval(ctx, writer.UUID, host, storage.ID, false)
		if errors.Is(err, proto.ErrRPCUnknownMethod) {
			refusal = err
			continue
		}
		return writer, p, removal, err
	}
	if refusal == nil {
		refusal = productError(ErrorStorageNotWritable, "no online node can confirm removal on this storage", nil)
	}
	return nil, p, keepDir, refusal
}

func (a *apiHandlers) confirmRemoval(ctx context.Context, node *store.Node, pending *store.ModelFile, p proto.ConfirmedStorageRemoveParams, method string) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	raw, err := a.d.CallNode(ctx, node.UUID, method, p)
	if method == proto.RPCStorageRemoveTarget && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, proto.ErrRPCUnknownMethod)) {
		return a.pendingRemovalError(pending)
	}
	if err != nil {
		return err
	}
	var result proto.ConfirmedStorageRemoveResult
	if json.Unmarshal(raw, &result) != nil || result.RemovalID != pending.TransferID || result.Removed != filepath.Clean(pending.Path) {
		return fmt.Errorf("node did not confirm the shared model removal")
	}
	return a.d.Store.CompleteCacheDeletion(pending)
}

// A ready reader can verify the existing intent on the original writer.
// Using a different reader requires explicit retirement of that writer.
func (a *apiHandlers) verifyPendingModelRemoval(w http.ResponseWriter, r *http.Request, storage *store.Storage, initial *store.ModelFile, retired bool) {
	ref := store.FileRef{ModelID: initial.ModelID, StorageID: storage.ID}
	release, err := a.d.Store.ReserveModelFileDeletion(ref)
	if err != nil {
		writeStoreErr(w, r, err)
		return
	}
	defer release()
	files, err := a.d.Store.ModelFilesForStorageEviction(ref.ModelID, storage.ID)
	if !writeModelStorageEvictionCheck(w, r, err) {
		return
	}
	var file *store.ModelFile
	for i := range files {
		if files[i].NodeID == 0 {
			file = &files[i]
			break
		}
	}
	if file == nil || file.ID != initial.ID || file.State != proto.MFDeleting || file.TransferID == "" || file.TransferID != initial.TransferID ||
		(retired && file.TransferID != r.URL.Query().Get("removal_id")) {
		writeModelFileChanged(w)
		return
	}
	original, err := a.d.Store.NodeByID(file.RemovalNodeID)
	if err != nil {
		writeStoreErr(w, r, err)
		return
	}
	if retired && (original.UUID != r.URL.Query().Get("retired_node") || a.d.Online == nil || a.d.Online(original.UUID)) {
		writeErr(w, http.StatusConflict, a.pendingRemovalError(file))
		return
	}
	peer, err := a.pickStorageNode(storage, false, func(n *store.Node) bool {
		return (n.ID != original.ID) == retired && a.d.NodeCaps != nil && slices.Contains(a.d.NodeCaps(n.UUID), proto.CapStorageRemoveConfirmed)
	})
	if err != nil || a.d.CallNode == nil {
		writeErr(w, http.StatusConflict, a.pendingRemovalError(file))
		return
	}
	if err := a.recoverRemovalCaches(r, storage, file, files, original, retired); err != nil {
		writeSharedModelRemovalError(w, r, err)
		return
	}
	if err := a.checkModelStorageRevision(storage); err != nil {
		writeSharedModelRemovalError(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	p := proto.ConfirmedStorageRemoveParams{StorageRemoveParams: proto.StorageRemoveParams{StorageID: storage.ID, RelPath: file.Path}, Mount: file.RemovalMount, RemovalID: file.TransferID}
	p.LegacyTarget, err = a.legacyRemovalTarget(file, original)
	if err != nil {
		writeStoreErr(w, r, err)
		return
	}
	if err := a.confirmRemoval(ctx, peer, file, p, proto.RPCStorageRemovalVerify); err != nil {
		if p.LegacyTarget != "" && errors.Is(err, &proto.RPCError{Code: proto.ErrorModelFileChanged}) {
			err = a.pendingRemovalError(file)
		}
		writeSharedModelRemovalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, dto.StorageModelDeleted{Deleted: file.Path, SizeBytes: file.SizeBytes})
}
