package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/modelscan"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/pkg/model/modelmetadata"
)

type inspectModelDirParams struct {
	Path              string `json:"path"`
	StorageID         uint   `json:"storage_id,omitempty"`
	LocalRegistration bool   `json:"local_registration,omitempty"`
}

// rpcInspectModelDir answers what a directory on this node holds, without
// deciding whether it may be registered: that is the server's call.
func (m *nodeModels) rpcInspectModelDir(ctx context.Context, params json.RawMessage) (any, error) {
	var p inspectModelDirParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	p.Path = filepath.Clean(p.Path)
	if p.Path == "." || p.Path == "" {
		return nil, fmt.Errorf("path is required")
	}
	if p.LocalRegistration {
		if err := m.deps.storage().checkSharedMounts(p.Path); err != nil {
			return nil, err
		}
	}
	if p.StorageID == 0 {
		var root string
		if p.LocalRegistration && m.deps.storage() != nil {
			for _, candidate := range m.storageRoots() {
				if filepath.IsAbs(candidate) && pathWithin(candidate, p.Path) && (root == "" || pathWithin(candidate, root)) {
					root = candidate
				}
			}
		}
		result, err := modelscan.InspectDir(ctx, root, p.Path)
		if err != nil {
			return nil, inspectDirError(p.Path, err)
		}
		return result, nil
	}
	s := m.deps.storage()
	var root string
	var err error
	if p.LocalRegistration {
		scope, scopeErr := s.filesRoot(p.StorageID)
		if scopeErr != nil {
			return nil, scopeErr
		}
		if !scope.Ready || !filepath.IsAbs(scope.Dir) {
			return nil, fmt.Errorf("storage %d has no ready root", p.StorageID)
		}
		root = scope.Dir
	} else {
		root, _, err = s.readyMount(p.StorageID)
		if err != nil {
			return nil, err
		}
	}
	// Only a path under this node's mount can be "not found" there: one the
	// server built from a stale mount path is refused, not reported gone.
	if !pathWithin(root, p.Path) || filepath.Clean(root) == p.Path {
		return nil, fmt.Errorf("path %s is outside storage %d", p.Path, p.StorageID)
	}
	var result modelmetadata.DirInspection
	// storage.do returns fn's error unchanged when fn finishes, and its own
	// when the mount does not answer; result is read only after success.
	err = s.do(p.StorageID, "parse_metadata", 50*time.Second+s.limits().scanGrace, func() error {
		var err error
		result, err = modelscan.InspectDir(ctx, root, p.Path)
		return err
	})
	if err != nil {
		return nil, inspectDirError(p.Path, err)
	}
	result.StorageID = p.StorageID
	return result, nil
}

// inspectDirError codes a directory that is not there as PATH_NOT_FOUND, so
// the server can tell "nothing left to delete" from "could not look".
func inspectDirError(path string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return &proto.RPCError{Code: proto.ErrorPathNotFound, Message: err.Error(), Params: map[string]any{"path": path}}
	}
	return err
}

// validateModelDir is the finished-model-directory check; modelscan owns it so
// every node-local path (download, copy, peer sync, registration) judges a
// directory the same way.
func validateModelDir(dir string) (int64, error) { return modelscan.ValidateModelDir(dir) }

func (m *nodeModels) rpcModelEvict(ctx context.Context, params json.RawMessage) (any, error) {
	var p struct {
		proto.ModelEvictParams
		Path string `json:"path"` // Requests from servers predating storage-scoped eviction.
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	if p.StorageID != 0 || p.StoragePath != "" {
		eviction := storageModelEviction{
			storage: m.deps.storage(), stateDir: m.deps.stateDir(), roots: m.storageRoots,
			dropWaiting: m.dropWaitingUnder, remove: m.removeModelPathWith,
		}
		return eviction.evict(ctx, p.ModelEvictParams, "", nil)
	}
	if strings.TrimSpace(p.Path) == "" {
		return nil, fmt.Errorf("model eviction requires path")
	}
	roots := m.storageRoots()
	defaultRoot := roots[0]
	target := filepath.Clean(m.resolveModelPath(p.Path))
	if err := m.deps.storage().checkSharedMounts(target); err != nil {
		return nil, err
	}
	inside := false
	for _, root := range roots {
		if !filepath.IsAbs(p.Path) && root != defaultRoot {
			return nil, fmt.Errorf("relative eviction path requires a storage ID on a node with multiple model roots")
		}
		if pathWithin(target, root) {
			return nil, fmt.Errorf("model eviction path is outside models root or contains a storage root")
		}
		inside = inside || pathWithin(root, target)
	}
	if !inside {
		return nil, fmt.Errorf("model eviction path is outside models root")
	}
	// A task parked for this directory's storage would download the model
	// again the day the storage recovers.
	m.dropWaitingUnder(target)
	if err := m.removeModelPath(ctx, target); err != nil {
		return nil, err
	}
	return map[string]any{"path": target, "removed": true}, nil
}

// removeModelPath deletes a model directory once nothing is downloading into
// it. Downloads whose target overlaps the directory are canceled and waited
// for first; the removal itself runs under dlMu, so no download for the path
// can start between the last one ending and the directory going away. A
// download that does not stop before ctx ends leaves the directory untouched
// and fails the eviction rather than deleting files a writer still holds.
func (m *nodeModels) removeModelPath(ctx context.Context, target string) error {
	return m.removeModelPathWith(ctx, target, nil, func() error { return os.RemoveAll(target) })
}

// beforeStop runs under dlMu before touching writers. A completed eviction can
// therefore acknowledge a retry without canceling a newer download at its path.
// Storage eviction callbacks briefly take the storage mutex to recheck the
// live root and drop exact parked tasks before a retry can start a writer.
// Storage reconciliation releases its mutex before retrying tasks or calling
// the mount manager, so those paths cannot take dlMu in the opposite order.
func (m *nodeModels) removeModelPathWith(ctx context.Context, target string, beforeStop func() (bool, error), remove func() error) error {
	for {
		m.dlMu.Lock()
		if beforeStop != nil {
			if done, err := beforeStop(); done || err != nil {
				m.dlMu.Unlock()
				return err
			}
		}
		var stopping []*modelDownload
		var keys []string
		for key, active := range m.downloading {
			if pathWithin(target, active.target) || pathWithin(active.target, target) {
				active.cancel()
				stopping = append(stopping, active)
				keys = append(keys, key)
			}
		}
		if len(stopping) == 0 {
			err := remove()
			m.dlMu.Unlock()
			return err
		}
		m.dlMu.Unlock()
		for i, active := range stopping {
			select {
			case <-active.done:
			case <-ctx.Done():
				return fmt.Errorf("model download into %s did not stop: %w", target, ctx.Err())
			}
			// The canceled download reports nothing more, but a progress
			// sample it queued earlier would still be flushed and overwrite
			// whatever the server records for this model next.
			m.deps.progress().discard(modelFileProgressKey(keys[i]))
		}
	}
}

// pathWithin reports whether path is dir or lies below it. Both must be clean.
func pathWithin(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
