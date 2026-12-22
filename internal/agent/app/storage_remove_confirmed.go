package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gpuworks.ai/gpuworks/internal/agent/modelscan"
	"gpuworks.ai/gpuworks/internal/agent/storagemount"
	"gpuworks.ai/gpuworks/internal/proto"
)

func (s *storageRuntime) rpcPrepareRemoval(ctx context.Context, raw json.RawMessage) (any, error) {
	return s.sharedRemoval(ctx, raw, proto.RPCStorageRemovalPrepare)
}

func (s *storageRuntime) rpcVerifyRemoval(ctx context.Context, raw json.RawMessage) (any, error) {
	return s.sharedRemoval(ctx, raw, proto.RPCStorageRemovalVerify)
}

func (s *storageRuntime) rpcRemoveConfirmed(ctx context.Context, raw json.RawMessage) (any, error) {
	return s.sharedRemoval(ctx, raw, proto.RPCStorageRemoveConfirmed)
}

func (s *storageRuntime) rpcRemoveTarget(ctx context.Context, raw json.RawMessage) (any, error) {
	return s.sharedRemoval(ctx, raw, proto.RPCStorageRemoveTarget)
}

func sharedMountChanged() error {
	return &proto.RPCError{Code: proto.ErrorModelFileChanged, Message: "the shared storage mount or removal target changed"}
}

func (s *storageRuntime) sharedRemoval(ctx context.Context, raw json.RawMessage, method string) (any, error) {
	var p proto.ConfirmedStorageRemoveParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	if len(p.Mount) != 64 || len(p.RemovalID) == 0 || len(p.RemovalID) > 64 {
		return nil, fmt.Errorf("confirmed removal requires mount and removal identity")
	}
	root, _, err := s.readyMount(p.StorageID)
	if err != nil {
		return nil, err
	}
	rel := filepath.Clean(p.RelPath)
	target, err := proto.JoinWithin(root, rel)
	if err != nil || strings.HasPrefix(rel, proto.StorageMetaDir) {
		return nil, fmt.Errorf("refusing storage removal for %q", p.RelPath)
	}
	var result any
	err = s.do(p.StorageID, "remove/"+rel, s.limits().remove, func() error {
		leave, err := s.enter(ctx, target, 0)
		if err != nil {
			return err
		}
		defer leave()
		if err := storagemount.CheckCanonicalStoragePath(root); err != nil {
			return err
		}
		dir, err := os.OpenRoot(root)
		if err != nil {
			return err
		}
		defer dir.Close()
		s.mu.RLock()
		task, configured := s.tasks[p.StorageID]
		status := s.statuses[p.StorageID]
		s.mu.RUnlock()
		writes := method == proto.RPCStorageRemovalPrepare || method == proto.RPCStorageRemoveTarget
		if !configured || task.Path != root || !proto.StorageShared(task.Type) || status.State != storagemount.StateReady || (writes && !status.Writable) {
			return sharedMountChanged()
		}
		config := proto.StorageRemovalMount(task.Type, task.Path, task.Export, task.Existing)
		mount, err := storagemount.RemovalIdentity(dir, config)
		if err != nil {
			return err
		}
		if status.MountIdentity != mount {
			return sharedMountChanged()
		}
		switch method {
		case proto.RPCStorageRemovalPrepare:
			if p.Mount != config {
				return sharedMountChanged()
			}
			p.Mount = mount
			if err := bindSharedRemoval(dir, p, rel); err != nil {
				return err
			}
			result = proto.StorageRemovalObservation{Mount: mount, RemovalID: p.RemovalID}
			return nil
		case proto.RPCStorageRemovalVerify, proto.RPCStorageRemoveConfirmed:
			if method == proto.RPCStorageRemoveConfirmed && p.Mount == config {
				p.LegacyTarget = target
			}
			if err := verifySharedRemoval(dir, p, rel); err != nil {
				return err
			}
		case proto.RPCStorageRemoveTarget:
			if err := removePreparedShare(ctx, dir, s.stateDir, target, rel, config, mount, p); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unexpected shared removal method %q", method)
		}
		result = proto.ConfirmedStorageRemoveResult{Removed: rel, RemovalID: p.RemovalID}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func removePreparedShare(ctx context.Context, dir *os.Root, stateDir, target, rel, config, mount string, p proto.ConfirmedStorageRemoveParams) error {
	// Legacy intents never identified their mount. Completing them requires
	// the shared journal, even when the writer still has a local receipt.
	if p.Mount == config {
		p.LegacyTarget = target
		return verifySharedRemoval(dir, p, rel)
	}
	if p.Mount != mount {
		return sharedMountChanged()
	}
	marker := sharedRemovalMarker(p)
	if err := requireRemovalMarker(dir, marker); err != nil {
		return err
	}
	data, err := readSharedRemovalBinding(dir, marker+".target")
	if errors.Is(err, os.ErrNotExist) {
		return verifySharedRemoval(dir, p, rel)
	}
	if err != nil {
		return err
	}
	mode, identity, ok := strings.Cut(data, " ")
	if !ok || len(identity) != 64 || (mode != "model" && mode != "data") {
		return sharedMountChanged()
	}
	if stateDir == "" || pathWithin(target, stateDir) {
		return fmt.Errorf("shared model removal requires durable state outside the target")
	}
	state, err := os.OpenRoot(stateDir)
	if err != nil {
		return err
	}
	defer state.Close()
	check := func(path string) error {
		if err := cacheEvictionNoSymlinks(dir, path); err != nil {
			return err
		}
		current, err := storagemount.RemovalTargetIdentity(dir, path)
		if err != nil {
			return err
		}
		if current != identity {
			return sharedMountChanged()
		}
		if mode == "model" && path == rel {
			in, err := modelscan.InspectDir(ctx, dir.Name(), target)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err == nil && !in.Complete() {
				return sharedMountChanged()
			}
		}
		return nil
	}
	return removeCacheWithReceiptChecked(ctx, dir, state, rel, cacheEvictionReceipt(rel, p.RemovalID), dir.RemoveAll, check)
}

// The randomly keyed witness lives on the selected share. A second node can
// verify it using a different mount point, without assuming device numbers
// or mount IDs are portable across hosts.
func sharedRemovalMarker(p proto.ConfirmedStorageRemoveParams) string {
	key := fmt.Sprintf("%d %q %q %q", p.StorageID, filepath.Clean(p.RelPath), p.Mount, p.RemovalID)
	return filepath.Join(proto.StorageMetaDir, "removals", fmt.Sprintf("%x", sha256.Sum256([]byte(key))))
}

func bindSharedRemoval(root *os.Root, p proto.ConfirmedStorageRemoveParams, rel string) error {
	marker := sharedRemovalMarker(p)
	if err := cacheEvictionNoSymlinks(root, rel); err != nil {
		return err
	}
	identity, err := storagemount.RemovalTargetIdentity(root, rel)
	if err != nil {
		return err
	}
	mode := "data "
	if p.RequireStandalone {
		mode = "model "
	}
	binding, payload := marker+".target", mode+identity
	if err := cacheEvictionNoSymlinks(root, marker); err != nil {
		return err
	}
	if err := cacheEvictionNoSymlinks(root, binding); err != nil {
		return err
	}
	dir := filepath.Dir(marker)
	if err := root.MkdirAll(dir, 0755); err != nil {
		return err
	}
	// A previously prepared operation is immutable. In particular, an
	// older empty witness cannot be upgraded to authorize a first detach.
	if _, err := root.Lstat(marker); err == nil {
		return checkSharedRemovalBinding(root, marker, binding, payload)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := writeSharedRemovalFile(root, binding, payload); errors.Is(err, os.ErrExist) {
		prior, err := readSharedRemovalBinding(root, binding)
		if err != nil || prior != payload {
			return sharedMountChanged()
		}
	} else if err != nil {
		return err
	}
	if err := syncCacheEvictionDir(root, dir); err != nil {
		return err
	}
	if err := writeSharedRemovalFile(root, marker, ""); errors.Is(err, os.ErrExist) {
		if err := checkSharedRemovalBinding(root, marker, binding, payload); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	for _, parent := range []string{dir, proto.StorageMetaDir, "."} {
		if err := syncCacheEvictionDir(root, parent); err != nil {
			return err
		}
	}
	return nil
}

func checkSharedRemovalBinding(root *os.Root, marker, binding, expected string) error {
	if err := requireRemovalMarker(root, marker); err != nil {
		return err
	}
	if prior, err := readSharedRemovalBinding(root, binding); err != nil || prior != expected {
		return sharedMountChanged()
	}
	return nil
}

func readSharedRemovalBinding(root *os.Root, path string) (string, error) {
	if err := cacheEvictionNoSymlinks(root, path); err != nil {
		return "", err
	}
	entry, err := root.Lstat(path)
	if err != nil {
		return "", err
	}
	if !entry.Mode().IsRegular() {
		return "", sharedMountChanged()
	}
	f, err := root.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !os.SameFile(entry, info) {
		return "", sharedMountChanged()
	}
	data, err := io.ReadAll(io.LimitReader(f, 71))
	return string(data), err
}

func writeSharedRemovalFile(root *os.Root, path, payload string) error {
	f, err := root.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.WriteString(payload)
	return errors.Join(writeErr, f.Sync(), f.Close())
}

func requireRemovalMarker(root *os.Root, path string) error {
	if err := cacheEvictionNoSymlinks(root, path); err != nil {
		return err
	}
	info, err := root.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return sharedMountChanged()
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != 0 {
		return sharedMountChanged()
	}
	return nil
}

// Require evidence from the original share and check both possible locations
// of the old bytes before acknowledging an operation without deleting data.
func verifySharedRemoval(root *os.Root, p proto.ConfirmedStorageRemoveParams, rel string) error {
	receipt := cacheEvictionReceipt(rel, p.RemovalID)
	if p.LegacyTarget != "" {
		if !filepath.IsAbs(p.LegacyTarget) {
			return sharedMountChanged()
		}
		receipt = cacheEvictionReceipt(p.LegacyTarget, p.RemovalID)
		journal := filepath.Join(filepath.Dir(rel), receipt)
		if err := cacheEvictionNoSymlinks(root, journal); err != nil {
			return err
		}
		info, err := root.Lstat(journal)
		if err != nil || !info.IsDir() {
			return sharedMountChanged()
		}
	} else if err := requireRemovalMarker(root, sharedRemovalMarker(p)); err != nil {
		return err
	}
	if err := requireAbsent(root, rel); err != nil {
		return err
	}
	return requireAbsent(root, filepath.Join(filepath.Dir(rel), receipt, "data"))
}

func requireAbsent(root *os.Root, path string) error {
	if err := cacheEvictionNoSymlinks(root, path); err != nil {
		return err
	}
	_, err := root.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return sharedMountChanged()
}
