package obsreplica

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"gpuworks.ai/gpuworks/internal/server/logstore"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
	"gpuworks.ai/gpuworks/internal/server/uxstore"
)

// ErrPoolClosed is returned when a live sync write targets a closed pool.
var ErrPoolClosed = errors.New("observability replica pool is closed")

// ErrRestoredOriginImmutable is returned when live sync attempts to write into
// a prior-generation .restored origin directory.
var ErrRestoredOriginImmutable = errors.New("restored observability origin directory is immutable")

const evictedFloorFile = ".evicted.json"

// EvictedFloor records the newest evicted day/timestamp per store for one
// shadow origin so senders skip already-evicted historical data instead of
// re-pushing and thrashing storage (ADR 0155 decision 4).
type EvictedFloor struct {
	MetricsMinTS int64  `json:"metrics_min_ts,omitempty"`
	LogsDay      string `json:"logs_day,omitempty"`
	UXDay        string `json:"ux_day,omitempty"`
}

// OriginInventory describes one shadow replica store held by this member,
// together with its newest data watermark (unix ms) so obsfan can pick the
// single surviving peer with the freshest copy (ADR 0155 decision 2).
type OriginInventory struct {
	OriginID    uint64 `json:"origin_id"`
	Store       string `json:"store"`
	Restored    bool   `json:"restored,omitempty"`
	WatermarkMS int64  `json:"watermark_ms"`
}

func (p *Pool) ensureLiveOriginDir(originID uint64) error {
	if p == nil || p.dataDir == "" {
		return ErrPoolClosed
	}
	if IsRestoredOrigin(p.dataDir, originID) {
		return ErrRestoredOriginImmutable
	}
	return os.MkdirAll(OriginDir(p.dataDir, originID), 0o700)
}

func (p *Pool) updateWatermark(originID uint64, storeName string, wm int64) {
	if wm <= 0 {
		return
	}
	key := originStoreKey{originID: originID, store: storeName}
	p.mu.Lock()
	if p.watermarks != nil && wm > p.watermarks[key] {
		p.watermarks[key] = wm
	}
	p.mu.Unlock()
}

// EvictedFloor returns the persisted eviction floor for originID (zero if none).
func (p *Pool) EvictedFloor(originID uint64) EvictedFloor {
	if p == nil || p.dataDir == "" || originID == 0 {
		return EvictedFloor{}
	}
	p.shedMu.RLock()
	defer p.shedMu.RUnlock()
	p.floorMu.Lock()
	defer p.floorMu.Unlock()
	return p.readEvictedFloorLocked(originID)
}

func (p *Pool) readEvictedFloorLocked(originID uint64) EvictedFloor {
	raw, err := os.ReadFile(filepath.Join(OriginDir(p.dataDir, originID), evictedFloorFile))
	if err != nil {
		return EvictedFloor{}
	}
	var floor EvictedFloor
	if err := json.Unmarshal(raw, &floor); err != nil {
		return EvictedFloor{}
	}
	return floor
}

func (p *Pool) recordEvictedFloor(originID uint64, update func(*EvictedFloor)) {
	if p == nil || p.dataDir == "" || originID == 0 {
		return
	}
	p.shedMu.RLock()
	defer p.shedMu.RUnlock()
	p.floorMu.Lock()
	defer p.floorMu.Unlock()

	dir := OriginDir(p.dataDir, originID)
	// Never recreate an origin directory already removed by EmergencyShed or GC.
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return
	}
	floor := p.readEvictedFloorLocked(originID)
	update(&floor)
	raw, err := json.Marshal(floor)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".evicted-*")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	_ = os.Rename(tmpPath, filepath.Join(dir, evictedFloorFile))
}

// ApplyMetricsBatch creates or opens originID's live shadow metrics.db (without
// writing any .restored marker) and applies batch under shedMu.RLock + entry.mu.
func (p *Pool) ApplyMetricsBatch(ctx context.Context, originID uint64, batch tsdb.SyncBatch) error {
	if p == nil || p.dataDir == "" {
		return ErrPoolClosed
	}
	p.shedMu.RLock()
	defer p.shedMu.RUnlock()

	if err := p.ensureLiveOriginDir(originID); err != nil {
		return err
	}
	path, err := StorePath(p.dataDir, originID, StoreMetrics)
	if err != nil {
		return err
	}
	entry, ok := p.getEntry(originID)
	if !ok {
		return ErrPoolClosed
	}
	entry.mu.Lock()
	if entry.closed {
		entry.mu.Unlock()
		return ErrPoolClosed
	}
	if entry.metrics == nil {
		st, openErr := tsdb.OpenSQLiteReplica(path)
		if openErr != nil {
			entry.mu.Unlock()
			return openErr
		}
		entry.metrics = st
	}
	st := entry.metrics
	entry.mu.Unlock()

	entry.mu.RLock()
	defer entry.mu.RUnlock()
	if entry.closed || entry.metrics != st {
		return ErrPoolClosed
	}
	if err := tsdb.ApplySyncBatch(ctx, st, batch); err != nil {
		return err
	}
	var maxTS int64
	for _, sm := range batch.Samples {
		if sm.TimeMS > maxTS {
			maxTS = sm.TimeMS
		}
	}
	p.updateWatermark(originID, StoreMetrics, maxTS)
	return nil
}

// ApplyLogsBatch creates or opens originID's live shadow logs.db (without
// writing any .restored marker) and applies batch under shedMu.RLock + entry.mu.
func (p *Pool) ApplyLogsBatch(ctx context.Context, originID uint64, batch logstore.SyncBatch) error {
	if p == nil || p.dataDir == "" {
		return ErrPoolClosed
	}
	p.shedMu.RLock()
	defer p.shedMu.RUnlock()

	if err := p.ensureLiveOriginDir(originID); err != nil {
		return err
	}
	path, err := StorePath(p.dataDir, originID, StoreLogs)
	if err != nil {
		return err
	}
	entry, ok := p.getEntry(originID)
	if !ok {
		return ErrPoolClosed
	}
	entry.mu.Lock()
	if entry.closed {
		entry.mu.Unlock()
		return ErrPoolClosed
	}
	if entry.logs == nil {
		st, openErr := logstore.OpenSQLiteReplica(path)
		if openErr != nil {
			entry.mu.Unlock()
			return openErr
		}
		entry.logs = st
	}
	st := entry.logs
	entry.mu.Unlock()

	entry.mu.RLock()
	defer entry.mu.RUnlock()
	if entry.closed || entry.logs != st {
		return ErrPoolClosed
	}
	if err := logstore.ApplySyncBatch(ctx, st, batch); err != nil {
		return err
	}
	var maxTS int64
	for _, day := range batch.Days {
		for _, e := range day.Entries {
			if e.TimeMS > maxTS {
				maxTS = e.TimeMS
			}
		}
	}
	p.updateWatermark(originID, StoreLogs, maxTS)
	return nil
}

// ApplyUXBatch creates or opens originID's live shadow ux.db (without writing
// any .restored marker) and applies batch under shedMu.RLock + entry.mu.
func (p *Pool) ApplyUXBatch(ctx context.Context, originID uint64, batch uxstore.SyncBatch) error {
	if p == nil || p.dataDir == "" {
		return ErrPoolClosed
	}
	p.shedMu.RLock()
	defer p.shedMu.RUnlock()

	if err := p.ensureLiveOriginDir(originID); err != nil {
		return err
	}
	path, err := StorePath(p.dataDir, originID, StoreUX)
	if err != nil {
		return err
	}
	entry, ok := p.getEntry(originID)
	if !ok {
		return ErrPoolClosed
	}
	entry.mu.Lock()
	if entry.closed {
		entry.mu.Unlock()
		return ErrPoolClosed
	}
	if entry.ux == nil {
		st, openErr := openReplicaUX(path)
		if openErr != nil {
			entry.mu.Unlock()
			return openErr
		}
		entry.ux = st
	}
	st := entry.ux
	entry.mu.Unlock()

	entry.mu.RLock()
	defer entry.mu.RUnlock()
	if entry.closed || entry.ux != st {
		return ErrPoolClosed
	}
	if err := st.ApplySyncBatch(ctx, batch); err != nil {
		return err
	}
	var maxTS int64
	for _, d := range batch.Days {
		if d.MaxBucketMS > maxTS {
			maxTS = d.MaxBucketMS
		}
		for _, req := range d.Reqs {
			if req.Req.ReceivedMS > maxTS {
				maxTS = req.Req.ReceivedMS
			}
		}
	}
	p.updateWatermark(originID, StoreUX, maxTS)
	return nil
}

// MetricsCursor returns the highest sample rowid stored in originID's shadow
// metrics.db (0 when absent).
func (p *Pool) MetricsCursor(originID uint64) (int64, error) {
	var cursor int64
	found, err := p.WithMetrics(originID, func(st tsdb.Store) error {
		var qErr error
		cursor, qErr = tsdb.SyncCursor(st)
		return qErr
	})
	if err != nil || !found {
		return 0, err
	}
	return cursor, nil
}

// LogsCursors returns the per-day highest row ID stored in originID's shadow
// logs.db (nil when absent).
func (p *Pool) LogsCursors(originID uint64) (map[string]int64, error) {
	var cursors map[string]int64
	found, err := p.WithLogs(originID, func(st logstore.Store) error {
		var qErr error
		cursors, qErr = logstore.SyncCursors(st)
		return qErr
	})
	if err != nil || !found {
		return nil, err
	}
	return cursors, nil
}

// UXCursors returns the per-day request/bucket cursor stored in originID's
// shadow ux.db (nil when absent).
func (p *Pool) UXCursors(ctx context.Context, originID uint64) (map[string]uxstore.SyncDayCursor, error) {
	var cursors map[string]uxstore.SyncDayCursor
	found, err := p.WithRequests(originID, func(st *uxstore.Store) error {
		var qErr error
		cursors, qErr = st.SyncCursors(ctx)
		return qErr
	})
	if err != nil || !found {
		return nil, err
	}
	return cursors, nil
}

func (p *Pool) cachedWatermark(id uint64, storeName string) int64 {
	key := originStoreKey{originID: id, store: storeName}
	p.mu.Lock()
	wm, cached := p.watermarks[key]
	p.mu.Unlock()
	if cached {
		return wm
	}
	switch storeName {
	case StoreMetrics:
		_, _ = p.WithMetrics(id, func(st tsdb.Store) error {
			wm, _ = tsdb.WatermarkMS(st)
			return nil
		})
	case StoreLogs:
		_, _ = p.WithLogs(id, func(st logstore.Store) error {
			wm, _ = logstore.WatermarkMS(st)
			return nil
		})
	case StoreUX:
		_, _ = p.WithRequests(id, func(st *uxstore.Store) error {
			wm, _ = st.WatermarkMS()
			return nil
		})
	}
	p.mu.Lock()
	if p.watermarks != nil {
		p.watermarks[key] = wm
	}
	p.mu.Unlock()
	return wm
}

// InventoryForStore lists shadow replica origins for one specific store
// (metrics, logs, or ux), using cached in-memory watermarks so repeated reads
// avoid SQLite MAX(ts) scans and never open unrelated stores.
func (p *Pool) InventoryForStore(storeName string) []OriginInventory {
	if p == nil || p.dataDir == "" {
		return nil
	}
	origins := p.OriginsFor(storeName)
	if len(origins) == 0 {
		return nil
	}
	out := make([]OriginInventory, 0, len(origins))
	for _, o := range origins {
		out = append(out, OriginInventory{
			OriginID:    o.ID,
			Store:       storeName,
			Restored:    o.Restored,
			WatermarkMS: p.cachedWatermark(o.ID, storeName),
		})
	}
	return out
}

// Inventory lists every shadow replica store currently present under
// <dataDir>/obs-replicas/ along with its restored flag and cached watermark.
func (p *Pool) Inventory() []OriginInventory {
	if p == nil || p.dataDir == "" {
		return nil
	}
	var out []OriginInventory
	for _, storeName := range ReplicaStores {
		out = append(out, p.InventoryForStore(storeName)...)
	}
	return out
}
