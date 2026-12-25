package obsreplica

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/logstore"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
	"gpuworks.ai/gpuworks/internal/server/uxstore"
	"gpuworks.ai/gpuworks/internal/sqliteutil"
)

// OriginMeta describes one local shadow origin available for a specific store.
type OriginMeta struct {
	ID       uint64
	Restored bool
}

// RetentionPolicy carries the cluster's retention cutoffs applied to every
// shadow database under obs-replicas/.
type RetentionPolicy struct {
	MetricsCutoffMS int64
	LogsCutoffMS    int64
	RequestMaxAge   time.Duration
	RequestMaxBytes int64
}

// UXFile is a pool-backed handle to one obs-replicas/<originID>/ux.db file so
// readyDataFiles and later tenancy raises delegate through Pool.WithRequests
// without holding raw *uxstore.Store pointers across retention GC or Close.
type UXFile struct {
	Name     string
	pool     *Pool
	originID uint64
}

// Tenancy reads the shadow ux.db's tenancy version under the pool's lock.
// Returns 0, nil if the replica was already removed by retention or closed.
func (u *UXFile) Tenancy() (int, error) {
	var version int
	_, err := u.pool.WithRequests(u.originID, func(st *uxstore.Store) error {
		var readErr error
		version, readErr = st.Tenancy()
		return readErr
	})
	return version, err
}

// RaiseTenancy raises the shadow ux.db's tenancy version under the pool's lock.
// If the replica was already removed by retention or closed, it is a no-op.
func (u *UXFile) RaiseTenancy(version int) error {
	_, err := u.pool.WithRequests(u.originID, func(st *uxstore.Store) error {
		return st.RaiseTenancy(version)
	})
	return err
}

// NamedIDs reads the highest deployment, API-key, and user IDs in the shadow
// ux.db under the pool's lock. Returns zero values if removed or closed.
func (u *UXFile) NamedIDs(ctx context.Context) (sqliteutil.NamedIDs, error) {
	var ids sqliteutil.NamedIDs
	_, err := u.pool.WithRequests(u.originID, func(st *uxstore.Store) error {
		var readErr error
		ids, readErr = st.NamedIDs(ctx)
		return readErr
	})
	return ids, err
}

type originStoreKey struct {
	originID uint64
	store    string
}

// Pool lazily opens, caches, retains, and closes per-origin shadow SQLite
// stores under <dataDir>/obs-replicas/.
type Pool struct {
	dataDir    string
	shedMu     sync.RWMutex // RLock for With*/Apply*/remove/retain/floor; Lock for EmergencyShed
	floorMu    sync.Mutex   // serializes .evicted.json read-modify-write under shedMu.RLock
	mu         sync.Mutex
	closed     bool
	origins    map[uint64]*originEntry
	watermarks map[originStoreKey]int64
}

type originEntry struct {
	mu      sync.RWMutex
	closed  bool
	metrics tsdb.Store
	logs    logstore.Store
	ux      *uxstore.Store
}

// NewPool creates a replica pool rooted at dataDir.
func NewPool(dataDir string) *Pool {
	return &Pool{
		dataDir:    dataDir,
		origins:    make(map[uint64]*originEntry),
		watermarks: make(map[originStoreKey]int64),
	}
}

// DataDir returns the server data directory this pool serves.
func (p *Pool) DataDir() string { return p.dataDir }

// OriginsFor lists sorted origin IDs that currently have a regular SQLite file
// for storeName (metrics, logs, or ux) under <dataDir>/obs-replicas/.
func (p *Pool) OriginsFor(storeName string) []OriginMeta {
	if p == nil || p.dataDir == "" {
		return nil
	}
	filename, ok := ValidReplicaStore(storeName)
	if !ok {
		return nil
	}
	ids, err := ListOrigins(p.dataDir)
	if err != nil || len(ids) == 0 {
		return nil
	}
	out := make([]OriginMeta, 0, len(ids))
	for _, id := range ids {
		path := filepath.Join(OriginDir(p.dataDir, id), filename)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			out = append(out, OriginMeta{
				ID:       id,
				Restored: IsRestoredOrigin(p.dataDir, id),
			})
		}
	}
	return out
}

func (p *Pool) getEntry(originID uint64) (*originEntry, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, false
	}
	e := p.origins[originID]
	if e == nil {
		e = &originEntry{}
		p.origins[originID] = e
	}
	return e, true
}

func fileExistsRegular(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// WithMetrics runs fn against originID's shadow metrics.db while holding a
// read lock against concurrent retention removal or Close. Returns found=false
// when no metrics.db exists for originID.
func (p *Pool) WithMetrics(originID uint64, fn func(tsdb.Store) error) (bool, error) {
	if p == nil || p.dataDir == "" {
		return false, nil
	}
	p.shedMu.RLock()
	defer p.shedMu.RUnlock()
	path, err := StorePath(p.dataDir, originID, StoreMetrics)
	if err != nil || !fileExistsRegular(path) {
		return false, err
	}
	entry, ok := p.getEntry(originID)
	if !ok {
		return false, nil
	}
	entry.mu.RLock()
	if entry.closed {
		entry.mu.RUnlock()
		return false, nil
	}
	if entry.metrics != nil {
		err := fn(entry.metrics)
		entry.mu.RUnlock()
		return true, err
	}
	entry.mu.RUnlock()

	entry.mu.Lock()
	if entry.closed || !fileExistsRegular(path) {
		entry.mu.Unlock()
		return false, nil
	}
	if entry.metrics == nil {
		st, openErr := tsdb.OpenSQLiteReplica(path)
		if openErr != nil {
			entry.mu.Unlock()
			return true, openErr
		}
		entry.metrics = st
	}
	entry.mu.Unlock()

	entry.mu.RLock()
	defer entry.mu.RUnlock()
	if entry.closed || entry.metrics == nil {
		return false, nil
	}
	return true, fn(entry.metrics)
}

// WithLogs runs fn against originID's shadow logs.db while holding a read lock
// against concurrent retention removal or Close.
func (p *Pool) WithLogs(originID uint64, fn func(logstore.Store) error) (bool, error) {
	if p == nil || p.dataDir == "" {
		return false, nil
	}
	p.shedMu.RLock()
	defer p.shedMu.RUnlock()
	path, err := StorePath(p.dataDir, originID, StoreLogs)
	if err != nil || !fileExistsRegular(path) {
		return false, err
	}
	entry, ok := p.getEntry(originID)
	if !ok {
		return false, nil
	}
	entry.mu.RLock()
	if entry.closed {
		entry.mu.RUnlock()
		return false, nil
	}
	if entry.logs != nil {
		err := fn(entry.logs)
		entry.mu.RUnlock()
		return true, err
	}
	entry.mu.RUnlock()

	entry.mu.Lock()
	if entry.closed || !fileExistsRegular(path) {
		entry.mu.Unlock()
		return false, nil
	}
	if entry.logs == nil {
		st, openErr := logstore.OpenSQLiteReplica(path)
		if openErr != nil {
			entry.mu.Unlock()
			return true, openErr
		}
		entry.logs = st
	}
	entry.mu.Unlock()

	entry.mu.RLock()
	defer entry.mu.RUnlock()
	if entry.closed || entry.logs == nil {
		return false, nil
	}
	return true, fn(entry.logs)
}

// WithRequests runs fn against originID's shadow ux.db while holding a read
// lock against concurrent retention removal or Close.
func (p *Pool) WithRequests(originID uint64, fn func(*uxstore.Store) error) (bool, error) {
	if p == nil || p.dataDir == "" {
		return false, nil
	}
	p.shedMu.RLock()
	defer p.shedMu.RUnlock()
	path, err := StorePath(p.dataDir, originID, StoreUX)
	if err != nil || !fileExistsRegular(path) {
		return false, err
	}
	entry, ok := p.getEntry(originID)
	if !ok {
		return false, nil
	}
	entry.mu.RLock()
	if entry.closed {
		entry.mu.RUnlock()
		return false, nil
	}
	if entry.ux != nil {
		err := fn(entry.ux)
		entry.mu.RUnlock()
		return true, err
	}
	entry.mu.RUnlock()

	entry.mu.Lock()
	if entry.closed || !fileExistsRegular(path) {
		entry.mu.Unlock()
		return false, nil
	}
	if entry.ux == nil {
		st, openErr := openReplicaUX(path)
		if openErr != nil {
			entry.mu.Unlock()
			return true, openErr
		}
		entry.ux = st
	}
	entry.mu.Unlock()

	entry.mu.RLock()
	defer entry.mu.RUnlock()
	if entry.closed || entry.ux == nil {
		return false, nil
	}
	return true, fn(entry.ux)
}

func openReplicaUX(path string) (*uxstore.Store, error) {
	return uxstore.OpenReplica(path, uxstore.Options{
		Queue:      16,
		FlushEvery: time.Minute,
	})
}

// UXFiles returns pool-backed handles for every existing
// obs-replicas/<originID>/ux.db so startup checks can verify tenancy and raise
// ID sequences safely even if retention later removes the file or Close runs.
func (p *Pool) UXFiles() ([]*UXFile, error) {
	if p == nil || p.dataDir == "" {
		return nil, nil
	}
	origins := p.OriginsFor(StoreUX)
	if len(origins) == 0 {
		return nil, nil
	}
	out := make([]*UXFile, 0, len(origins))
	for _, o := range origins {
		out = append(out, &UXFile{
			Name:     fmt.Sprintf("%s/%d/ux.db", DirName, o.ID),
			pool:     p,
			originID: o.ID,
		})
	}
	return out, nil
}

// Retain runs retention across every shadow database under obs-replicas/,
// removes databases that become completely empty, and removes origin
// directories that hold no remaining databases.
func (p *Pool) Retain(ctx context.Context, policy RetentionPolicy) error {
	if p == nil || p.dataDir == "" {
		return nil
	}
	ids, err := ListOrigins(p.dataDir)
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := p.retainOrigin(ctx, id, policy); err != nil {
			errs = append(errs, fmt.Errorf("origin %d: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

type emptyChecker interface {
	Empty() (bool, error)
}

func (p *Pool) retainOrigin(ctx context.Context, originID uint64, policy RetentionPolicy) error {
	entry, ok := p.getEntry(originID)
	if !ok {
		return nil
	}
	var errs []error
	originDir := OriginDir(p.dataDir, originID)

	// 1. metrics.db
	if policy.MetricsCutoffMS > 0 {
		mPath := filepath.Join(originDir, "metrics.db")
		if fileExistsRegular(mPath) {
			if _, err := p.WithMetrics(originID, func(st tsdb.Store) error {
				return st.Retain(ctx, policy.MetricsCutoffMS)
			}); err != nil {
				errs = append(errs, fmt.Errorf("metrics: %w", err))
			} else {
				entry.mu.Lock()
				if entry.metrics != nil {
					if ec, ok := entry.metrics.(emptyChecker); ok {
						if empty, err := ec.Empty(); err == nil && empty {
							_ = entry.metrics.Close()
							entry.metrics = nil
							removeSQLiteFiles(mPath)
						}
					}
				}
				entry.mu.Unlock()
			}
		}
	}

	// 2. logs.db
	if policy.LogsCutoffMS > 0 {
		lPath := filepath.Join(originDir, "logs.db")
		if fileExistsRegular(lPath) {
			if _, err := p.WithLogs(originID, func(st logstore.Store) error {
				return st.Retain(ctx, policy.LogsCutoffMS)
			}); err != nil {
				errs = append(errs, fmt.Errorf("logs: %w", err))
			} else {
				entry.mu.Lock()
				if entry.logs != nil {
					if res, err := entry.logs.Search(logstore.Filter{Limit: 1}); err == nil && len(res.Entries) == 0 {
						_ = entry.logs.Close()
						entry.logs = nil
						removeSQLiteFiles(lPath)
					}
				}
				entry.mu.Unlock()
			}
		}
	}

	// 3. ux.db
	if policy.RequestMaxAge > 0 || policy.RequestMaxBytes > 0 {
		uPath := filepath.Join(originDir, "ux.db")
		if fileExistsRegular(uPath) {
			if _, err := p.WithRequests(originID, func(st *uxstore.Store) error {
				st.SetLimits(policy.RequestMaxAge, policy.RequestMaxBytes)
				return st.RetainNow()
			}); err != nil {
				errs = append(errs, fmt.Errorf("ux: %w", err))
			} else {
				entry.mu.Lock()
				if entry.ux != nil {
					if _, hasDay, err := entry.ux.EarliestDayMS(); err == nil && !hasDay {
						_ = entry.ux.Close()
						entry.ux = nil
						removeSQLiteFiles(uPath)
					}
				}
				entry.mu.Unlock()
			}
		}
	}

	// Garbage-collect the origin directory once all three DBs are gone.
	entry.mu.Lock()
	anyLeft := false
	for _, storeName := range ReplicaStores {
		fn, _ := ValidReplicaStore(storeName)
		if fileExistsRegular(filepath.Join(originDir, fn)) {
			anyLeft = true
			break
		}
	}
	if !anyLeft {
		_ = os.Remove(filepath.Join(originDir, RestoredMarkerFile))
		_ = os.Remove(filepath.Join(originDir, evictedFloorFile))
		_ = os.Remove(originDir)
	}
	entry.mu.Unlock()

	p.mu.Lock()
	delete(p.watermarks, originStoreKey{originID: originID, store: StoreMetrics})
	delete(p.watermarks, originStoreKey{originID: originID, store: StoreLogs})
	delete(p.watermarks, originStoreKey{originID: originID, store: StoreUX})
	if !anyLeft && p.origins[originID] == entry {
		delete(p.origins, originID)
	}
	p.mu.Unlock()
	return errors.Join(errs...)
}

func removeSQLiteFiles(dbPath string) {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(dbPath + suffix)
	}
}

// Close closes every cached shadow database handle held by the pool.
func (p *Pool) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	p.closed = true
	entries := make([]*originEntry, 0, len(p.origins))
	for _, e := range p.origins {
		entries = append(entries, e)
	}
	p.origins = nil
	p.mu.Unlock()

	var errs []error
	for _, e := range entries {
		e.mu.Lock()
		e.closed = true
		if e.metrics != nil {
			errs = append(errs, e.metrics.Close())
			e.metrics = nil
		}
		if e.logs != nil {
			errs = append(errs, e.logs.Close())
			e.logs = nil
		}
		if e.ux != nil {
			errs = append(errs, e.ux.Close())
			e.ux = nil
		}
		e.mu.Unlock()
	}
	return errors.Join(errs...)
}
