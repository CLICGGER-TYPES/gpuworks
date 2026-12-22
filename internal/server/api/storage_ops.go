package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Storage operations that reach a node: probing a definition, the control
// plane heartbeats on a shared storage, clearing node caches, and the per-node
// disk usage view, plus the platform-wide storage settings.

func (a *apiHandlers) probeStorage(w http.ResponseWriter, r *http.Request) {
	var req dto.StorageProbeRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	// Without a named node the probe runs on any online node: the form has
	// not saved its targets yet. This trial does not establish access from
	// any other node.
	row := &store.Storage{Name: "probe", Type: strings.TrimSpace(req.Type), Path: strings.TrimSpace(req.Path),
		Export: strings.TrimSpace(req.Export), MountOptions: strings.TrimSpace(req.MountOptions), AllNodes: true}
	// A shared storage the form has not given a path yet is tried where a
	// create would mount it.
	if name := strings.TrimSpace(req.Name); row.Path == "" && proto.StorageShared(row.Type) && name != "" {
		row.Path = store.DefaultMountPoint(name)
	}
	if err := validateStorage(row); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := validateSubmittedMountOptions(row); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := a.validateStoragePaths(row, nil); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	result, err := a.probeOnNode(r.Context(), req.NodeUUID, row, []store.StorageNode{{Existing: req.Existing}})
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// probeOnNode runs storage.probe on the named node, or on the first online
// node the storage would apply to.
func (a *apiHandlers) probeOnNode(ctx context.Context, nodeUUID string, row *store.Storage, targets []store.StorageNode) (dto.StorageProbeResult, error) {
	if a.d.CallNode == nil {
		return dto.StorageProbeResult{}, productError(ErrorNodeRPCUnavailable, "node RPC is not configured", nil)
	}
	node, err := a.probeNode(nodeUUID, row, targets)
	if err != nil {
		return dto.StorageProbeResult{}, err
	}
	existing := false
	for _, target := range targets {
		if target.NodeID == node.ID || target.NodeID == 0 {
			existing = existing || target.Existing
		}
	}
	params := proto.StorageProbeParams{Type: row.Type, Path: row.Path, Export: row.Export, MountOptions: row.MountOptions, Existing: existing}
	callCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	raw, err := a.d.CallNode(callCtx, node.UUID, proto.RPCStorageProbe, params)
	if err != nil {
		return dto.StorageProbeResult{}, wrapProductError(ErrorStorageProbeFailed, "probe on "+nodeDisplayName(node)+" failed: "+err.Error(), map[string]any{"node": node.UUID}, err)
	}
	var result proto.StorageProbeResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return dto.StorageProbeResult{}, err
	}
	checkedAt := time.Now().UTC()
	target := row.Path
	// Only a new NFS mount probes the export; existing mounts and directory
	// storage are checked through the configured node path.
	if !existing && (row.Type == proto.StorageNFS || row.Type == proto.StorageNFSCache) {
		target = row.Export
	}
	return dto.StorageProbeResult{
		Target: target, CheckedAt: &checkedAt,
		NodeUUID: node.UUID, NodeName: nodeDisplayName(node), OK: result.OK, Reason: result.Reason,
		Message: result.Message, Output: result.Output, Version: result.Version, Options: result.Options,
		Readable: result.Readable, Writable: result.Writable, TotalBytes: result.TotalBytes, AvailableBytes: result.AvailableBytes,
	}, nil
}

func (a *apiHandlers) probeNode(nodeUUID string, row *store.Storage, targets []store.StorageNode) (*store.Node, error) {
	if uuid := strings.TrimSpace(nodeUUID); uuid != "" {
		node, err := a.d.Store.NodeByUUID(uuid)
		if err != nil {
			return nil, err
		}
		if a.d.Online != nil && !a.d.Online(node.UUID) {
			if a.nodeSessionReconnecting(node.UUID) {
				return nil, messages.NodeSessionReconnectingRefusal(node.UUID)
			}
			return nil, productError(ErrorStorageProbeFailed, "the probe node is offline", map[string]any{"node": uuid})
		}
		return node, nil
	}
	nodes, err := a.d.Store.FleetNodes()
	if err != nil {
		return nil, err
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].ID < nodes[j].ID })
	for i := range nodes {
		node := &nodes[i]
		if a.d.Online != nil && !a.d.Online(node.UUID) {
			continue
		}
		if row.AllNodes || len(targets) == 0 {
			return node, nil
		}
		labels, _ := store.NodeLabels(node.Labels)
		for _, target := range targets {
			if target.NodeID == node.ID {
				return node, nil
			}
			if target.NodeID == 0 && target.LabelKey != "" {
				if value, ok := labels[target.LabelKey]; ok && (target.LabelValue == "" || target.LabelValue == value) {
					return node, nil
				}
			}
		}
	}
	return nil, productError(ErrorStorageProbeFailed, "no online node to probe on", nil)
}

// onlineStorageNodes are the connected nodes a storage is ready on - the ones
// it is writable from when write is set - in node id order: the nodes an
// action on a shared storage can run through (planning.OnlineStorageNodes).
func (a *apiHandlers) onlineStorageNodes(row *store.Storage, write bool) ([]*store.Node, error) {
	return planning.OnlineStorageNodes(a.d.Store, a.d.Online, row, write)
}

// pickStorageNode is planning.PickStorageNode over the connected nodes.
func (a *apiHandlers) pickStorageNode(row *store.Storage, write bool, accept func(*store.Node) bool) (*store.Node, error) {
	return planning.PickStorageNode(a.d.Store, a.d.Online, row, write, accept)
}

// storagePeers is the control planes sharing a storage, over the store and
// the connected agents.
func (a *apiHandlers) storagePeers() *deployment.StoragePeers {
	return deployment.NewStoragePeers(a.d.Store, a.d.Online, a.d.CallNode)
}

// storageControlPlanes answers GET /storages/{id}/control-planes
// (deployment.StoragePeers); a storage that is not shared has none.
func (a *apiHandlers) storageControlPlanes(w http.ResponseWriter, r *http.Request) {
	row, err := a.d.Store.StorageByID(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeStoreErr(w, r, err)
		return
	}
	if !proto.StorageShared(row.Type) {
		writeJSON(w, http.StatusOK, dto.NewList([]dto.StorageControlPlane{}))
		return
	}
	peers, err := a.storagePeers().Refresh(r.Context(), row)
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto.NewList(peers))
}

func (a *apiHandlers) getStorageSettings(w http.ResponseWriter, r *http.Request) {
	identity, err := a.d.Store.EnsureControlPlaneIdentity()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	defaults := store.DefaultStorageDirs()
	writeJSON(w, http.StatusOK, dto.StorageSettings{ControlPlaneID: identity.ID, ControlPlaneName: identity.Name,
		ReserveFreeBytes: a.d.Store.StoragePolicy().ReserveFreeBytes,
		Defaults:         dto.StorageDefaults{LocalPath: defaults.LocalPath, MountRoot: defaults.MountRoot, CacheRoot: defaults.CacheRoot}})
}

func (a *apiHandlers) patchStorageSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ControlPlaneName *string `json:"control_plane_name"`
		ReserveFreeBytes *int64  `json:"reserve_free_bytes"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.ControlPlaneName != nil {
		if !validateName(w, *req.ControlPlaneName) {
			return
		}
		if _, err := a.d.Store.SetControlPlaneName(*req.ControlPlaneName); err != nil {
			writeProductError(w, http.StatusBadRequest, ErrorStorageNameInvalid, err.Error(), nil)
			return
		}
	}
	if req.ReserveFreeBytes != nil {
		policy := a.d.Store.StoragePolicy()
		policy.ReserveFreeBytes = *req.ReserveFreeBytes
		if err := a.d.Store.SetStoragePolicy(policy); err != nil {
			writeProductError(w, http.StatusBadRequest, ErrorFieldInvalid, err.Error(), map[string]any{"field": "reserve_free_bytes", "detail": err.Error()})
			return
		}
	}
	a.getStorageSettings(w, r)
}

// clearStorageCache answers DELETE /storages/{id}/cache
// (deployment.StorageCacheClearer).
func (a *apiHandlers) clearStorageCache(w http.ResponseWriter, r *http.Request) {
	clearer := deployment.NewStorageCacheClearer(a.d.Store, a.d.Online, a.d.CallNode)
	cleared, err := clearer.Clear(r.Context(), parseUint(chi.URLParam(r, "id")), strings.TrimSpace(r.URL.Query().Get("node_uuid")))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	failures := make([]map[string]string, 0, len(cleared.Failures))
	for _, f := range cleared.Failures {
		failures = append(failures, map[string]string{"node_uuid": f.NodeUUID, "node_name": f.NodeName, "message": f.Message})
	}
	body := map[string]any{"removed": cleared.Removed, "freed_bytes": cleared.FreedBytes, "failed": failures}
	if len(failures) == 0 {
		writeJSON(w, http.StatusOK, body)
		return
	}
	// A failed clear is a product error too, so a client shows why. The body
	// keeps the counts and the per-file failures it always returned; the
	// error counts nodes, since one node can fail on several files.
	first, failedNodes := cleared.Failures[0], cleared.FailedNodes()
	params := map[string]any{"failed": failedNodes, "node": first.NodeName}
	body["code"] = messages.ErrorStorageCacheClearFailed
	body["error"] = fmt.Sprintf("cache could not be cleared on %d node(s); first %s: %s", failedNodes, first.NodeName, first.Message)
	body["params"] = params
	w.Header().Set(usageErrorHeader, messages.ErrorStorageCacheClearFailed)
	noteProductError(w, messages.ErrorStorageCacheClearFailed, params)
	writeJSON(w, http.StatusConflict, body)
}

// storageUsage combines control-plane managed bytes with each node's statfs
// snapshot of its models disk. A shared storage is one row of its own and is
// not counted on any node.
func (a *apiHandlers) storageUsage(w http.ResponseWriter, r *http.Request) {
	nodes, err := a.d.Store.FleetNodes()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	modelBytesByNode, imageBytesByNode, err := a.d.Store.NodeDiskUsage()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	out := make([]dto.StorageNodeUsage, 0, len(nodes))
	for i := range nodes {
		node := &nodes[i]
		modelBytes, imageBytes := modelBytesByNode[node.ID], imageBytesByNode[node.ID]
		var paths []proto.PathUsage
		_ = json.Unmarshal([]byte(node.PathUsage), &paths)
		total, available := modelsDiskUsage(paths)
		used := max(total-available, 0)
		other := max(used-modelBytes-imageBytes, 0)
		managed := make([]dto.ManagedPathUsage, 0, len(paths))
		for _, p := range paths {
			managed = append(managed, dto.ManagedPathUsage{Kind: p.Kind, StorageID: p.StorageID, Path: p.Path, TotalBytes: p.TotalBytes, AvailableBytes: p.AvailableBytes})
		}
		out = append(out, dto.StorageNodeUsage{NodeUUID: node.UUID, Hostname: node.Hostname, CapacityKnown: total > 0, ObservedAt: node.PathUsageObservedAt, TotalBytes: total, AvailableBytes: available, UsedBytes: used, ModelBytes: modelBytes, ImageBytes: imageBytes, OtherBytes: other, PathUsage: managed})
	}
	writeJSON(w, http.StatusOK, dto.NewList(out))
}

// modelsDiskUsage is the node's models disk: the models entry an agent
// reports. It never falls through to the docker data root, which is a
// different filesystem on most nodes.
func modelsDiskUsage(paths []proto.PathUsage) (int64, int64) {
	for _, p := range paths {
		if p.Kind == "models" && p.TotalBytes > 0 {
			return p.TotalBytes, p.AvailableBytes
		}
	}
	return 0, 0
}

func storageRefFromQuery(r *http.Request) uint {
	return parseUint(r.URL.Query().Get("storage_id"))
}
