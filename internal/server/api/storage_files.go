package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Storage files (ADR 0053; contract in
// artifacts/work/2026-10-21-apps/storage-files-contract.md): the whole storage
// can be browsed and downloaded, only the regions proto.StorageRelWritable
// names can be changed. The server picks the node and checks everything it can
// before any byte moves; the agent resolves paths and touches the filesystem.

// storageFilesRPCTimeout bounds one metadata RPC. The agent runs it under its
// own storage watchdog, so this only catches a node that stops answering.
const storageFilesRPCTimeout = 30 * time.Second

// storageFilesTarget is a resolved storage-files request: the storage, the node
// that serves it, and whether that node can write the storage now.
type storageFilesTarget struct {
	storage  *store.Storage
	node     *store.Node
	writable bool
}

// storageFilesError is a refusal with its HTTP status.
type storageFilesError struct {
	status int
	err    error
}

func (e *storageFilesError) Error() string { return e.err.Error() }
func (e *storageFilesError) Unwrap() error { return e.err }

func storageFilesRefusal(status int, code, fallback string, params map[string]any) error {
	return &storageFilesError{status: status, err: productError(code, fallback, params)}
}

// storageFilesUnavailable refuses an operation before anything was sent to
// the node: a 503 refusal (ADR 0147 decision 2), retryable after retry when
// the state ends by itself (zero: someone has to act).
func storageFilesUnavailable(code, fallback string, params map[string]any, retry time.Duration) error {
	if retry > 0 {
		return &storageFilesError{status: http.StatusServiceUnavailable, err: messages.Retryable(code, retry, params, fallback)}
	}
	return &storageFilesError{status: http.StatusServiceUnavailable, err: messages.Persistent(code, params, fallback)}
}

// storageFileDataLaneRetry is how long a transfer waits for the node's data
// lane to attach again (ADR 0147 decision 3 A).
const storageFileDataLaneRetry = 2 * time.Second

// storageFileSharedWaitBudget bounds the combined wait across candidate nodes
// of a shared storage transfer (matching hub.dataLaneReattachWait, ADR 0024).
const storageFileSharedWaitBudget = 5 * time.Second

// isDataLaneUnavailable reports whether err represents a retryable data-lane
// or reconnecting-session unavailability (tunnelerr.ErrDataLaneUnavailable)
// without importing tunnelerr or parsing error text.
func isDataLaneUnavailable(err error) bool {
	var unavailable interface{ DataLaneUnavailable() bool }
	return errors.As(err, &unavailable) && unavailable.DataLaneUnavailable()
}

func storageFilesDataLaneUnavailable(node *store.Node) error {
	name := nodeDisplayName(node)
	return &storageFilesError{
		status: http.StatusServiceUnavailable,
		err: messages.Retryable(
			ErrorStorageFileDataLaneUnavailable,
			storageFileDataLaneRetry,
			map[string]any{"node": name},
			"node "+name+" has no data connection for a transfer now; retry shortly",
		).Because("data_lane_unavailable"),
	}
}

// writeStorageFilesErr answers err with its own status when it carries one.
func writeStorageFilesErr(w http.ResponseWriter, r *http.Request, err error) {
	var refusal *storageFilesError
	if errors.As(err, &refusal) {
		writeErr(w, refusal.status, refusal.err)
		return
	}
	writeStoreErr(w, r, err)
}

// storageFilesNeed is what an operation needs from the node.
type storageFilesNeed struct {
	write  bool // the node must be able to write the storage
	stream bool // the data lane must be attached (upload, download)
}

// cleanStorageFilePath normalises a client path, or refuses it.
func cleanStorageFilePath(raw string) (string, error) {
	clean, err := proto.CleanStorageRel(raw)
	if err != nil {
		return "", storageFilesRefusal(http.StatusBadRequest, ErrorStorageFilePathInvalid, err.Error(), nil)
	}
	return clean, nil
}

// writableStorageFilePath is cleanStorageFilePath for a path an operation
// creates, moves or removes: it must lie inside a writable region.
func writableStorageFilePath(raw string) (string, error) {
	clean, err := cleanStorageFilePath(raw)
	if err != nil {
		return "", err
	}
	if !proto.StorageRelWritable(clean) {
		return "", storageFilesRefusal(http.StatusForbidden, ErrorStorageFileRegionReadonly,
			"only entries inside files/ and .gpuworks/apps/ can be changed", nil)
	}
	return clean, nil
}

// storageFilesTargetFor loads the storage named in the URL and the node that
// will serve the request: the named one, which must have the storage ready
// (and writable for a write), or for a shared storage the first fitting node
// whose data lane is attached. Every refusal here precedes reading a body.
func (a *apiHandlers) storageFilesTargetFor(r *http.Request, nodeUUID string, need storageFilesNeed) (*storageFilesTarget, error) {
	storage, err := a.d.Store.StorageByID(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		return nil, err
	}
	if need.write {
		if err := a.d.Store.StorageAcceptsWrites(storage); err != nil {
			if errors.Is(err, store.ErrStorageDisabled) {
				return nil, storageFilesRefusal(http.StatusConflict, ErrorStorageDisabled, "storage "+storage.Name+" is read-only (disabled)", map[string]any{"storage": storage.Name})
			}
			if errors.Is(err, store.ErrStorageNotWritable) {
				return nil, storageFilesRefusal(http.StatusConflict, ErrorStorageNotWritable, "no node can write to storage "+storage.Name, map[string]any{"storage": storage.Name})
			}
			return nil, err
		}
	}
	if a.d.CallNode == nil || a.d.NodeStreams == nil {
		return nil, storageFilesUnavailable(ErrorNodeRPCUnavailable, "node RPC is not configured", nil, 0)
	}
	var node *store.Node
	if uuid := strings.TrimSpace(nodeUUID); uuid != "" {
		node, err = a.namedStorageFilesNode(r.Context(), storage, uuid, need)
	} else if !proto.StorageShared(storage.Type) {
		return nil, storageFilesRefusal(http.StatusBadRequest, ErrorStorageFileNodeRequired, "a local storage is browsed on one node: name it with node_uuid", map[string]any{"storage": storage.Name})
	} else {
		node, err = a.pickStorageFilesNode(r.Context(), storage, need)
	}
	if err != nil {
		return nil, err
	}
	writable := false
	if storage.Enabled {
		if state, err := a.d.Store.StorageNodeStateFor(storage.ID, node.ID); err == nil {
			writable = state.State == proto.StorageStateReady && state.Writable
		}
	}
	return &storageFilesTarget{storage: storage, node: node, writable: writable}, nil
}

func (a *apiHandlers) namedStorageFilesNode(ctx context.Context, storage *store.Storage, uuid string, need storageFilesNeed) (*store.Node, error) {
	unavailable := func() error {
		return storageFilesRefusal(http.StatusConflict, ErrorStorageUnavailableOnNode, "storage "+storage.Name+" is not usable on node "+uuid,
			map[string]any{"storage": storage.Name, "node": uuid})
	}
	node, err := a.d.Store.NodeByUUID(uuid)
	if errors.Is(err, store.ErrNotFound) {
		return nil, unavailable()
	}
	if err != nil {
		return nil, err
	}
	if _, applies, err := a.d.Store.EffectiveStorageForNode(storage, node); err != nil {
		return nil, err
	} else if !applies {
		return nil, unavailable()
	}
	state, err := a.d.Store.StorageNodeStateFor(storage.ID, node.ID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && state.State != proto.StorageStateReady) {
		return nil, unavailable()
	}
	if err != nil {
		return nil, err
	}
	if need.write && !state.Writable {
		return nil, storageFilesRefusal(http.StatusConflict, ErrorStorageNotWritable, "node "+nodeDisplayName(node)+" cannot write to storage "+storage.Name,
			map[string]any{"storage": storage.Name, "node": nodeDisplayName(node)})
	}
	if need.stream {
		online := a.d.Online == nil || a.d.Online(node.UUID)
		if online && !a.storageFilesCapable(node) {
			return nil, storageFilesRefusal(http.StatusConflict, ErrorStorageFileAgentUnsupported, "the agent on "+nodeDisplayName(node)+" is too old for storage files; upgrade it",
				map[string]any{"node": nodeDisplayName(node)})
		}
		if !online || !a.d.NodeStreams.DataLaneAttached(node.UUID) {
			if err := a.d.NodeStreams.AwaitDataLane(ctx, node.UUID); err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if isDataLaneUnavailable(err) {
					return nil, storageFilesDataLaneUnavailable(node)
				}
				return nil, storageFilesRefusal(http.StatusConflict, ErrorNodeOffline, "node "+nodeDisplayName(node)+" is offline", map[string]any{"node": nodeDisplayName(node)})
			}
		}
		if !a.storageFilesCapable(node) {
			return nil, storageFilesRefusal(http.StatusConflict, ErrorStorageFileAgentUnsupported, "the agent on "+nodeDisplayName(node)+" is too old for storage files; upgrade it",
				map[string]any{"node": nodeDisplayName(node)})
		}
		return node, nil
	}
	if a.d.Online != nil && !a.d.Online(node.UUID) {
		if a.nodeSessionReconnecting(node.UUID) {
			return nil, messages.NodeSessionReconnectingRefusal(node.UUID)
		}
		return nil, storageFilesRefusal(http.StatusConflict, ErrorNodeOffline, "node "+nodeDisplayName(node)+" is offline", map[string]any{"node": nodeDisplayName(node)})
	}
	if err := a.storageFilesNodeReady(node, false); err != nil {
		return nil, err
	}
	return node, nil
}

// storageFilesNodeReady checks what the node itself must offer: an agent that
// serves storage files, and for a stream an attached data lane.
func (a *apiHandlers) storageFilesNodeReady(node *store.Node, stream bool) error {
	if !a.storageFilesCapable(node) {
		return storageFilesRefusal(http.StatusConflict, ErrorStorageFileAgentUnsupported, "the agent on "+nodeDisplayName(node)+" is too old for storage files; upgrade it",
			map[string]any{"node": nodeDisplayName(node)})
	}
	if stream && !a.d.NodeStreams.DataLaneAttached(node.UUID) {
		return storageFilesDataLaneUnavailable(node)
	}
	return nil
}

func (a *apiHandlers) storageFilesCapable(node *store.Node) bool {
	return a.d.NodeCaps != nil && slices.Contains(a.d.NodeCaps(node.UUID), proto.CapStorageFiles)
}

// pickStorageFilesNode picks a node for a shared storage: online, ready
// (writable for a write), an agent that serves storage files and an attached
// data lane, for every operation, so a metadata call never lands on a node
// that is half connected. A read prefers a node that could also write, so the
// listing's writable flags hold for the next action. For a transfer (upload or
// download), when no node has an attached data lane immediately, it waits for
// a capable online node's data lane to attach or for a ready node whose agent
// is reconnecting (ADR 0024). When no node fits, the reason the candidates had
// is the answer.
func (a *apiHandlers) pickStorageFilesNode(ctx context.Context, storage *store.Storage, need storageFilesNeed) (*store.Node, error) {
	var rejected error
	var waitCandidates []*store.Node
	seenCandidates := map[string]bool{}
	accept := func(node *store.Node) bool {
		if err := a.storageFilesNodeReady(node, true); err != nil {
			if rejected == nil {
				rejected = err
			}
			if a.storageFilesCapable(node) && !seenCandidates[node.UUID] {
				seenCandidates[node.UUID] = true
				waitCandidates = append(waitCandidates, node)
			}
			return false
		}
		return true
	}
	if !need.write && storage.Enabled {
		if node, err := a.pickStorageNode(storage, true, accept); err == nil {
			return node, nil
		}
	}
	node, err := a.pickStorageNode(storage, need.write, accept)
	if err == nil {
		return node, nil
	}
	if need.stream {
		if len(waitCandidates) > 0 {
			if picked, waitErr := a.awaitFirstStorageFilesNode(ctx, waitCandidates); waitErr != nil {
				return nil, waitErr
			} else if picked != nil {
				return picked, nil
			}
		} else if rejected == nil {
			if picked, waitErr := a.awaitSharedStorageFilesNode(ctx, storage, need.write); waitErr != nil {
				return nil, waitErr
			} else if picked != nil {
				return picked, nil
			}
		}
	}
	if rejected != nil {
		return nil, rejected
	}
	var product interface{ Code() string }
	if errors.As(err, &product) {
		return nil, &storageFilesError{status: http.StatusConflict, err: err}
	}
	return nil, err
}

func (a *apiHandlers) awaitSharedStorageFilesNode(ctx context.Context, storage *store.Storage, write bool) (*store.Node, error) {
	nodes, err := planning.OnlineStorageNodes(a.d.Store, nil, storage, write)
	if err != nil {
		return nil, err
	}
	return a.awaitFirstStorageFilesNode(ctx, nodes)
}

// awaitFirstStorageFilesNode waits up to storageFileSharedWaitBudget (bounded
// by ctx) across candidates for a capable node with an attached data lane. An
// immediate unavailability on one candidate (such as a single-lane agent) falls
// through to later candidates, and if a wait ends without attaching, remaining
// candidates are re-checked in case another node came up meanwhile.
func (a *apiHandlers) awaitFirstStorageFilesNode(ctx context.Context, candidates []*store.Node) (*store.Node, error) {
	waitCtx, cancel := context.WithTimeout(ctx, storageFileSharedWaitBudget)
	defer cancel()
	var unavailable *store.Node
	for i, node := range candidates {
		if err := a.d.NodeStreams.AwaitDataLane(waitCtx, node.UUID); err == nil {
			if a.storageFilesCapable(node) {
				return node, nil
			}
			continue
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		} else if isDataLaneUnavailable(err) || waitCtx.Err() != nil {
			if unavailable == nil {
				unavailable = node
			}
			if ready := a.firstReadyStorageFilesNode(candidates[i+1:]); ready != nil {
				return ready, nil
			}
			if waitCtx.Err() != nil {
				break
			}
		}
	}
	if unavailable != nil {
		return nil, storageFilesDataLaneUnavailable(unavailable)
	}
	return nil, nil
}

func (a *apiHandlers) firstReadyStorageFilesNode(nodes []*store.Node) *store.Node {
	for _, node := range nodes {
		if (a.d.Online == nil || a.d.Online(node.UUID)) && a.storageFilesCapable(node) && a.d.NodeStreams.DataLaneAttached(node.UUID) {
			return node
		}
	}
	return nil
}

// storageFilesAgentErr maps an agent's refusal (an RPC error, or an
// upload/download answer's code) to a product error and its status. Anything
// that is not a proto.StorageFilesError is a failed operation.
func storageFilesAgentErr(target *storageFilesTarget, err error) error {
	var msgRefusal *messages.Refusal
	if errors.As(err, &msgRefusal) {
		return err
	}
	refusal := &proto.StorageFilesError{Code: proto.StorageFilesErrFailed, Detail: err.Error()}
	errors.As(err, &refusal)
	detail := refusal.Detail
	switch refusal.Code {
	case proto.StorageFilesErrPathInvalid:
		return storageFilesRefusal(http.StatusBadRequest, ErrorStorageFilePathInvalid, detail, nil)
	case proto.StorageFilesErrRegionReadonly:
		return storageFilesRefusal(http.StatusForbidden, ErrorStorageFileRegionReadonly, detail, nil)
	case proto.StorageFilesErrNotFound:
		return storageFilesRefusal(http.StatusNotFound, ErrorStorageFileNotFound, detail, nil)
	case proto.StorageFilesErrExists:
		return storageFilesRefusal(http.StatusConflict, ErrorStorageFileExists, detail, nil)
	case proto.StorageFilesErrNotWritable:
		return storageFilesRefusal(http.StatusConflict, ErrorStorageNotWritable, detail, map[string]any{"storage": target.storage.Name})
	case proto.StorageFilesErrExtractFailed:
		return storageFilesRefusal(http.StatusUnprocessableEntity, ErrorStorageFileExtractFailed, detail, map[string]any{"detail": detail})
	default:
		return storageFilesRefusal(http.StatusBadGateway, ErrorStorageFileOperationFailed, "storage operation on "+nodeDisplayName(target.node)+" failed: "+detail,
			map[string]any{"node": nodeDisplayName(target.node), "detail": detail})
	}
}

func (a *apiHandlers) callStorageFiles(ctx context.Context, target *storageFilesTarget, method string, params any) (json.RawMessage, error) {
	callCtx, cancel := rpccontext.WithTimeout(ctx, storageFilesRPCTimeout)
	defer cancel()
	raw, err := a.d.CallNode(callCtx, target.node.UUID, method, params)
	if err != nil {
		var refusal *messages.Refusal
		if errors.As(err, &refusal) {
			return nil, refusal
		}
		return nil, storageFilesAgentErr(target, err)
	}
	return raw, nil
}

// listStorageFiles lists one directory, one page at a time.
func (a *apiHandlers) listStorageFiles(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rel, err := cleanStorageFilePath(q.Get("path"))
	if err != nil {
		writeStorageFilesErr(w, r, err)
		return
	}
	limit := 0
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 0 {
			writeProductError(w, http.StatusBadRequest, ErrorFieldInvalid, "limit must be a non-negative integer", map[string]any{"field": "limit", "detail": "limit must be a non-negative integer"})
			return
		}
	}
	target, err := a.storageFilesTargetFor(r, q.Get("node_uuid"), storageFilesNeed{})
	if err != nil {
		writeStorageFilesErr(w, r, err)
		return
	}
	raw, err := a.callStorageFiles(r.Context(), target, proto.RPCStorageFilesList, proto.StorageFilesListParams{
		StorageID: target.storage.ID, Path: rel, Cursor: q.Get("cursor"), Limit: limit,
	})
	if err != nil {
		writeStorageFilesErr(w, r, err)
		return
	}
	var page proto.StorageFilesListResult
	if err := json.Unmarshal(raw, &page); err != nil {
		writeStorageFilesErr(w, r, storageFilesAgentErr(target, fmt.Errorf("bad list answer: %w", err)))
		return
	}
	out := storageFileListDTO(target, rel, page)
	if target.storage.Type == proto.StorageLocal {
		dirs := []string{rel}
		for _, item := range out.Items {
			if item.Dir && !item.Symlink {
				dirs = append(dirs, item.Path)
			}
		}
		actions, err := a.d.Store.LocalModelDirectoryActions(target.storage.ID, target.node.ID, dirs)
		if err != nil {
			writeStorageFilesErr(w, r, err)
			return
		}
		actionFor := func(rel string) *dto.StorageDirectoryModelAction {
			if action, ok := actions[rel]; ok {
				return &dto.StorageDirectoryModelAction{FileID: action.FileID, RegisterPath: action.RegisterPath}
			}
			return nil
		}
		out.ModelAction = actionFor(rel)
		for i := range out.Items {
			if item := &out.Items[i]; item.Dir && !item.Symlink {
				item.ModelAction = actionFor(item.Path)
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func storageFileListDTO(target *storageFilesTarget, rel string, page proto.StorageFilesListResult) dto.StorageFileList {
	out := dto.StorageFileList{
		Path: rel, NodeUUID: target.node.UUID, NextCursor: page.NextCursor,
		// A directory takes new entries when something below it is writable.
		Writable: target.writable && proto.StorageRelWritable(path.Join(rel, "x")),
		Items:    make([]dto.StorageFileItem, 0, len(page.Entries)),
	}
	for _, entry := range page.Entries {
		itemPath := path.Join(rel, entry.Name)
		out.Items = append(out.Items, dto.StorageFileItem{
			Name: entry.Name, Path: itemPath, Dir: entry.Dir, Symlink: entry.Symlink, Size: entry.Size,
			ModTime: entry.ModTime.UTC(), Writable: target.writable && proto.StorageRelWritable(itemPath),
		})
	}
	return out
}

func (a *apiHandlers) mkdirStorageFile(w http.ResponseWriter, r *http.Request) {
	var req dto.StorageFileMkdirRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	rel, err := writableStorageFilePath(req.Path)
	if err != nil {
		writeStorageFilesErr(w, r, err)
		return
	}
	target, err := a.storageFilesTargetFor(r, req.NodeUUID, storageFilesNeed{write: true})
	if err != nil {
		writeStorageFilesErr(w, r, err)
		return
	}
	if _, err := a.callStorageFiles(r.Context(), target, proto.RPCStorageFilesMkdir, proto.StorageFilesMkdirParams{StorageID: target.storage.ID, Path: rel}); err != nil {
		writeStorageFilesErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, dto.StorageFilePath{Path: rel})
}

func (a *apiHandlers) renameStorageFile(w http.ResponseWriter, r *http.Request) {
	var req dto.StorageFileRenameRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	from, err := writableStorageFilePath(req.From)
	if err != nil {
		writeStorageFilesErr(w, r, err)
		return
	}
	to, err := writableStorageFilePath(req.To)
	if err != nil {
		writeStorageFilesErr(w, r, err)
		return
	}
	if from == to || strings.HasPrefix(to, from+"/") {
		writeStorageFilesErr(w, r, storageFilesRefusal(http.StatusBadRequest, ErrorStorageFilePathInvalid, "an entry cannot be moved onto itself or into itself", nil))
		return
	}
	target, err := a.storageFilesTargetFor(r, req.NodeUUID, storageFilesNeed{write: true})
	if err != nil {
		writeStorageFilesErr(w, r, err)
		return
	}
	if _, err := a.callStorageFiles(r.Context(), target, proto.RPCStorageFilesRename, proto.StorageFilesRenameParams{StorageID: target.storage.ID, From: from, To: to}); err != nil {
		writeStorageFilesErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, dto.StorageFilePath{Path: to})
}

func (a *apiHandlers) deleteStorageFile(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rel, err := writableStorageFilePath(q.Get("path"))
	if err != nil {
		writeStorageFilesErr(w, r, err)
		return
	}
	target, err := a.storageFilesTargetFor(r, q.Get("node_uuid"), storageFilesNeed{write: true})
	if err != nil {
		writeStorageFilesErr(w, r, err)
		return
	}
	if _, err := a.callStorageFiles(r.Context(), target, proto.RPCStorageFilesDelete, proto.StorageFilesDeleteParams{StorageID: target.storage.ID, Path: rel}); err != nil {
		writeStorageFilesErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
