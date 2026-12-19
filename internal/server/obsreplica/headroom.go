package obsreplica

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Headroom level names matching cluster.HeadroomLevel.
const (
	HeadroomOK       = "ok"
	HeadroomLow      = "low"
	HeadroomCritical = "critical"
)

// Default headroom guard thresholds (ADR 0155 decision 4).
const (
	DefaultReserveFreeBytes int64 = 256 << 20 // 256 MiB
	DefaultMaxReplicaBytes  int64 = 4 << 30   // 4 GiB
)

// ErrReplicaStorageLow is returned when receiver headroom or replica cap
// refuses an incoming live observability sync batch (mapped to HTTP 507
// OBSERVABILITY_REPLICA_STORAGE_LOW).
var ErrReplicaStorageLow = errors.New("observability replica storage headroom is too low")

// HeadroomState carries the subset of cluster.StorageHeadroom needed by the
// subordinate obs-replicas guard without introducing a package cycle.
// HasAvailable distinguishes a real 0-byte available measurement from an
// unsampled/unknown state.
type HeadroomState struct {
	Level          string
	AvailableBytes int64
	HasAvailable   bool
	RequiredBytes  int64 // dqlite low headroom threshold
}

// GuardConfig configures a subordinate storage headroom guard for obs-replicas/.
type GuardConfig struct {
	Pool             *Pool
	ReserveFreeBytes int64
	MaxReplicaBytes  int64
	StatFS           func(string) (total, avail int64, err error)
	Headroom         func() HeadroomState
	Now              func() time.Time
	Log              *slog.Logger
}

// GuardStatus summarizes the current subordinate headroom guard state for
// diagnostics and tests.
type GuardStatus struct {
	Level          string
	Paused         bool
	ReplicaBytes   int64
	OriginCount    int
	LastEvictAt    time.Time
	LastShedAt     time.Time
	TotalFreedByte int64
}

// Guard enforces ADR 0155 decision 4: obs-replicas/ is strictly subordinate to
// dqlite Raft logs/snapshots and primary local databases.
//   - At ok: requires available - estGrowth >= max(ReserveFreeBytes, 2*dqlite_low_threshold)
//     and replicaBytes + estGrowth <= MaxReplicaBytes; evicts oldest replicas
//     (logs -> metrics -> ux + PRAGMA incremental_vacuum) before refusing with 507.
//   - At low: pauses incoming live replica writes, sheds oldest replica data to
//     recover headroom, and refuses incoming sync with 507 so senders fail over.
//   - At critical: pauses incoming live replica writes and immediately sheds all
//     obs-replicas/ files to protect dqlite Raft logs/snapshots.
//   - When headroom returns to ok: resumes accepting live replica writes cleanly.
//
// OnHeadroomLevel updates the paused flag synchronously and dispatches disk
// eviction/shedding onto a single coalescing worker goroutine so the headroom
// sampler loop (HeadroomCoordinator.SampleOnce) never stalls on disk I/O.
type Guard struct {
	pool             *Pool
	reserveFreeBytes int64
	maxReplicaBytes  int64
	statfs           func(string) (total, avail int64, err error)
	headroom         func() HeadroomState
	now              func() time.Time
	log              *slog.Logger

	mu             sync.Mutex
	lastLevel      string
	paused         bool
	lastEvictAt    time.Time
	lastShedAt     time.Time
	totalFreedByte int64

	workerStarted bool
	workerStopped bool
	workerCancel  context.CancelFunc
	workerWake    chan struct{}
	workerIdle    chan struct{}
	pending       bool
	pendingState  HeadroomState
	pendingPrev   string
	workerWG      sync.WaitGroup
}

// NewGuard constructs a subordinate headroom guard for pool.
func NewGuard(cfg GuardConfig) *Guard {
	reserve := cfg.ReserveFreeBytes
	if reserve <= 0 {
		reserve = DefaultReserveFreeBytes
	}
	maxRep := cfg.MaxReplicaBytes
	if maxRep <= 0 {
		maxRep = DefaultMaxReplicaBytes
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	log := cfg.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	idle := make(chan struct{})
	close(idle)
	return &Guard{
		pool:             cfg.Pool,
		reserveFreeBytes: reserve,
		maxReplicaBytes:  maxRep,
		statfs:           cfg.StatFS,
		headroom:         cfg.Headroom,
		now:              nowFn,
		log:              log,
		lastLevel:        HeadroomOK,
		workerWake:       make(chan struct{}, 1),
		workerIdle:       idle,
	}
}

// Stop stops the guard's coalescing async eviction/shed worker and waits for
// any in-flight disk work to finish cleanly.
func (g *Guard) Stop() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.workerStopped = true
	cancel := g.workerCancel
	g.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	g.workerWG.Wait()
}

// WaitIdle blocks until any pending asynchronous eviction/shedding queued by
// OnHeadroomLevel has completed (or ctx ends).
func (g *Guard) WaitIdle(ctx context.Context) error {
	if g == nil {
		return nil
	}
	for {
		g.mu.Lock()
		idleCh := g.workerIdle
		g.mu.Unlock()
		select {
		case <-idleCh:
			g.mu.Lock()
			stillPending := g.pending
			g.mu.Unlock()
			if !stillPending {
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (g *Guard) currentState() HeadroomState {
	var state HeadroomState
	if g.headroom != nil {
		state = g.headroom()
	}
	if state.Level == "" {
		state.Level = HeadroomOK
	}
	if state.AvailableBytes > 0 {
		state.HasAvailable = true
	}
	if g.statfs != nil && g.pool != nil && g.pool.DataDir() != "" {
		if _, avail, err := g.statfs(g.pool.DataDir()); err == nil && avail >= 0 {
			state.AvailableBytes = avail
			state.HasAvailable = true
		}
	}
	return state
}

func (g *Guard) freeFloor(state HeadroomState) int64 {
	return max(g.reserveFreeBytes, 2*state.RequiredBytes)
}

// OnHeadroomLevel reacts to a sampled headroom state without blocking the
// caller: it updates pause state synchronously under g.mu and schedules any
// low/critical eviction or emergency shed on a single coalescing worker.
func (g *Guard) OnHeadroomLevel(_ context.Context, state HeadroomState) {
	if g == nil || g.pool == nil {
		return
	}
	if state.Level == "" {
		state.Level = HeadroomOK
	}

	g.mu.Lock()
	prev := g.lastLevel
	wasPaused := g.paused
	g.lastLevel = state.Level
	switch state.Level {
	case HeadroomCritical, HeadroomLow:
		g.paused = true
	default:
		g.paused = false
	}

	if state.Level == HeadroomCritical || state.Level == HeadroomLow {
		if !g.workerStopped {
			if !g.workerStarted {
				wCtx, cancel := context.WithCancel(context.Background())
				g.workerStarted = true
				g.workerCancel = cancel
				g.workerWG.Add(1)
				go g.runWorker(wCtx)
			}
			if !g.pending {
				g.pendingPrev = prev
			}
			g.pendingState = state
			g.pending = true
			select {
			case <-g.workerIdle:
				g.workerIdle = make(chan struct{})
			default:
			}
			select {
			case g.workerWake <- struct{}{}:
			default:
			}
		}
		g.mu.Unlock()
		return
	}
	// Clear any stale queued low/critical action now that headroom recovered to ok.
	g.pending = false
	g.mu.Unlock()

	if wasPaused {
		g.log.Info("resumed incoming observability replica sync after storage headroom recovery",
			"level", state.Level,
			"previous_level", prev,
			"available_bytes", state.AvailableBytes)
	}
}

func (g *Guard) runWorker(ctx context.Context) {
	defer g.workerWG.Done()
	defer func() {
		g.mu.Lock()
		g.pending = false
		select {
		case <-g.workerIdle:
		default:
			close(g.workerIdle)
		}
		g.mu.Unlock()
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-g.workerWake:
			for {
				if ctx.Err() != nil {
					return
				}
				g.mu.Lock()
				if !g.pending {
					select {
					case <-g.workerIdle:
					default:
						close(g.workerIdle)
					}
					g.mu.Unlock()
					break
				}
				state := g.pendingState
				prev := g.pendingPrev
				g.pending = false
				g.mu.Unlock()

				if ctx.Err() != nil {
					return
				}
				g.executeLevelAction(ctx, prev, state)
			}
		}
	}
}

func (g *Guard) executeLevelAction(ctx context.Context, prev string, state HeadroomState) {
	switch state.Level {
	case HeadroomCritical:
		freed, removed, err := g.pool.EmergencyShed(ctx)
		if removed > 0 || freed > 0 {
			g.mu.Lock()
			g.lastShedAt = g.now().UTC()
			g.totalFreedByte += freed
			g.mu.Unlock()
		}
		if prev != HeadroomCritical || removed > 0 {
			g.log.Warn("emergency-shed observability replicas due to critical storage headroom",
				"code", messages.ErrorObservabilityReplicaStorageLow,
				"level", state.Level,
				"previous_level", prev,
				"available_bytes", state.AvailableBytes,
				"required_bytes", state.RequiredBytes,
				"freed_bytes", freed,
				"removed_origins", removed,
				"err", err)
		}
	case HeadroomLow:
		floor := g.freeFloor(state)
		var deficit int64
		if state.HasAvailable && state.AvailableBytes < floor {
			deficit = floor - state.AvailableBytes
		}
		var freed int64
		var err error
		if deficit > 0 {
			freed, err = g.pool.EvictOldest(ctx, deficit)
			if freed > 0 {
				g.mu.Lock()
				g.lastEvictAt = g.now().UTC()
				g.totalFreedByte += freed
				g.mu.Unlock()
			}
		}
		if prev != HeadroomLow {
			g.log.Warn("paused incoming observability replica sync due to low storage headroom",
				"code", messages.ErrorObservabilityReplicaStorageLow,
				"level", state.Level,
				"previous_level", prev,
				"available_bytes", state.AvailableBytes,
				"required_bytes", state.RequiredBytes,
				"freed_bytes", freed,
				"err", err)
		}
	}
}

// AdmitWrite verifies whether the receiver can safely accept estGrowth bytes
// of replica data. It returns ErrReplicaStorageLow (HTTP 507) when headroom is
// low or critical, or when free space / replica cap remains insufficient after
// oldest-first eviction.
func (g *Guard) AdmitWrite(ctx context.Context, estGrowth int64) error {
	if g == nil || g.pool == nil {
		return nil
	}
	if estGrowth < 0 {
		estGrowth = 0
	}
	state := g.currentState()
	switch state.Level {
	case HeadroomCritical:
		g.OnHeadroomLevel(ctx, state)
		return ErrReplicaStorageLow
	case HeadroomLow:
		g.OnHeadroomLevel(ctx, state)
		return ErrReplicaStorageLow
	}

	g.mu.Lock()
	wasPaused := g.paused
	prev := g.lastLevel
	g.lastLevel = HeadroomOK
	g.paused = false
	g.mu.Unlock()
	if wasPaused {
		g.log.Info("resumed incoming observability replica sync after storage headroom recovery",
			"level", HeadroomOK,
			"previous_level", prev,
			"available_bytes", state.AvailableBytes)
	}

	floor := g.freeFloor(state)
	used := g.pool.DiskUsageBytes()
	var diskDeficit int64
	if state.HasAvailable && state.AvailableBytes-estGrowth < floor {
		diskDeficit = floor - (state.AvailableBytes - estGrowth)
	}
	var capDeficit int64
	if g.maxReplicaBytes > 0 && used+estGrowth > g.maxReplicaBytes {
		capDeficit = (used + estGrowth) - g.maxReplicaBytes
	}
	deficit := max(diskDeficit, capDeficit)
	if deficit <= 0 {
		return nil
	}

	freed, _ := g.pool.EvictOldest(ctx, deficit)
	if freed > 0 {
		g.mu.Lock()
		g.lastEvictAt = g.now().UTC()
		g.totalFreedByte += freed
		g.mu.Unlock()
	}

	// Re-evaluate after eviction.
	state = g.currentState()
	used = g.pool.DiskUsageBytes()
	if state.Level == HeadroomCritical || state.Level == HeadroomLow {
		return ErrReplicaStorageLow
	}
	if state.HasAvailable && state.AvailableBytes-estGrowth < g.freeFloor(state) {
		return ErrReplicaStorageLow
	}
	if g.maxReplicaBytes > 0 && used+estGrowth > g.maxReplicaBytes {
		return ErrReplicaStorageLow
	}
	return nil
}

// IsCritical reports whether this member's latest headroom state is critical.
func (g *Guard) IsCritical() bool {
	if g == nil {
		return false
	}
	return g.currentState().Level == HeadroomCritical
}

// Snapshot returns a point-in-time diagnostic view of the guard and replica usage.
func (g *Guard) Snapshot() GuardStatus {
	if g == nil {
		return GuardStatus{Level: HeadroomOK}
	}
	g.mu.Lock()
	status := GuardStatus{
		Level:          g.lastLevel,
		Paused:         g.paused,
		LastEvictAt:    g.lastEvictAt,
		LastShedAt:     g.lastShedAt,
		TotalFreedByte: g.totalFreedByte,
	}
	g.mu.Unlock()
	if g.pool != nil {
		status.ReplicaBytes = g.pool.DiskUsageBytes()
		if ids, err := ListOrigins(g.pool.DataDir()); err == nil {
			status.OriginCount = len(ids)
		}
	}
	return status
}
