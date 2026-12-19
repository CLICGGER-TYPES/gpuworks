package obsreplica

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/logstore"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/statsdb"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
	"gpuworks.ai/gpuworks/internal/server/uxstore"
)

// Default live replication cadences and guardrails (ADR 0155 decisions 1 & 2).
const (
	DefaultSyncInterval       = 30 * time.Second
	DefaultStatsSyncInterval  = time.Hour
	DefaultFailoverOutage     = 2 * time.Minute
	DefaultStorageLowCooldown = time.Minute
	DefaultMaxBytesPerSecond  = int64(20 << 20) // 20 MiB/s
	DefaultMaxBatchesPerTick  = 16
	DefaultPerCallTimeout     = 30 * time.Second
)

// SendFunc sends one authenticated member-route HTTP request to peerID.
type SendFunc func(ctx context.Context, peerID uint64, method, path string, body []byte, contentEncoding string) (status int, respBody []byte, err error)

// ReplicatorConfig configures a member's live 2-copy observability replicator.
type ReplicatorConfig struct {
	SelfID  func() uint64
	Members func(context.Context) ([]uint64, error)
	DataDir string
	Metrics tsdb.Store
	Logs    logstore.Store
	UX      *uxstore.Store
	Stats   *statsdb.Store
	Send    SendFunc

	SyncInterval            time.Duration
	StatsSyncInterval       time.Duration
	FailoverOutageThreshold time.Duration
	StorageLowCooldown      time.Duration
	MaxBytesPerSecond       int64
	MaxBatchesPerTick       int
	PerCallTimeout          time.Duration
	MetricsBatchLimit       int
	LogsBatchLimit          int
	UXBatchLimit            int

	Now func() time.Time
	Log *slog.Logger
}

// ReplicatorStatus is a snapshot of the replicator's active target and health.
type ReplicatorStatus struct {
	PrimaryBuddy uint64
	ActiveTarget uint64
	LastSyncAt   time.Time
	LastStatsAt  time.Time
}

type targetState struct {
	cursorsLoaded map[string]bool
	metricsRowID  int64
	metricsMinTS  int64
	logsDays      map[string]int64
	logsSkipDay   string
	uxDays        map[string]uxstore.SyncDayCursor
	uxSkipDay     string

	firstFailAt           time.Time
	storageLowUntil       time.Time
	restoredConflictUntil time.Time
}

func newTargetState() *targetState {
	return &targetState{
		cursorsLoaded: map[string]bool{},
		logsDays:      map[string]int64{},
		uxDays:        map[string]uxstore.SyncDayCursor{},
	}
}

// Replicator pushes incremental cursor batches of metrics.db, logs.db, and
// ux.db to this member's deterministic ring buddy (with automatic failover on
// 507 or >2m outage) and periodically merges peers' stats.db into local
// stats.db (ADR 0155 decisions 1, 2, and 4).
type Replicator struct {
	cfg ReplicatorConfig

	mu           sync.Mutex
	targets      map[uint64]*targetState
	primaryBuddy uint64
	activeTarget uint64
	lastSyncAt   time.Time
	lastStatsAt  time.Time
	started      bool
	stopped      bool
	cancel       context.CancelFunc
	wg           sync.WaitGroup
}

// NewReplicator constructs a Replicator with ADR 0155 defaults.
func NewReplicator(cfg ReplicatorConfig) *Replicator {
	if cfg.SyncInterval <= 0 {
		cfg.SyncInterval = DefaultSyncInterval
	}
	if cfg.StatsSyncInterval <= 0 {
		cfg.StatsSyncInterval = DefaultStatsSyncInterval
	}
	if cfg.FailoverOutageThreshold <= 0 {
		cfg.FailoverOutageThreshold = DefaultFailoverOutage
	}
	if cfg.StorageLowCooldown <= 0 {
		cfg.StorageLowCooldown = DefaultStorageLowCooldown
	}
	if cfg.MaxBytesPerSecond <= 0 {
		cfg.MaxBytesPerSecond = DefaultMaxBytesPerSecond
	}
	if cfg.MaxBatchesPerTick <= 0 {
		cfg.MaxBatchesPerTick = DefaultMaxBatchesPerTick
	}
	if cfg.PerCallTimeout <= 0 {
		cfg.PerCallTimeout = DefaultPerCallTimeout
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Replicator{
		cfg:     cfg,
		targets: map[uint64]*targetState{},
	}
}

// Start runs the background live replication and stats.db catch-up loop until
// ctx ends or Stop is called.
func (r *Replicator) Start(ctx context.Context) (stop func()) {
	r.mu.Lock()
	if r.started || r.stopped {
		r.mu.Unlock()
		return func() {}
	}
	loopCtx, cancel := context.WithCancel(ctx)
	r.started = true
	r.cancel = cancel
	r.wg.Add(1)
	r.mu.Unlock()

	go func() {
		defer r.wg.Done()
		r.run(loopCtx)
	}()
	return r.Stop
}

// Stop stops the background replication loop and waits for it to exit cleanly.
func (r *Replicator) Stop() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.stopped = true
	cancel := r.cancel
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	r.wg.Wait()
}

// Status returns a point-in-time snapshot of the replicator's buddy target.
func (r *Replicator) Status() ReplicatorStatus {
	if r == nil {
		return ReplicatorStatus{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return ReplicatorStatus{
		PrimaryBuddy: r.primaryBuddy,
		ActiveTarget: r.activeTarget,
		LastSyncAt:   r.lastSyncAt,
		LastStatsAt:  r.lastStatsAt,
	}
}

func (r *Replicator) run(ctx context.Context) {
	// Initial stats catch-up after startup (ADR 0155 decision 1).
	_ = r.SyncStatsOnce(ctx)

	syncTicker := time.NewTicker(r.cfg.SyncInterval)
	defer syncTicker.Stop()
	statsTicker := time.NewTicker(r.cfg.StatsSyncInterval)
	defer statsTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-syncTicker.C:
			_ = r.SyncOnce(ctx)
		case <-statsTicker.C:
			_ = r.SyncStatsOnce(ctx)
		}
	}
}

// SyncOnce runs one incremental replication cycle for metrics, logs, and ux
// against this member's deterministic buddy ring (with automatic failover).
func (r *Replicator) SyncOnce(ctx context.Context) error {
	if r == nil || r.cfg.SelfID == nil || r.cfg.Members == nil || r.cfg.Send == nil {
		return nil
	}
	selfID := r.cfg.SelfID()
	if selfID == 0 {
		return nil
	}
	members, err := r.cfg.Members(ctx)
	if err != nil {
		return err
	}
	candidates := RingTargets(members, selfID)
	now := r.cfg.Now().UTC()

	r.mu.Lock()
	r.pruneTargetsLocked(candidates)
	if len(candidates) == 0 {
		r.primaryBuddy = 0
		r.activeTarget = 0
		r.mu.Unlock()
		return nil
	}
	r.primaryBuddy = candidates[0]
	r.mu.Unlock()

	var lastErr error
	for _, peerID := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		if r.skipTarget(peerID, now) {
			continue
		}
		res := r.syncToTarget(ctx, selfID, peerID, now)
		if res.err == nil {
			r.recordTargetSuccess(peerID, now)
			return nil
		}
		lastErr = res.err
		if res.immediateFailover {
			continue
		}
		if !r.recordTransportFailure(peerID, now) {
			// Still within the 2-minute transient outage window for this
			// target; avoid churning to a secondary buddy prematurely.
			return lastErr
		}
	}
	return lastErr
}

func (r *Replicator) pruneTargetsLocked(candidates []uint64) {
	keep := make(map[uint64]bool, len(candidates))
	for _, id := range candidates {
		keep[id] = true
	}
	for id := range r.targets {
		if !keep[id] {
			delete(r.targets, id)
		}
	}
}

func (r *Replicator) targetStateFor(peerID uint64) *targetState {
	r.mu.Lock()
	defer r.mu.Unlock()
	ts := r.targets[peerID]
	if ts == nil {
		ts = newTargetState()
		r.targets[peerID] = ts
	}
	return ts
}

func (r *Replicator) skipTarget(peerID uint64, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	ts := r.targets[peerID]
	if ts == nil {
		return false
	}
	if !ts.storageLowUntil.IsZero() && now.Before(ts.storageLowUntil) {
		return true
	}
	if !ts.restoredConflictUntil.IsZero() && now.Before(ts.restoredConflictUntil) {
		return true
	}
	return false
}

func (r *Replicator) recordTargetSuccess(peerID uint64, now time.Time) {
	r.mu.Lock()
	prev := r.activeTarget
	primary := r.primaryBuddy
	if ts := r.targets[peerID]; ts != nil {
		ts.firstFailAt = time.Time{}
		ts.storageLowUntil = time.Time{}
		ts.restoredConflictUntil = time.Time{}
	}
	r.activeTarget = peerID
	r.lastSyncAt = now
	r.mu.Unlock()
	if prev != peerID {
		r.cfg.Log.Info("observability replication target selected",
			"target", peerID,
			"primary_buddy", primary,
			"failover", peerID != primary,
			"previous_target", prev)
	}
}

// recordTransportFailure records a peer transport/5xx failure and returns true
// once the continuous outage has reached FailoverOutageThreshold.
func (r *Replicator) recordTransportFailure(peerID uint64, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	ts := r.targets[peerID]
	if ts == nil {
		ts = newTargetState()
		r.targets[peerID] = ts
	}
	if ts.firstFailAt.IsZero() {
		ts.firstFailAt = now
	}
	// Reset loaded cursors so we re-probe the peer once it returns.
	clear(ts.cursorsLoaded)
	return now.Sub(ts.firstFailAt) >= r.cfg.FailoverOutageThreshold
}

type targetSyncOutcome struct {
	err               error
	immediateFailover bool
}

func (r *Replicator) syncToTarget(ctx context.Context, selfID, peerID uint64, now time.Time) targetSyncOutcome {
	stores := []struct {
		name    string
		present bool
	}{
		{StoreMetrics, r.cfg.Metrics != nil},
		{StoreLogs, r.cfg.Logs != nil},
		{StoreUX, r.cfg.UX != nil},
	}
	for _, st := range stores {
		if !st.present {
			continue
		}
		if err := ctx.Err(); err != nil {
			return targetSyncOutcome{err: err}
		}
		out := r.syncStoreToTarget(ctx, selfID, peerID, st.name, now)
		if out.err != nil {
			return out
		}
	}
	return targetSyncOutcome{}
}

func (r *Replicator) syncStoreToTarget(ctx context.Context, selfID, peerID uint64, storeName string, now time.Time) targetSyncOutcome {
	path := fmt.Sprintf("%s%d/%s", SyncPathPrefix, selfID, storeName)
	ts := r.targetStateFor(peerID)

	r.mu.Lock()
	loaded := ts.cursorsLoaded[storeName]
	r.mu.Unlock()

	if !loaded {
		callCtx, cancel := context.WithTimeout(ctx, r.cfg.PerCallTimeout)
		status, body, err := r.cfg.Send(callCtx, peerID, http.MethodGet, path, nil, "")
		cancel()
		if err != nil {
			return targetSyncOutcome{err: err}
		}
		if out, failed := r.handleNonOK(peerID, storeName, status, body, now); failed {
			return out
		}
		var cur CursorResponse
		if len(body) > 0 {
			if err := json.Unmarshal(body, &cur); err != nil {
				return targetSyncOutcome{err: fmt.Errorf("decode cursor response: %w", err)}
			}
		}
		r.applyCursor(peerID, storeName, cur)
	}

	for range r.cfg.MaxBatchesPerTick {
		rawBatch, hasData, hasMore, err := r.exportStoreBatch(ctx, peerID, storeName)
		if err != nil {
			return targetSyncOutcome{err: err}
		}
		if !hasData {
			return targetSyncOutcome{}
		}
		compressed, err := CompressZstd(rawBatch)
		if err != nil {
			return targetSyncOutcome{err: err}
		}
		start := r.cfg.Now()
		callCtx, cancel := context.WithTimeout(ctx, r.cfg.PerCallTimeout)
		status, body, err := r.cfg.Send(callCtx, peerID, http.MethodPost, path, compressed, ContentEncodingZstd)
		cancel()
		if err != nil {
			return targetSyncOutcome{err: err}
		}
		if out, failed := r.handleNonOK(peerID, storeName, status, body, now); failed {
			return out
		}
		var cur CursorResponse
		if len(body) > 0 {
			if err := json.Unmarshal(body, &cur); err != nil {
				return targetSyncOutcome{err: fmt.Errorf("decode push cursor response: %w", err)}
			}
		}
		r.applyCursor(peerID, storeName, cur)

		if err := r.paceBytes(ctx, int64(len(compressed)), r.cfg.Now().Sub(start)); err != nil {
			return targetSyncOutcome{err: err}
		}
		if !hasMore {
			return targetSyncOutcome{}
		}
	}
	return targetSyncOutcome{}
}

func (r *Replicator) handleNonOK(peerID uint64, storeName string, status int, body []byte, now time.Time) (targetSyncOutcome, bool) {
	if status == http.StatusOK {
		return targetSyncOutcome{}, false
	}
	if status == http.StatusInsufficientStorage {
		r.mu.Lock()
		ts := r.targets[peerID]
		if ts == nil {
			ts = newTargetState()
			r.targets[peerID] = ts
		}
		ts.storageLowUntil = now.Add(r.cfg.StorageLowCooldown)
		clear(ts.cursorsLoaded)
		r.mu.Unlock()
		r.cfg.Log.Warn("observability replica target refused sync due to low storage; failing over",
			"code", messages.ErrorObservabilityReplicaStorageLow,
			"target", peerID,
			"store", storeName,
			"cooldown_s", int(r.cfg.StorageLowCooldown.Seconds()))
		return targetSyncOutcome{
			err:               fmt.Errorf("peer %d returned 507 storage low", peerID),
			immediateFailover: true,
		}, true
	}
	if status == http.StatusConflict {
		r.mu.Lock()
		ts := r.targets[peerID]
		if ts == nil {
			ts = newTargetState()
			r.targets[peerID] = ts
		}
		ts.restoredConflictUntil = now.Add(r.cfg.StorageLowCooldown)
		clear(ts.cursorsLoaded)
		r.mu.Unlock()
		return targetSyncOutcome{
			err:               fmt.Errorf("peer %d holds restored archive conflict", peerID),
			immediateFailover: true,
		}, true
	}
	return targetSyncOutcome{
		err: fmt.Errorf("peer %d obs-sync %s returned HTTP %d: %s", peerID, storeName, status, string(bytes.TrimSpace(body))),
	}, true
}

func (r *Replicator) applyCursor(peerID uint64, storeName string, cur CursorResponse) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ts := r.targets[peerID]
	if ts == nil {
		ts = newTargetState()
		r.targets[peerID] = ts
	}
	switch storeName {
	case StoreMetrics:
		ts.metricsRowID = cur.MetricsRowID
		ts.metricsMinTS = cur.MetricsEvictedThroughMS
	case StoreLogs:
		if cur.LogsDays == nil {
			ts.logsDays = map[string]int64{}
		} else {
			ts.logsDays = cur.LogsDays
		}
		ts.logsSkipDay = cur.LogsEvictedThroughDay
	case StoreUX:
		if cur.UXDays == nil {
			ts.uxDays = map[string]uxstore.SyncDayCursor{}
		} else {
			ts.uxDays = cur.UXDays
		}
		ts.uxSkipDay = cur.UXEvictedThroughDay
	}
	ts.cursorsLoaded[storeName] = true
}

func (r *Replicator) exportStoreBatch(ctx context.Context, peerID uint64, storeName string) (raw []byte, hasData bool, hasMore bool, err error) {
	r.mu.Lock()
	ts := r.targets[peerID]
	var metricsAfter, metricsMinTS int64
	var logsSkipDay, uxSkipDay string
	var logsCursors map[string]int64
	var uxCursors map[string]uxstore.SyncDayCursor
	if ts != nil {
		metricsAfter = ts.metricsRowID
		metricsMinTS = ts.metricsMinTS
		logsSkipDay = ts.logsSkipDay
		uxSkipDay = ts.uxSkipDay
		logsCursors = make(map[string]int64, len(ts.logsDays))
		for k, v := range ts.logsDays {
			logsCursors[k] = v
		}
		uxCursors = make(map[string]uxstore.SyncDayCursor, len(ts.uxDays))
		for k, v := range ts.uxDays {
			uxCursors[k] = v
		}
	}
	r.mu.Unlock()

	switch storeName {
	case StoreMetrics:
		batch, err := tsdb.ExportAfter(ctx, r.cfg.Metrics, metricsAfter, r.cfg.MetricsBatchLimit, metricsMinTS)
		if err != nil {
			return nil, false, false, err
		}
		if len(batch.Samples) == 0 && !batch.Reset {
			return nil, false, false, nil
		}
		raw, err := json.Marshal(batch)
		return raw, true, batch.HasMore, err
	case StoreLogs:
		batch, err := logstore.ExportAfterWithOptions(ctx, r.cfg.Logs, logsCursors, logstore.SyncExportOptions{
			Limit:          r.cfg.LogsBatchLimit,
			SkipThroughDay: logsSkipDay,
		})
		if err != nil {
			return nil, false, false, err
		}
		if len(batch.Days) == 0 {
			return nil, false, false, nil
		}
		raw, err := json.Marshal(batch)
		return raw, true, batch.HasMore, err
	case StoreUX:
		batch, err := r.cfg.UX.ExportAfterWithOptions(ctx, uxCursors, uxstore.SyncExportOptions{
			Limit:          r.cfg.UXBatchLimit,
			SkipThroughDay: uxSkipDay,
		})
		if err != nil {
			return nil, false, false, err
		}
		if len(batch.Days) == 0 {
			return nil, false, false, nil
		}
		raw, err := json.Marshal(batch)
		return raw, true, batch.HasMore, err
	default:
		return nil, false, false, fmt.Errorf("unknown store %q", storeName)
	}
}

func (r *Replicator) paceBytes(ctx context.Context, sent int64, elapsed time.Duration) error {
	if r.cfg.MaxBytesPerSecond <= 0 || sent <= 0 {
		return nil
	}
	minDuration := time.Duration(float64(sent) / float64(r.cfg.MaxBytesPerSecond) * float64(time.Second))
	wait := minDuration - elapsed
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
