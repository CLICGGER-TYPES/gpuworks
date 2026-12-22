package deployment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/version"
)

// storagePeersTimeout bounds the call to one node.
const storagePeersTimeout = 15 * time.Second

// StoragePeersStore names the nodes that can write a storage and this
// installation, whose heartbeat they write; *store.Store is one.
type StoragePeersStore interface {
	planning.StorageNodesReader
	EnsureControlPlaneIdentity() (store.ControlPlaneIdentity, error)
}

// StoragePeers is the control planes sharing a storage: each keeps a
// heartbeat on it, written and read through a node that can write it.
type StoragePeers struct {
	store  StoragePeersStore
	online func(uuid string) bool
	call   func(ctx context.Context, uuid, method string, params any) (json.RawMessage, error)
}

// NewStoragePeers is the control planes of a storage over the store and the
// nodes' agents: online reports one connected (nil counts every node), call
// is a short RPC to it (nil when the server has none).
func NewStoragePeers(st StoragePeersStore, online func(uuid string) bool, call func(ctx context.Context, uuid, method string, params any) (json.RawMessage, error)) *StoragePeers {
	return &StoragePeers{store: st, online: online, call: call}
}

// Refresh refreshes this control plane's heartbeat on a shared storage and
// lists the other control planes using it.
//
// It is KindInternal when this installation's identity cannot be read or
// saved: no node is asked then, since a heartbeat needs the identity it is
// written under. Anything else - no node can write the storage, the nodes
// failed - is KindConflict.
func (p *StoragePeers) Refresh(ctx context.Context, row *store.Storage) ([]dto.StorageControlPlane, error) {
	writers, err := planning.OnlineStorageNodes(p.store, p.online, row, true)
	if err != nil {
		return nil, conflict(err)
	}
	return p.through(ctx, row, false, writers)
}

// withdraw deletes this control plane's heartbeat through the first of
// writers that answers. The caller read them before the storage's node
// states went away.
func (p *StoragePeers) withdraw(ctx context.Context, row *store.Storage, writers []*store.Node) error {
	_, err := p.through(ctx, row, true, writers)
	return err
}

// through refreshes the heartbeat, or deletes it when remove is set, through
// the first of writers that answers.
func (p *StoragePeers) through(ctx context.Context, row *store.Storage, remove bool, writers []*store.Node) ([]dto.StorageControlPlane, error) {
	if p.call == nil {
		return nil, conflict(productError(messages.ErrorNodeRPCUnavailable, "node RPC is not configured", nil))
	}
	identity, err := p.store.EnsureControlPlaneIdentity()
	if err != nil {
		return nil, internal(err)
	}
	var removalErrors error
	for _, node := range writers {
		callCtx, cancel := context.WithTimeout(ctx, storagePeersTimeout)
		raw, err := p.call(callCtx, node.UUID, proto.RPCStoragePeers, proto.StoragePeersParams{
			StorageID: row.ID, ControlPlaneID: identity.ID, ControlPlaneName: identity.Name, Version: version.Version,
			FreshSeconds: int(store.StorageHeartbeatFresh.Seconds()), Remove: remove,
		})
		cancel()
		if err != nil {
			if remove {
				removalErrors = errors.Join(removalErrors, fmt.Errorf("remove storage heartbeat through node %s: %w", node.UUID, err))
			}
			continue
		}
		var result proto.StoragePeersResult
		if err := json.Unmarshal(raw, &result); err != nil {
			if remove {
				return nil, conflict(errors.Join(removalErrors, fmt.Errorf("decode storage heartbeat removal from node %s: %w", node.UUID, err)))
			}
			return nil, conflict(err)
		}
		out := make([]dto.StorageControlPlane, 0, len(result.Peers))
		for _, peer := range result.Peers {
			out = append(out, dto.StorageControlPlane{ID: peer.ID, Name: peer.Name, Version: peer.Version, LastSeenSeconds: peer.LastSeenSeconds, Fresh: peer.Fresh})
		}
		return out, nil
	}
	if removalErrors != nil {
		return nil, conflict(removalErrors)
	}
	return nil, conflict(productError(messages.ErrorStorageNotWritable, "no online node can write to this storage", nil))
}

// connected reports whether a node's agent can be asked.
func (p *StoragePeers) connected(uuid string) bool { return p.online == nil || p.online(uuid) }
