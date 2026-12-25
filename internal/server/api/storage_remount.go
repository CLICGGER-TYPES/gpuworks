package api

import (
	"errors"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/storageremount"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Remounting a storage on demand (ADR 0116 decisions 4 and 5) is decided and
// carried out by storageremount; the handlers here read the rows it needs,
// decode the request and map its answers.

// fillRemount sets can_remount and remount_blocked on the node rows of a
// storage's detail. nodes are the nodes storageDTO rendered the rows from;
// the live readers are read once for the storage.
func (a *apiHandlers) fillRemount(out *dto.Storage, nodes []store.Node) {
	readers, err := a.d.Store.LiveReadersByNode(out.ID)
	if err != nil {
		return // the rows stay without an answer rather than a wrong one
	}
	ids := make(map[string]uint, len(nodes))
	for i := range nodes {
		ids[nodes[i].UUID] = nodes[i].ID
	}
	fill := func(rows []dto.StorageNodeStatus) {
		for i := range rows {
			row := &rows[i]
			check := storageremount.Check{}
			for _, c := range row.Checks {
				if c.ID == storageCheckMountOptions {
					check = remountCheck(c)
				}
			}
			blocked := storageremount.Decide(check, row.State != "offline", a.nodeHasCap(row.NodeUUID, proto.CapStorageRemount), readers[ids[row.NodeUUID]])
			can := blocked == nil
			row.CanRemount, row.RemountBlocked = &can, remountMessage(blocked)
		}
	}
	fill(out.Nodes.Problems)
	fill(out.Nodes.All)
}

func (a *apiHandlers) nodeHasCap(nodeUUID, capability string) bool {
	return a.d.NodeCaps != nil && slices.Contains(a.d.NodeCaps(nodeUUID), capability)
}

// remountStorage remounts a storage on the requested nodes and answers every
// node, in the order asked.
func (a *apiHandlers) remountStorage(w http.ResponseWriter, r *http.Request) {
	var req dto.StorageRemountRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	storage, err := a.d.Store.StorageByID(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeStoreErr(w, r, err)
		return
	}
	if detail := storageremount.InvalidNodes(req.NodeUUIDs); detail != "" {
		writeProductError(w, http.StatusBadRequest, messages.ErrorFieldInvalid, "node_uuids: "+detail,
			map[string]any{"field": "node_uuids", "detail": detail})
		return
	}
	service := storageremount.Service{
		Nodes:   remountReader{a: a, storage: storage},
		Call:    a.d.CallNode,
		Capable: a.nodeHasCap,
	}
	results, err := service.Remount(r.Context(), storage.ID, req.NodeUUIDs)
	switch {
	case errors.Is(err, storageremount.ErrNoNodeRPC):
		writeUnavailable(w, ErrorNodeRPCUnavailable, "node RPC is not configured", nil)
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	out := dto.StorageRemountResponse{Results: make([]dto.StorageRemountResult, len(results))}
	for i, res := range results {
		out.Results[i] = dto.StorageRemountResult{NodeUUID: res.NodeUUID, Remounted: res.Remounted,
			MountOptions: res.MountOptions, Error: remountMessage(res.Error)}
	}
	writeJSON(w, http.StatusOK, out)
}

// remountReader reads, for one storage, what the remount decision needs about
// each named node: the same rows and the same mount-options check the detail
// page shows, read again when the request is answered.
type remountReader struct {
	a       *apiHandlers
	storage *store.Storage
}

func (r remountReader) RemountNodes(storageID uint, uuids []string) (map[string]storageremount.Node, error) {
	if storageID != r.storage.ID {
		return nil, errors.New("remount reader asked about another storage")
	}
	st := r.a.d.Store
	nodes, err := st.NodesByUUID(uuids)
	if err != nil {
		return nil, err
	}
	targets, err := st.StorageNodes(storageID)
	if err != nil {
		return nil, err
	}
	rows, err := st.StorageNodeStates(storageID)
	if err != nil {
		return nil, err
	}
	states := make(map[uint]store.StorageNodeState, len(rows))
	for _, state := range rows {
		states[state.NodeID] = state
	}
	readers, err := st.LiveReadersByNode(storageID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]storageremount.Node, len(nodes))
	for _, node := range nodes {
		view := r.a.nodeConnectionView(node)
		onNode, applies := store.StorageOnNode(r.storage, targets, &view)
		facts := storageremount.Node{Applies: applies, Name: nodeDisplayName(&view)}
		if applies {
			facts.Online = view.State != store.NodeStateOffline && view.State != store.NodeStateConnecting
			var reported *store.StorageNodeState
			if state, ok := states[node.ID]; ok {
				reported = &state
			}
			facts.Check = remountCheck(mountOptionsCheck(r.storage, onNode.Existing, facts.Online, reported))
			facts.Readers = readers[node.ID]
		}
		out[node.UUID] = facts
	}
	return out, nil
}

func remountCheck(check dto.StorageNodeCheck) storageremount.Check {
	out := storageremount.Check{Status: check.Status}
	if check.Message != nil {
		out.Code = check.Message.Code
	}
	return out
}

func remountMessage(refusal *storageremount.Refusal) *dto.ProductMessage {
	if refusal == nil {
		return nil
	}
	return &dto.ProductMessage{Code: refusal.Code, Params: refusal.Params, Message: refusal.Message}
}
