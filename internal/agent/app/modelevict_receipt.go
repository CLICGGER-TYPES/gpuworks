package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"gpuworks.ai/gpuworks/internal/agent/storagemount"
	"gpuworks.ai/gpuworks/internal/proto"
)

const cacheEvictionDirectory = ".gpuworks-evictions"

// Cache eviction uses a separate RPC so an older agent cannot silently ignore
// the operation identity and delete a later copy on a delayed retry.
func (m *nodeModels) rpcCacheEvict(ctx context.Context, params json.RawMessage) (any, error) {
	var p struct {
		Path string `json:"path"`
		proto.StorageCacheEvictParams
	}
	if err := json.Unmarshal(params, &p); err != nil || strings.TrimSpace(p.EvictionID) == "" || len(p.EvictionID) > 256 {
		return nil, fmt.Errorf("cache eviction requires path and eviction_id (at most 256 bytes)")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stateDir := m.deps.stateDir()
	if p.StorageID != 0 {
		if p.ExpectedRoot == "" || p.StoragePath == "" || p.Path != "" {
			return nil, fmt.Errorf("invalid storage cache eviction target")
		}
		eviction := storageModelEviction{
			storage: m.deps.storage(), stateDir: stateDir, roots: m.storageRoots,
			dropWaiting: m.dropWaitingUnder, remove: m.removeModelPathWith,
		}
		return eviction.evict(ctx, p.ModelEvictParams, p.EvictionID, nil)
	}
	if strings.TrimSpace(p.Path) == "" {
		return nil, fmt.Errorf("cache eviction requires a path")
	}
	if stateDir == "" {
		return nil, fmt.Errorf("cache eviction requires durable agent state directory")
	}
	target := filepath.Clean(m.resolveModelPath(p.Path))
	if pathWithin(target, filepath.Clean(stateDir)) {
		return nil, fmt.Errorf("cache eviction cannot remove agent state directory")
	}
	var storageRoot string
	for _, candidate := range m.storageRoots() {
		if pathWithin(candidate, target) && target != candidate && len(candidate) > len(storageRoot) {
			storageRoot = candidate
		}
	}
	if storageRoot == "" {
		return nil, fmt.Errorf("cache eviction path is outside models root")
	}
	rel, err := filepath.Rel(storageRoot, target)
	if err != nil {
		return nil, err
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == cacheEvictionDirectory {
			return nil, fmt.Errorf("cache eviction cannot remove its receipt directory")
		}
	}
	root, err := os.OpenRoot(storageRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	state, err := os.OpenRoot(stateDir)
	if err != nil {
		return nil, err
	}
	defer state.Close()
	receipt := cacheEvictionReceipt(target, p.EvictionID)
	var stagedJournal, stagedData string
	stage := func() error {
		var err error
		stagedJournal, stagedData, err = stageCacheWithReceiptChecked(ctx, root, state, rel, receipt, nil)
		return err
	}
	err = m.removeModelPathWith(ctx, target, func() (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		detached, err := cacheEvictionDetached(root, state, rel, receipt)
		if err != nil {
			return false, err
		}
		if detached {
			return true, stage()
		}
		if err := cacheEvictionNoSymlinks(root, rel); err != nil {
			return false, err
		}
		m.dropWaitingUnder(target)
		return false, nil
	}, stage)
	if err != nil {
		return nil, err
	}
	if stagedData != "" {
		if err := finishStagedCacheRemoval(ctx, root, stagedJournal, stagedData, root.RemoveAll); err != nil {
			return nil, err
		}
	}
	return map[string]any{"path": target, "removed": true, "eviction_id": p.EvictionID}, nil
}

func cacheEvictionReceipt(target, token string) string {
	return filepath.Join(cacheEvictionDirectory, proto.EvictionReceiptName(target, token))
}

func cacheEvictionReceiptCommitted(state *os.Root, receipt string) (bool, error) {
	if err := cacheEvictionNoSymlinks(state, receipt); err != nil {
		return false, err
	}
	info, err := state.Lstat(receipt)
	if err == nil {
		if !info.Mode().IsRegular() || info.Size() != 0 {
			return false, fmt.Errorf("invalid cache eviction receipt")
		}
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// The durable marker lives in agent state, outside directories that may later
// be evicted or rebound as a storage root. The detached bytes stay beside the
// target for an atomic, same-filesystem rename. Neither path uses raw tokens.
func cacheEvictionDetached(root, state *os.Root, target, receipt string) (bool, error) {
	committed, err := cacheEvictionReceiptCommitted(state, receipt)
	if err != nil || committed {
		return committed, err
	}
	data := filepath.Join(filepath.Dir(target), receipt, "data")
	if err := cacheEvictionNoSymlinks(root, data); err != nil {
		return false, err
	}
	_, err = root.Lstat(data)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// os.Root prevents traversal outside the authorized storage. Reject symlinks
// inside it too, so a receipt cannot redirect cleanup into a different model.
func cacheEvictionNoSymlinks(root *os.Root, rel string) error {
	current := ""
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, err := root.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("cache eviction refuses symlink %s", current)
		}
	}
	return nil
}

// Rename isolates this operation's bytes before deletion. A crash after rename
// is recovered from data; after removal, the durable state marker remains.
// Nothing is removed unless the rename and receipt have both been synced.
func removeCacheWithReceipt(ctx context.Context, root, state *os.Root, target, receipt string, remove func(string) error) error {
	return removeCacheWithReceiptChecked(ctx, root, state, target, receipt, remove, nil)
}

func removeCacheWithReceiptChecked(ctx context.Context, root, state *os.Root, target, receipt string, remove func(string) error, check func(string) error) error {
	journal, data, err := stageCacheWithReceiptChecked(ctx, root, state, target, receipt, check)
	if err != nil {
		return err
	}
	return finishStagedCacheRemoval(ctx, root, journal, data, remove)
}

// stageCacheWithReceiptChecked atomically detaches target into journal/data,
// validates its identity, and syncs the durable receipt. Callers holding dlMu
// can release the lock before calling finishStagedCacheRemoval so large
// directory unlinks do not stall concurrent downloads.
func stageCacheWithReceiptChecked(ctx context.Context, root, state *os.Root, target, receipt string, check func(string) error) (journal, data string, err error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	journal = filepath.Join(filepath.Dir(target), receipt)
	data = filepath.Join(journal, "data")
	if err := cacheEvictionNoSymlinks(root, journal); err != nil {
		return "", "", err
	}
	committed, err := cacheEvictionReceiptCommitted(state, receipt)
	if err != nil {
		return "", "", err
	}
	if committed {
		// The durable receipt was synced only after check(data) succeeded, so
		// retries must not re-inspect data while a prior attempt may already
		// be unlinking it outside dlMu.
		return journal, data, nil
	}
	detached, err := cacheEvictionDetached(root, state, target, receipt)
	if err != nil {
		return "", "", err
	}
	if err := makeCacheEvictionDir(state, cacheEvictionDirectory); err != nil {
		return "", "", err
	}
	if err := syncCacheEvictionDir(state, "."); err != nil {
		return "", "", err
	}
	moved := false
	if !detached {
		if err := cacheEvictionNoSymlinks(root, target); err != nil {
			return "", "", err
		}
		if check != nil {
			if err := check(target); err != nil {
				return "", "", err
			}
		}
		if _, err := root.Lstat(target); err == nil {
			for _, dir := range []string{filepath.Dir(journal), journal} {
				if err := makeCacheEvictionDir(root, dir); err != nil {
					return "", "", err
				}
			}
			if err := syncCacheEvictionDir(root, filepath.Dir(journal)); err != nil {
				return "", "", err
			}
			if err := root.Rename(target, data); err != nil {
				return "", "", err
			}
			moved = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", "", err
		}
	}
	if check != nil {
		if _, err := root.Lstat(data); err == nil {
			// A different directory can win the live pathname between the
			// check and rename. Never acknowledge or destroy that object.
			if err := check(data); err != nil {
				var restore func() error
				if moved {
					restore = func() error {
						return storagemount.RestoreDetachedDirectory(root, data, target)
					}
				}
				err = rejectStagedRemoval(root.Name(), target, data, err, restore)
				return "", "", errors.Join(err, syncCacheEvictionDir(root, filepath.Dir(target)), syncCacheEvictionDir(root, journal))
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", "", err
		}
	}
	// Sync both sides even on a retry after rename, before making its durable
	// marker authoritative. A missing directory means there are no old bytes.
	for _, dir := range []string{filepath.Dir(target), journal} {
		if err := syncCacheEvictionDir(root, dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", "", err
		}
	}
	f, err := state.OpenFile(receipt, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		f, err = state.Open(receipt)
	}
	if err != nil {
		return "", "", err
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(syncErr, closeErr); err != nil {
		return "", "", err
	}
	if err := syncCacheEvictionDir(state, cacheEvictionDirectory); err != nil {
		return "", "", err
	}
	return journal, data, nil
}

type stagedRemovalEntry struct {
	mu   sync.Mutex
	refs int
}

type stagedRemovalLocker struct {
	mu      sync.Mutex
	entries map[string]*stagedRemovalEntry
}

func (l *stagedRemovalLocker) lock(key string) func() {
	l.mu.Lock()
	if l.entries == nil {
		l.entries = make(map[string]*stagedRemovalEntry)
	}
	entry := l.entries[key]
	if entry == nil {
		entry = &stagedRemovalEntry{}
		l.entries[key] = entry
	}
	entry.refs++
	l.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		l.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(l.entries, key)
		}
		l.mu.Unlock()
	}
}

var stagedRemovalLocks stagedRemovalLocker

func finishStagedCacheRemoval(ctx context.Context, root *os.Root, journal, data string, remove func(string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	unlock := stagedRemovalLocks.lock(filepath.Join(root.Name(), data))
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := remove(data); err != nil {
		return err
	}
	if err := syncCacheEvictionDir(root, journal); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func rejectStagedRemoval(root, target, data string, cause error, restore func() error) error {
	if restore != nil && restore() == nil {
		return cause
	}
	return &proto.RPCError{
		Code:    proto.ErrorModelFileChanged,
		Message: "the removal target changed; keep the live directory and recover the staged directory separately",
		Params:  map[string]any{"path": filepath.Join(root, target), "recovery_path": filepath.Join(root, data)},
	}
}

func makeCacheEvictionDir(root *os.Root, dir string) error {
	if err := cacheEvictionNoSymlinks(root, dir); err != nil {
		return err
	}
	if err := root.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := root.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("unsafe cache eviction journal %s", dir)
	}
	return nil
}

func syncCacheEvictionDir(root *os.Root, dir string) error {
	f, err := root.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
