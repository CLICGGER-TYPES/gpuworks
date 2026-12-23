package deployment

import (
	"errors"
	"path"
	"regexp"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The rules of a storage's definition: the shape of its row and of its node
// targets, shared by creating, probing and changing one. Everything they
// refuse is KindInvalid.

var storageNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// StorageTargetNodes finds the node a storage's target names; *store.Store
// is one.
type StorageTargetNodes interface {
	NodeByUUID(uuid string) (*store.Node, error)
}

// ValidateStorage checks the shape of a whole storage row, stored fields
// included: its name, its type, the NFS export and mount options the agent
// would refuse to mount, the form of its paths and its cache limit. What
// applies only to what a request submits is ValidateSubmittedMountOptions and
// ValidateStoragePaths.
func ValidateStorage(row *store.Storage) error {
	if !storageNamePattern.MatchString(row.Name) {
		return invalid(productError(messages.ErrorStorageNameInvalid, "storage name must be 1-63 lowercase letters, digits or hyphens", map[string]any{"name": row.Name}))
	}
	switch row.Type {
	case proto.StorageLocal, proto.StorageSharedDir:
	case proto.StorageNFS, proto.StorageNFSCache:
		// The agent applies the same rules when it mounts (store.CheckNFSSpec).
		switch err := store.CheckNFSSpec(row.Export, row.MountOptions); {
		case errors.Is(err, store.ErrStorageExportInvalid):
			return invalid(productError(messages.ErrorStorageExportInvalid, "export must be host:/path", map[string]any{"export": row.Export}))
		case err != nil:
			return mountOptionsInvalid(err)
		}
	default:
		return invalid(productError(messages.ErrorStorageTypeInvalid, "type must be local, nfs, nfs_cache or shared_dir", map[string]any{"type": row.Type}))
	}
	for _, p := range []string{row.Path, row.CachePath} {
		if p != "" && !path.IsAbs(p) {
			return storagePathNotAbsolute(p)
		}
		// Only the form is checked here: a PATCH validates the whole row, and a
		// stored path a later denylist covers must not block unrelated edits.
		// ValidateStoragePaths applies the denylist to submitted paths.
		if p != "" {
			if err := store.CheckStoragePathForm(p); err != nil {
				return invalid(productError(messages.ErrorStoragePathInvalid, err.Error(), map[string]any{"path": p}))
			}
		}
	}
	if row.Type == proto.StorageSharedDir && row.Path == "" {
		return invalid(productError(messages.ErrorStoragePathRequired, "a shared directory needs its path", nil))
	}
	if row.Type == proto.StorageLocal && row.Path == "" {
		// Never the agent's own directory: see store.DefaultLocalStoragePath.
		return invalid(productError(messages.ErrorStoragePathRequired, "a local storage needs its directory", nil))
	}
	if row.CacheMaxBytes < 0 {
		return cacheLimitNegative()
	}
	return nil
}

// ValidateSubmittedMountOptions applies the length limit to the options a
// request submits for an NFS storage. ValidateStorage checks the whole row,
// and a PATCH runs it on stored options too, so the limit, which storages
// saved before it may exceed, is applied only here: on create, and on a
// PATCH that changes the options (ADR 0116 decision 2).
func ValidateSubmittedMountOptions(row *store.Storage) error {
	if row.Type != proto.StorageNFS && row.Type != proto.StorageNFSCache {
		return nil
	}
	if err := store.CheckSubmittedMountOptions(row.MountOptions); err != nil {
		return mountOptionsInvalid(err)
	}
	return nil
}

// ValidateStoragePaths checks the paths of row and of targets against the
// path rules and denied, the directories the server's settings deny to
// storages. Callers pass only paths this request is setting. Custom roots
// are not limited.
func ValidateStoragePaths(row *store.Storage, targets []store.StorageNode, denied []string) error {
	paths := []string{row.Path, row.CachePath}
	for _, target := range targets {
		paths = append(paths, target.Path, target.CachePath)
	}
	for _, p := range paths {
		if p == "" {
			continue
		}
		switch err := store.CheckStoragePath(p, denied); {
		case errors.Is(err, store.ErrStorageDeniedPath):
			return invalid(productError(messages.ErrorStoragePathDenied, err.Error(), map[string]any{"path": p}))
		case err != nil:
			return invalid(productError(messages.ErrorStoragePathInvalid, err.Error(), map[string]any{"path": p}))
		}
	}
	return nil
}

// StorageTargets reads the targets of a request into rows: each names either
// a node or a label, a node at most once, and only one of a node overrides
// anything.
func StorageTargets(nodes StorageTargetNodes, in []dto.StorageTarget) ([]store.StorageNode, error) {
	out := make([]store.StorageNode, 0, len(in))
	seenNodes := map[uint]bool{}
	for _, target := range in {
		row := store.StorageNode{OverrideOnly: target.OverrideOnly, LabelKey: strings.TrimSpace(target.LabelKey), LabelValue: strings.TrimSpace(target.LabelValue),
			Path: strings.TrimSpace(target.Path), CachePath: strings.TrimSpace(target.CachePath),
			CacheMaxBytes: target.CacheMaxBytes, Existing: target.Existing}
		uuid := strings.TrimSpace(target.NodeUUID)
		if row.CacheMaxBytes != nil && *row.CacheMaxBytes < 0 {
			return nil, cacheLimitNegative()
		}
		if uuid != "" && (row.LabelKey != "" || row.LabelValue != "") {
			return nil, storageTargetInvalid("a target must name either a node or a label", nil)
		}
		if uuid == "" && (row.OverrideOnly || row.Path != "" || row.CachePath != "" || row.CacheMaxBytes != nil || row.Existing) {
			return nil, storageTargetInvalid("node overrides require a node", nil)
		}
		if uuid != "" {
			node, err := nodes.NodeByUUID(uuid)
			if err != nil {
				return nil, storageTargetInvalid("unknown node "+uuid, map[string]any{"node": uuid})
			}
			row.NodeID = node.ID
			if seenNodes[node.ID] {
				return nil, storageTargetInvalid("a node may appear only once in targets", map[string]any{"node": node.UUID})
			}
			seenNodes[node.ID] = true
		} else if row.LabelKey == "" {
			return nil, storageTargetInvalid("a target needs a node or a label", nil)
		}
		for _, p := range []string{row.Path, row.CachePath} {
			if p != "" && !path.IsAbs(p) {
				return nil, storagePathNotAbsolute(p)
			}
		}
		out = append(out, row)
	}
	return out, nil
}

func storageTargetInvalid(fallback string, params map[string]any) error {
	return invalid(productError(messages.ErrorStorageTargetsRequired, fallback, params))
}

func storagePathNotAbsolute(p string) error {
	return invalid(productError(messages.ErrorStoragePathInvalid, "paths must be absolute", map[string]any{"path": p}))
}

func mountOptionsInvalid(err error) error {
	return invalid(productError(messages.ErrorStorageOptionsInvalid, "mount options must be a comma separated list of allowed options: "+err.Error(), map[string]any{"detail": err.Error()}))
}

func cacheLimitNegative() error {
	return invalid(productError(messages.ErrorStorageCacheLimitNegative, "cache_max_bytes must be non-negative", nil))
}
