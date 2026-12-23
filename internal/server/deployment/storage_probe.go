package deployment

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// storageProbeTimeout bounds the trial mount on the node.
const storageProbeTimeout = 90 * time.Second

// StorageProbeStore reads the nodes a storage can be probed on; *store.Store
// is one.
type StorageProbeStore interface {
	NodeByUUID(uuid string) (*store.Node, error)
	FleetNodes() ([]store.Node, error)
}

// StorageAgents is what a probe needs of the nodes' agents.
type StorageAgents struct {
	// Online reports a node connected; nil counts every node.
	Online func(uuid string) bool
	// Reconnecting reports that a node that is not connected is expected
	// back at once.
	Reconnecting func(uuid string) bool
	// Call is a short RPC to a node; nil when the server has none.
	Call func(ctx context.Context, uuid, method string, params any) (json.RawMessage, error)
}

// StorageProber is the use case of testing a storage definition on one node.
// Nothing is saved and nothing stays mounted.
type StorageProber struct {
	store  StorageProbeStore
	agents StorageAgents
	denied func() []string
	now    func() time.Time
}

// NewStorageProber is the probe over the store and the nodes' agents. denied
// are the directories the server's settings deny to storages, now is the
// clock a result is stamped with.
func NewStorageProber(st StorageProbeStore, agents StorageAgents, denied func() []string, now func() time.Time) *StorageProber {
	return &StorageProber{store: st, agents: agents, denied: denied, now: now}
}

// Probe tests the definition req gives on the node it names, or on the
// oldest online one: a form has not saved its targets yet. A trial on one
// node does not establish access from any other. A mount that does not work
// is a result, not an error.
//
// It is KindInvalid for a definition that could not be saved; no node is
// asked then. A named node whose agent is reconnecting refuses with
// NODE_SESSION_RECONNECTING, a *messages.Refusal. Anything else - no node to
// ask, one that cannot be read, a call that failed - is KindConflict.
func (p *StorageProber) Probe(ctx context.Context, req dto.StorageProbeRequest) (dto.StorageProbeResult, error) {
	row := &store.Storage{Name: "probe", Type: strings.TrimSpace(req.Type), Path: strings.TrimSpace(req.Path),
		Export: strings.TrimSpace(req.Export), MountOptions: strings.TrimSpace(req.MountOptions), AllNodes: true}
	// A shared storage the form has not given a path yet is tried where a
	// create would mount it.
	if name := strings.TrimSpace(req.Name); row.Path == "" && proto.StorageShared(row.Type) && name != "" {
		row.Path = store.DefaultMountPoint(name)
	}
	if err := ValidateStorage(row); err != nil {
		return dto.StorageProbeResult{}, err
	}
	if err := ValidateSubmittedMountOptions(row); err != nil {
		return dto.StorageProbeResult{}, err
	}
	if err := ValidateStoragePaths(row, nil, p.denied()); err != nil {
		return dto.StorageProbeResult{}, err
	}
	return p.onNode(ctx, req.NodeUUID, row, []store.StorageNode{{Existing: req.Existing}})
}

// onNode tests row on the named node, or on the first online node the
// storage would apply to. Every error is KindConflict.
func (p *StorageProber) onNode(ctx context.Context, nodeUUID string, row *store.Storage, targets []store.StorageNode) (dto.StorageProbeResult, error) {
	if p.agents.Call == nil {
		return dto.StorageProbeResult{}, conflict(productError(messages.ErrorNodeRPCUnavailable, "node RPC is not configured", nil))
	}
	node, err := p.node(nodeUUID, row, targets)
	if err != nil {
		return dto.StorageProbeResult{}, conflict(err)
	}
	existing := false
	for _, target := range targets {
		if target.NodeID == node.ID || target.NodeID == 0 {
			existing = existing || target.Existing
		}
	}
	params := proto.StorageProbeParams{Type: row.Type, Path: row.Path, Export: row.Export, MountOptions: row.MountOptions, Existing: existing}
	callCtx, cancel := context.WithTimeout(ctx, storageProbeTimeout)
	defer cancel()
	raw, err := p.agents.Call(callCtx, node.UUID, proto.RPCStorageProbe, params)
	if err != nil {
		return dto.StorageProbeResult{}, conflict(wrapProductError(messages.ErrorStorageProbeFailed,
			"probe on "+nodeDisplayName(node)+" failed: "+err.Error(), map[string]any{"node": node.UUID}, err))
	}
	var result proto.StorageProbeResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return dto.StorageProbeResult{}, conflict(err)
	}
	checkedAt := p.now().UTC()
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

// node is the node to test row on: the one named, wherever the storage would
// apply, or the oldest online one it would apply to.
func (p *StorageProber) node(nodeUUID string, row *store.Storage, targets []store.StorageNode) (*store.Node, error) {
	if uuid := strings.TrimSpace(nodeUUID); uuid != "" {
		node, err := p.store.NodeByUUID(uuid)
		if err != nil {
			return nil, err
		}
		if !p.online(node.UUID) {
			if p.agents.Reconnecting(node.UUID) {
				return nil, messages.NodeSessionReconnectingRefusal(node.UUID)
			}
			return nil, productError(messages.ErrorStorageProbeFailed, "the probe node is offline", map[string]any{"node": uuid})
		}
		return node, nil
	}
	nodes, err := p.store.FleetNodes()
	if err != nil {
		return nil, err
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].ID < nodes[j].ID })
	for i := range nodes {
		node := &nodes[i]
		if !p.online(node.UUID) {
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
	return nil, productError(messages.ErrorStorageProbeFailed, "no online node to probe on", nil)
}

func (p *StorageProber) online(uuid string) bool {
	return p.agents.Online == nil || p.agents.Online(uuid)
}
