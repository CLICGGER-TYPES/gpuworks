package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/agent/modelscan"
	"gpuworks.ai/gpuworks/internal/agent/storagemount"
	"gpuworks.ai/gpuworks/internal/proto"
)

// A node copy lives in a local storage or in the node cache of a shared
// storage. The shared mount itself has a separate removal operation.
func (s *storageRuntime) nodeCopyRoot(id uint) (string, error) {
	if s == nil {
		return "", errStoragesUnavailable
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	task := s.tasks[id]
	var dir string
	switch task.Type {
	case proto.StorageLocal:
		dir = task.Path
	case proto.StorageNFSCache:
		dir = task.CachePath
	}
	if !filepath.IsAbs(dir) {
		return "", &proto.RPCError{
			Code:    proto.ErrorModelFileChanged,
			Message: fmt.Sprintf("storage %d has no node model directory", id),
			Params:  map[string]any{"storage_id": id},
		}
	}
	return dir, nil
}

// Node registration and eviction must never take ownership of the shared
// library, even when its mount is nested below a local storage.
func (s *storageRuntime) checkSharedMounts(path string) error {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	var mounts []string
	for _, task := range s.tasks {
		if proto.StorageShared(task.Type) && filepath.IsAbs(task.Path) {
			mounts = append(mounts, task.Path)
		}
	}
	s.mu.RUnlock()
	if len(mounts) == 0 {
		return nil
	}
	// A local path can also enter a nested mount through a symlink.
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, mount := range mounts {
		if pathWithin(mount, path) || pathWithin(path, mount) ||
			(resolved != "" && (pathWithin(mount, resolved) || pathWithin(resolved, mount))) {
			return &proto.RPCError{Code: proto.ErrorModelFileSharedMount, Message: fmt.Sprintf("directory overlaps shared storage mount %q", mount)}
		}
	}
	return nil
}

// Storage eviction uses the storage owner and the existing download
// exclusion callback without taking the whole node runtime.
type storageModelEviction struct {
	storage     *storageRuntime
	stateDir    string
	roots       func() []string
	dropWaiting func(string)
	remove      func(context.Context, string, func() (bool, error), func() error) error
}

func (s *storageRuntime) nodeFileRemovalPath(p proto.ModelEvictParams) (dir, target, rel string, err error) {
	dir, err = s.nodeCopyRoot(p.StorageID)
	if err != nil {
		return "", "", "", err
	}
	if p.ExpectedRoot != "" && p.ExpectedRoot != filepath.Clean(dir) {
		return "", "", "", nodeFileRemovalChanged()
	}
	if err := storagemount.CheckCanonicalStoragePath(dir); err != nil {
		return "", "", "", err
	}
	target, err = resolveStorageTarget(dir, singlePathTarget(p.StoragePath))
	if err != nil {
		return "", "", "", nodeFileRemovalPathChanged(p.StoragePath, err.Error())
	}
	rel, err = filepath.Rel(dir, target)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return "", "", "", nodeFileRemovalPathChanged(p.StoragePath, "model eviction path is outside selected storage")
	}
	return dir, target, rel, nil
}

func (s *storageRuntime) rpcPrepareNodeRemoval(ctx context.Context, raw json.RawMessage) (any, error) {
	var p proto.ModelEvictParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, target, rel, err := s.nodeFileRemovalPath(p)
	if err != nil {
		return nil, err
	}
	if err := s.checkSharedMounts(target); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	identify := func() (string, error) {
		if err := cacheEvictionNoSymlinks(root, rel); err != nil {
			return "", err
		}
		return storagemount.RemovalTargetIdentity(root, rel)
	}
	mount, err := nodeRemovalMount(root, rel)
	if err != nil {
		return nil, err
	}
	identity, err := identify()
	out := proto.NodeFileRemovalObservation{Identity: identity, Mount: mount}
	if err != nil {
		return nil, err
	}
	if !p.ObserveStandalone {
		current, err := nodeRemovalMount(root, rel)
		if err != nil {
			return nil, err
		}
		if current != out.Mount {
			return nil, nodeFileRemovalChanged()
		}
		return out, nil
	}
	inspection, err := modelscan.InspectDir(ctx, dir, target)
	switch {
	case errors.Is(err, os.ErrNotExist):
		out.Directory = proto.NodeRemovalMissing
	case err != nil:
		return nil, err
	case inspection.Complete():
		out.Directory = proto.NodeRemovalStandalone
	default:
		out.Directory = proto.NodeRemovalKeep
	}
	current, err := identify()
	if err != nil {
		return nil, err
	}
	currentMount, err := nodeRemovalMount(root, rel)
	if err != nil {
		return nil, err
	}
	if current != out.Identity || currentMount != out.Mount {
		return nil, nodeFileRemovalChanged()
	}
	return out, nil
}

// The staging directory and live name share a parent. Include that directory
// so a mount nested beneath the storage root cannot vouch for a different
// disk. If the parent never existed, the closest existing ancestor is enough
// to bind the normal already-absent path without creating directories.
func nodeRemovalMount(root *os.Root, rel string) (string, error) {
	parent := filepath.Dir(rel)
	if err := cacheEvictionNoSymlinks(root, parent); err != nil {
		return "", err
	}
	for {
		dir, err := root.OpenRoot(parent)
		if err == nil {
			defer dir.Close()
			rootMount, err := storagemount.RemovalDirectoryIdentity(root, "node storage root")
			if err != nil {
				return "", err
			}
			if parent == "." {
				return rootMount, nil
			}
			return storagemount.RemovalDirectoryIdentity(dir, rootMount+" "+parent)
		}
		if parent == "." || !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent = filepath.Dir(parent)
	}
}

func nodeRemovalMountAt(dir, rel string) (string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	return nodeRemovalMount(root, rel)
}

func nodeFileRemovalChanged() error {
	return &proto.RPCError{Code: proto.ErrorModelFileChanged, Message: "the node storage or removal target changed"}
}

func nodeFileRemovalPathChanged(path, message string) error {
	return &proto.RPCError{Code: proto.ErrorModelFileChanged, Message: message, Params: map[string]any{"path": path}}
}

func (s *storageRuntime) rpcVerifyNodeRemoval(ctx context.Context, raw json.RawMessage) (any, error) {
	var p proto.StorageCacheEvictParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	expectedMount := proto.NodeFileRemovalMount(p.EvictionID)
	if p.StorageID == 0 || p.ExpectedRoot == "" || p.StoragePath == "" || expectedMount == "" {
		return nil, nodeFileRemovalChanged()
	}
	dir, target, rel, err := s.nodeFileRemovalPath(p.ModelEvictParams)
	if err != nil {
		return nil, err
	}
	if err := s.checkSharedMounts(target); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	staged := filepath.Join(filepath.Dir(rel), cacheEvictionReceipt(target, p.EvictionID), "data")
	absent := func() error {
		if err := requireAbsent(root, rel); err != nil {
			return err
		}
		return requireAbsent(root, staged)
	}
	freshMount := func() (string, error) {
		dir, _, rel, err := s.nodeFileRemovalPath(p.ModelEvictParams)
		if err != nil {
			return "", err
		}
		return nodeRemovalMountAt(dir, rel)
	}
	mount, err := nodeRemovalMount(root, rel)
	if err != nil {
		return nil, err
	}
	if err := verifyNodeRemovalMount(expectedMount, mount, absent, freshMount); err != nil {
		return nil, err
	}
	return proto.CacheEvictResult{Path: target, Removed: true, EvictionID: p.EvictionID}, nil
}

func verifyNodeRemovalMount(expectedMount, mount string, inspect func() error, configuredMount func() (string, error)) error {
	if mount != expectedMount {
		return nodeFileRemovalChanged()
	}
	if inspect != nil {
		if err := inspect(); err != nil {
			return err
		}
	}
	current, err := configuredMount()
	if err != nil {
		return err
	}
	if current != expectedMount {
		return nodeFileRemovalChanged()
	}
	return nil
}

func (s *storageRuntime) rpcRemoveNodeFile(ctx context.Context, raw json.RawMessage) (any, error) {
	if s == nil || s.eviction.remove == nil {
		return nil, errStoragesUnavailable
	}
	var p proto.ConfirmedNodeFileRemovalParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	if p.StorageID == 0 || p.ExpectedRoot == "" || p.StoragePath == "" || strings.TrimSpace(p.EvictionID) == "" || len(p.EvictionID) > 256 ||
		(p.ReceiptOnly && p.Identity != "") || (!p.ReceiptOnly && len(p.Identity) != 64) {
		return nil, fmt.Errorf("confirmed node file removal requires the original identity or receipt")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.eviction.evict(ctx, p.ModelEvictParams, p.EvictionID, &p)
}

func (e storageModelEviction) evict(ctx context.Context, p proto.ModelEvictParams, evictionID string, confirmation *proto.ConfirmedNodeFileRemovalParams) (any, error) {
	dir, target, rel, err := e.storage.nodeFileRemovalPath(p)
	if err != nil {
		return nil, err
	}
	if err := e.storage.checkSharedMounts(target); err != nil {
		return nil, err
	}
	for _, root := range e.roots() {
		if pathWithin(target, root) {
			return nil, nodeFileRemovalPathChanged(p.StoragePath, "model eviction would remove a storage root")
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var state *os.Root
	if evictionID != "" {
		if e.stateDir == "" || pathWithin(target, e.stateDir) || slices.Contains(strings.Split(rel, string(filepath.Separator)), cacheEvictionDirectory) {
			return nil, fmt.Errorf("invalid cache eviction target")
		}
		state, err = os.OpenRoot(e.stateDir)
		if err != nil {
			return nil, err
		}
		defer state.Close()
	}
	receipt := cacheEvictionReceipt(target, evictionID)
	expectedMount := ""
	if confirmation != nil {
		expectedMount = proto.NodeFileRemovalMount(evictionID)
	}
	checkRoot := func() error {
		// Re-read configuration inside the download exclusion after any wait,
		// then compare it with the already opened root and mount witness.
		current, err := e.storage.nodeCopyRoot(p.StorageID)
		if err != nil || current != dir {
			return nodeFileRemovalChanged()
		}
		if err := storagemount.CheckCanonicalStoragePath(dir); err != nil {
			return err
		}
		opened, err := root.Stat(".")
		if err != nil {
			return err
		}
		configured, err := os.Stat(dir)
		if err != nil {
			return err
		}
		if !os.SameFile(opened, configured) {
			return nodeFileRemovalChanged()
		}
		if expectedMount != "" {
			mount, err := nodeRemovalMount(root, rel)
			if err != nil {
				return err
			}
			return verifyNodeRemovalMount(expectedMount, mount, nil, func() (string, error) {
				return nodeRemovalMountAt(dir, rel)
			})
		}
		return nil
	}
	var checkIdentity func(string) error
	var check func(string) error
	if confirmation != nil && !confirmation.ReceiptOnly {
		checkIdentity = func(path string) error {
			if err := cacheEvictionNoSymlinks(root, path); err != nil {
				return err
			}
			identity, err := storagemount.RemovalTargetIdentity(root, path)
			if err != nil {
				return err
			}
			if identity != confirmation.Identity {
				return nodeFileRemovalChanged()
			}
			return nil
		}
		check = func(path string) error {
			if err := checkIdentity(path); err != nil {
				return err
			}
			if path == rel && confirmation.RequireStandalone {
				in, err := modelscan.InspectDir(ctx, dir, target)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
				if err == nil && !in.Complete() {
					return nodeFileRemovalChanged()
				}
			}
			return nil
		}
	}
	var stagedJournal, stagedData string
	stageConfirmed := func() error {
		if confirmation != nil {
			if err := checkRoot(); err != nil {
				return err
			}
		}
		var err error
		stagedJournal, stagedData, err = stageCacheWithReceiptChecked(ctx, root, state, rel, receipt, check)
		return err
	}
	before := func() (bool, error) {
		if confirmation != nil {
			if err := checkRoot(); err != nil {
				return false, err
			}
		}
		if state != nil {
			detached, err := cacheEvictionDetached(root, state, rel, receipt)
			if err != nil {
				return false, err
			}
			if confirmation != nil && expectedMount == "" {
				// A legacy marker confirms detach only. Matching staged
				// data can still identify the original disk for this retry.
				if !detached || checkIdentity == nil {
					return false, nodeFileRemovalChanged()
				}
				expectedMount, err = nodeRemovalMount(root, rel)
				if err != nil {
					return false, err
				}
				staged := filepath.Join(filepath.Dir(rel), receipt, "data")
				if _, err := root.Lstat(staged); errors.Is(err, os.ErrNotExist) {
					return false, nodeFileRemovalChanged()
				} else if err != nil {
					return false, err
				}
				if err := checkIdentity(staged); err != nil {
					return false, err
				}
			}
			if detached {
				return true, stageConfirmed()
			}
			if confirmation != nil && confirmation.ReceiptOnly {
				return false, nodeFileRemovalChanged()
			}
		}
		if checkIdentity != nil {
			if err := checkIdentity(rel); err != nil {
				return false, err
			}
		}
		e.dropWaiting(target)
		return false, nil
	}
	if err := e.remove(ctx, target, before, func() error {
		if err := checkRoot(); err != nil {
			return err
		}
		if state != nil {
			return stageConfirmed()
		}
		return root.RemoveAll(rel)
	}); err != nil {
		return nil, err
	}
	// Once detached and receipted inside .gpuworks-evictions/, dlMu has been
	// released so unlinking large model trees does not stall concurrent downloads.
	if stagedData != "" {
		if err := finishStagedCacheRemoval(ctx, root, stagedJournal, stagedData, root.RemoveAll); err != nil {
			return nil, err
		}
		if confirmation != nil {
			if err := checkRoot(); err != nil {
				return nil, err
			}
		}
	}
	if state != nil {
		return proto.CacheEvictResult{Path: target, Removed: true, EvictionID: evictionID}, nil
	}
	return map[string]any{"path": target, "removed": true}, nil
}
