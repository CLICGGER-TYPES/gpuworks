package obsreplica

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"gpuworks.ai/gpuworks/internal/server/logstore"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
	"gpuworks.ai/gpuworks/internal/server/uxstore"
)

// EvictionOrder is the store eviction priority when headroom is low or replica
// storage exceeds its cap (ADR 0155 decision 4): logs -> metrics -> ux.
var EvictionOrder = []string{StoreLogs, StoreMetrics, StoreUX}

// DiskUsageBytes returns the total bytes currently occupied by all files under
// <dataDir>/obs-replicas/ (including SQLite WAL and SHM sidecars).
func (p *Pool) DiskUsageBytes() int64 {
	if p == nil || p.dataDir == "" {
		return 0
	}
	ids, err := ListOrigins(p.dataDir)
	if err != nil || len(ids) == 0 {
		return 0
	}
	var total int64
	for _, id := range ids {
		dir := OriginDir(p.dataDir, id)
		entries, readErr := os.ReadDir(dir)
		if readErr != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			if info, infoErr := entry.Info(); infoErr == nil && info.Mode().IsRegular() {
				total += info.Size()
			}
		}
	}
	return total
}

// EvictOldest reclaims space from <dataDir>/obs-replicas/ oldest-first in
// strict store priority order (logs -> metrics -> ux) using
// PRAGMA incremental_vacuum and WAL truncation (ADR 0155 decision 4).
// It stops once at least targetFreeBytes have been freed or no shadow replica
// files remain.
func (p *Pool) EvictOldest(ctx context.Context, targetFreeBytes int64) (int64, error) {
	if p == nil || p.dataDir == "" || targetFreeBytes <= 0 {
		return 0, nil
	}
	startBytes := p.DiskUsageBytes()
	if startBytes == 0 {
		return 0, nil
	}
	var errs []error
	for _, storeName := range EvictionOrder {
		for {
			if err := ctx.Err(); err != nil {
				return max(startBytes-p.DiskUsageBytes(), 0), err
			}
			if startBytes-p.DiskUsageBytes() >= targetFreeBytes {
				return startBytes - p.DiskUsageBytes(), errors.Join(errs...)
			}
			progressed, err := p.evictOneStep(ctx, storeName)
			if err != nil {
				errs = append(errs, err)
			}
			if !progressed {
				break
			}
		}
	}
	return max(startBytes-p.DiskUsageBytes(), 0), errors.Join(errs...)
}

func (p *Pool) evictOneStep(ctx context.Context, storeName string) (bool, error) {
	origins := p.OriginsFor(storeName)
	if len(origins) == 0 {
		return false, nil
	}
	switch storeName {
	case StoreLogs:
		return p.evictOldestLogsStep(ctx, origins)
	case StoreMetrics:
		return p.evictOldestMetricsStep(ctx, origins)
	case StoreUX:
		return p.evictOldestUXStep(ctx, origins)
	default:
		return false, nil
	}
}

func (p *Pool) evictOldestLogsStep(ctx context.Context, origins []OriginMeta) (bool, error) {
	// Pick the origin holding the oldest log partition day (EarliestDayMS).
	var chosen uint64
	var oldestDay int64
	for _, o := range origins {
		var earliest int64
		var hasDay bool
		found, err := p.WithLogs(o.ID, func(st logstore.Store) error {
			var qErr error
			earliest, hasDay, qErr = logstore.EarliestDayMS(st)
			return qErr
		})
		if err != nil || !found {
			continue
		}
		if !hasDay {
			p.removeOriginStoreFile(o.ID, StoreLogs)
			return true, nil
		}
		if chosen == 0 || earliest < oldestDay {
			chosen = o.ID
			oldestDay = earliest
		}
	}
	if chosen == 0 {
		return false, nil
	}
	var droppedDay string
	var empty bool
	found, err := p.WithLogs(chosen, func(st logstore.Store) error {
		var dErr error
		droppedDay, empty, dErr = logstore.DropOldestDay(ctx, st)
		if dErr != nil {
			return dErr
		}
		if droppedDay != "" && !empty {
			return logstore.IncrementalVacuum(ctx, st, 0)
		}
		return nil
	})
	if err != nil || !found {
		return false, err
	}
	if droppedDay != "" {
		p.recordEvictedFloor(chosen, func(f *EvictedFloor) {
			if droppedDay > f.LogsDay {
				f.LogsDay = droppedDay
			}
		})
	}
	p.invalidateWatermark(chosen, StoreLogs)
	if empty || droppedDay == "" {
		p.removeOriginStoreFile(chosen, StoreLogs)
		return true, nil
	}
	return true, nil
}

func (p *Pool) evictOldestMetricsStep(ctx context.Context, origins []OriginMeta) (bool, error) {
	var chosen uint64
	var chosenEarliest, chosenLatest int64
	var chosenHasData bool
	for _, o := range origins {
		var earliest, latest int64
		var hasData bool
		found, err := p.WithMetrics(o.ID, func(st tsdb.Store) error {
			var qErr error
			earliest, latest, hasData, qErr = tsdb.EarliestAndLatestMS(st)
			return qErr
		})
		if err != nil || !found {
			continue
		}
		if !hasData {
			p.removeOriginStoreFile(o.ID, StoreMetrics)
			return true, nil
		}
		if chosen == 0 || earliest < chosenEarliest {
			chosen = o.ID
			chosenEarliest = earliest
			chosenLatest = latest
			chosenHasData = true
		}
	}
	if chosen == 0 || !chosenHasData {
		return false, nil
	}
	span := chosenLatest - chosenEarliest
	if span <= 0 {
		p.recordEvictedFloor(chosen, func(f *EvictedFloor) {
			if chosenLatest+1 > f.MetricsMinTS {
				f.MetricsMinTS = chosenLatest + 1
			}
		})
		p.removeOriginStoreFile(chosen, StoreMetrics)
		return true, nil
	}
	// Evict oldest 25% slice of samples, then reclaim freelist pages.
	cutoff := chosenEarliest + max(span/4, 1)
	if cutoff > chosenLatest {
		cutoff = chosenLatest + 1
	}
	var nowEmpty bool
	found, err := p.WithMetrics(chosen, func(st tsdb.Store) error {
		if rErr := st.Retain(ctx, cutoff); rErr != nil {
			return rErr
		}
		if ec, ok := st.(emptyChecker); ok {
			if empty, eErr := ec.Empty(); eErr == nil && empty {
				nowEmpty = true
				return nil
			}
		}
		return tsdb.IncrementalVacuum(ctx, st, 0)
	})
	if err != nil || !found {
		return false, err
	}
	p.recordEvictedFloor(chosen, func(f *EvictedFloor) {
		if cutoff > f.MetricsMinTS {
			f.MetricsMinTS = cutoff
		}
	})
	p.invalidateWatermark(chosen, StoreMetrics)
	if nowEmpty {
		p.removeOriginStoreFile(chosen, StoreMetrics)
	}
	return true, nil
}

func (p *Pool) evictOldestUXStep(_ context.Context, origins []OriginMeta) (bool, error) {
	var chosen uint64
	var oldestDay int64
	for _, o := range origins {
		var earliest int64
		var hasDay bool
		found, err := p.WithRequests(o.ID, func(st *uxstore.Store) error {
			var qErr error
			earliest, hasDay, qErr = st.EarliestDayMS()
			return qErr
		})
		if err != nil || !found {
			continue
		}
		if !hasDay {
			p.removeOriginStoreFile(o.ID, StoreUX)
			return true, nil
		}
		if chosen == 0 || earliest < oldestDay {
			chosen = o.ID
			oldestDay = earliest
		}
	}
	if chosen == 0 {
		return false, nil
	}
	var droppedDay string
	var empty bool
	found, err := p.WithRequests(chosen, func(st *uxstore.Store) error {
		var dErr error
		droppedDay, empty, dErr = st.DropOldestDay()
		if dErr != nil {
			return dErr
		}
		if droppedDay != "" && !empty {
			return st.IncrementalVacuum(0)
		}
		return nil
	})
	if err != nil || !found {
		return false, err
	}
	if droppedDay != "" {
		p.recordEvictedFloor(chosen, func(f *EvictedFloor) {
			if droppedDay > f.UXDay {
				f.UXDay = droppedDay
			}
		})
	}
	p.invalidateWatermark(chosen, StoreUX)
	if empty || droppedDay == "" {
		p.removeOriginStoreFile(chosen, StoreUX)
		return true, nil
	}
	return true, nil
}

func (p *Pool) invalidateWatermark(originID uint64, storeName string) {
	p.mu.Lock()
	delete(p.watermarks, originStoreKey{originID: originID, store: storeName})
	p.mu.Unlock()
}

func (p *Pool) removeOriginStoreFile(originID uint64, storeName string) {
	p.shedMu.RLock()
	defer p.shedMu.RUnlock()

	entry, ok := p.getEntry(originID)
	if !ok {
		return
	}
	path, err := StorePath(p.dataDir, originID, storeName)
	if err != nil {
		return
	}
	originDir := OriginDir(p.dataDir, originID)

	entry.mu.Lock()
	switch storeName {
	case StoreMetrics:
		if entry.metrics != nil {
			_ = entry.metrics.Close()
			entry.metrics = nil
		}
	case StoreLogs:
		if entry.logs != nil {
			_ = entry.logs.Close()
			entry.logs = nil
		}
	case StoreUX:
		if entry.ux != nil {
			_ = entry.ux.Close()
			entry.ux = nil
		}
	}
	removeSQLiteFiles(path)

	anyLeft := false
	for _, s := range ReplicaStores {
		fn, _ := ValidReplicaStore(s)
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
	delete(p.watermarks, originStoreKey{originID: originID, store: storeName})
	if !anyLeft && p.origins[originID] == entry {
		delete(p.origins, originID)
	}
	p.mu.Unlock()
}

// EmergencyShed immediately closes all cached shadow replica handles and
// removes all shadow databases under <dataDir>/obs-replicas/ to protect dqlite
// Raft logs and snapshots at critical storage headroom (ADR 0155 decision 4).
// It holds shedMu.Lock() across handle closure and directory removal so no
// concurrent With* or Apply*Batch can open a SQLite handle underneath RemoveAll.
// The pool remains open so live replication resumes cleanly once headroom
// recovers to ok.
func (p *Pool) EmergencyShed(_ context.Context) (freedBytes int64, removedOrigins int, err error) {
	if p == nil || p.dataDir == "" {
		return 0, 0, nil
	}
	p.shedMu.Lock()
	defer p.shedMu.Unlock()

	before := p.DiskUsageBytes()
	ids, listErr := ListOrigins(p.dataDir)

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return 0, 0, nil
	}
	entries := make([]*originEntry, 0, len(p.origins))
	for _, e := range p.origins {
		entries = append(entries, e)
	}
	p.origins = make(map[uint64]*originEntry)
	p.watermarks = make(map[originStoreKey]int64)
	p.mu.Unlock()

	var errs []error
	if listErr != nil {
		errs = append(errs, listErr)
	}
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

	for _, id := range ids {
		if rmErr := os.RemoveAll(OriginDir(p.dataDir, id)); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			errs = append(errs, rmErr)
		} else {
			removedOrigins++
		}
	}
	after := p.DiskUsageBytes()
	return max(before-after, 0), removedOrigins, errors.Join(errs...)
}
