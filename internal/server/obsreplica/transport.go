package obsreplica

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"gpuworks.ai/gpuworks/internal/server/logstore"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
	"gpuworks.ai/gpuworks/internal/server/uxstore"
	"gpuworks.ai/gpuworks/internal/sqliteutil"
)

// Member-route paths for live observability replication (ADR 0155).
const (
	SyncPathPrefix = "/_member/obs-sync/"
	StatsSyncPath  = SyncPathPrefix + "stats"
)

// Wire limits and compression settings for live observability replication.
const (
	ContentEncodingZstd       = "zstd"
	MaxCompressedBatchBytes   = 16 << 20  // 16 MiB compressed request body
	MaxUncompressedBatchBytes = 64 << 20  // 64 MiB decompressed JSON batch
	MaxStatsSnapshotBytes     = 128 << 20 // 128 MiB decompressed stats.db snapshot
	statsSnapshotTimeout      = 2 * time.Minute
)

// CursorResponse reports a receiver's committed shadow-store cursor for one
// (origin, store) pair, derived directly from the shadow SQLite database,
// together with any evicted-day/timestamp floor so senders skip already-evicted
// historical data.
type CursorResponse struct {
	MetricsRowID            int64                            `json:"metrics_rowid,omitempty"`
	MetricsEvictedThroughMS int64                            `json:"metrics_evicted_through_ms,omitempty"`
	LogsDays                map[string]int64                 `json:"logs_days,omitempty"`
	LogsEvictedThroughDay   string                           `json:"logs_evicted_through_day,omitempty"`
	UXDays                  map[string]uxstore.SyncDayCursor `json:"ux_days,omitempty"`
	UXEvictedThroughDay     string                           `json:"ux_evicted_through_day,omitempty"`
}

// SyncErrorResponse is the structured error payload returned on 507 / 409.
type SyncErrorResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// CompressZstd compresses raw bytes with zstd level 1 (SpeedFastest, ADR 0155).
func CompressZstd(raw []byte) ([]byte, error) {
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
	if err != nil {
		return nil, err
	}
	defer func() { _ = enc.Close() }()
	return enc.EncodeAll(raw, make([]byte, 0, len(raw)/2)), nil
}

// DecompressZstd decompresses a zstd payload while bounding output to maxBytes.
func DecompressZstd(r io.Reader, maxBytes int64) ([]byte, error) {
	dec, err := zstd.NewReader(r, zstd.WithDecoderMaxMemory(uint64(max(maxBytes, 1<<20))))
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	out, err := io.ReadAll(io.LimitReader(dec, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(out)) > maxBytes {
		return nil, fmt.Errorf("decompressed payload exceeds %d bytes", maxBytes)
	}
	return out, nil
}

// Receiver serves /_member/obs-sync/<origin>/<store> and /_member/obs-sync/stats
// on the mTLS member route (ADR 0155 decisions 1, 2, and 4).
type Receiver struct {
	SelfID          func() uint64
	DataDir         string
	Pool            *Pool
	Guard           *Guard
	SnapshotOptions func() sqliteutil.SnapshotOptions
	Log             *slog.Logger

	statsSlot chan struct{}
}

// NewReceiver constructs a Receiver for dataDir and pool.
func NewReceiver(selfID func() uint64, dataDir string, pool *Pool, guard *Guard, log *slog.Logger) *Receiver {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Receiver{
		SelfID:    selfID,
		DataDir:   dataDir,
		Pool:      pool,
		Guard:     guard,
		Log:       log,
		statsSlot: make(chan struct{}, 1),
	}
}

// ServeHTTP dispatches /_member/obs-sync/stats and /_member/obs-sync/<origin>/<store>.
func (rv *Receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if rv == nil || rv.Pool == nil {
		http.Error(w, "observability replica receiver is not configured", http.StatusServiceUnavailable)
		return
	}
	if r.URL.Path == StatsSyncPath {
		rv.serveStatsSnapshot(w, r)
		return
	}
	rel := strings.TrimPrefix(r.URL.Path, SyncPathPrefix)
	originStr, storeName, ok := strings.Cut(rel, "/")
	if !ok || strings.Contains(storeName, "/") {
		http.NotFound(w, r)
		return
	}
	originID, validOrigin := ParseOriginID(originStr)
	if !validOrigin {
		http.Error(w, "invalid origin member id", http.StatusBadRequest)
		return
	}
	if rv.SelfID != nil && originID == rv.SelfID() {
		http.Error(w, "cannot replicate a member to itself", http.StatusBadRequest)
		return
	}
	if _, validStore := ValidReplicaStore(storeName); !validStore {
		http.Error(w, "unknown observability replica store", http.StatusBadRequest)
		return
	}
	if IsRestoredOrigin(rv.Pool.DataDir(), originID) {
		writeSyncError(w, http.StatusConflict, messages.ErrorObservabilityReplicaRestoredConflict,
			"target holds a prior-generation restored archive for this origin")
		return
	}

	switch r.Method {
	case http.MethodGet:
		rv.serveCursor(w, r, originID, storeName)
	case http.MethodPost:
		rv.servePush(w, r, originID, storeName)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (rv *Receiver) serveCursor(w http.ResponseWriter, r *http.Request, originID uint64, storeName string) {
	if rv.Guard != nil {
		if err := rv.Guard.AdmitWrite(r.Context(), 0); errors.Is(err, ErrReplicaStorageLow) {
			writeSyncError(w, http.StatusInsufficientStorage, messages.ErrorObservabilityReplicaStorageLow,
				"receiver storage headroom is low; fail over to another peer")
			return
		}
	}
	cur, err := rv.readCursor(r.Context(), originID, storeName)
	if err != nil {
		rv.Log.Warn("failed to read observability replica cursor", "origin", originID, "store", storeName, "err", err)
		http.Error(w, "failed to read replica cursor", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, cur)
}

func (rv *Receiver) servePush(w http.ResponseWriter, r *http.Request, originID uint64, storeName string) {
	compressed, err := io.ReadAll(io.LimitReader(r.Body, MaxCompressedBatchBytes+1))
	if err != nil {
		http.Error(w, "failed to read sync body", http.StatusBadRequest)
		return
	}
	if int64(len(compressed)) > MaxCompressedBatchBytes {
		http.Error(w, "sync batch exceeds maximum size", http.StatusRequestEntityTooLarge)
		return
	}

	var payload []byte
	switch strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding"))) {
	case ContentEncodingZstd:
		payload, err = DecompressZstd(bytes.NewReader(compressed), MaxUncompressedBatchBytes)
		if err != nil {
			http.Error(w, "invalid zstd sync payload", http.StatusBadRequest)
			return
		}
	case "", "identity":
		payload = compressed
	default:
		http.Error(w, "unsupported content encoding", http.StatusUnsupportedMediaType)
		return
	}

	// Estimate SQLite B-tree/index growth at 2x JSON payload size.
	estGrowth := int64(len(payload)) * 2
	if rv.Guard != nil {
		if err := rv.Guard.AdmitWrite(r.Context(), estGrowth); errors.Is(err, ErrReplicaStorageLow) {
			writeSyncError(w, http.StatusInsufficientStorage, messages.ErrorObservabilityReplicaStorageLow,
				"receiver storage headroom is low; fail over to another peer")
			return
		}
	}

	if err := rv.applyPayload(r.Context(), originID, storeName, payload); err != nil {
		switch {
		case errors.Is(err, ErrRestoredOriginImmutable):
			writeSyncError(w, http.StatusConflict, messages.ErrorObservabilityReplicaRestoredConflict,
				"target holds a prior-generation restored archive for this origin")
		case errors.Is(err, errInvalidBatchPayload),
			errors.Is(err, logstore.ErrInvalidSyncBatch),
			errors.Is(err, uxstore.ErrInvalidSyncBatch):
			http.Error(w, "invalid sync batch payload", http.StatusBadRequest)
		default:
			rv.Log.Warn("failed to apply observability replica batch", "origin", originID, "store", storeName, "err", err)
			http.Error(w, "failed to apply replica batch", http.StatusServiceUnavailable)
		}
		return
	}

	cur, err := rv.readCursor(r.Context(), originID, storeName)
	if err != nil {
		rv.Log.Warn("failed to read updated observability replica cursor", "origin", originID, "store", storeName, "err", err)
		http.Error(w, "applied batch but failed to read cursor", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, cur)
}

var errInvalidBatchPayload = errors.New("invalid sync batch payload")

func (rv *Receiver) applyPayload(ctx context.Context, originID uint64, storeName string, payload []byte) error {
	switch storeName {
	case StoreMetrics:
		var batch tsdb.SyncBatch
		if err := json.Unmarshal(payload, &batch); err != nil {
			return fmt.Errorf("%w: %v", errInvalidBatchPayload, err)
		}
		return rv.Pool.ApplyMetricsBatch(ctx, originID, batch)
	case StoreLogs:
		var batch logstore.SyncBatch
		if err := json.Unmarshal(payload, &batch); err != nil {
			return fmt.Errorf("%w: %v", errInvalidBatchPayload, err)
		}
		return rv.Pool.ApplyLogsBatch(ctx, originID, batch)
	case StoreUX:
		var batch uxstore.SyncBatch
		if err := json.Unmarshal(payload, &batch); err != nil {
			return fmt.Errorf("%w: %v", errInvalidBatchPayload, err)
		}
		return rv.Pool.ApplyUXBatch(ctx, originID, batch)
	default:
		return errInvalidBatchPayload
	}
}

func (rv *Receiver) readCursor(ctx context.Context, originID uint64, storeName string) (CursorResponse, error) {
	floor := rv.Pool.EvictedFloor(originID)
	switch storeName {
	case StoreMetrics:
		rowID, err := rv.Pool.MetricsCursor(originID)
		return CursorResponse{MetricsRowID: rowID, MetricsEvictedThroughMS: floor.MetricsMinTS}, err
	case StoreLogs:
		days, err := rv.Pool.LogsCursors(originID)
		return CursorResponse{LogsDays: days, LogsEvictedThroughDay: floor.LogsDay}, err
	case StoreUX:
		days, err := rv.Pool.UXCursors(ctx, originID)
		return CursorResponse{UXDays: days, UXEvictedThroughDay: floor.UXDay}, err
	default:
		return CursorResponse{}, fmt.Errorf("unknown store %q", storeName)
	}
}

func (rv *Receiver) serveStatsSnapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if rv.Guard != nil && rv.Guard.IsCritical() {
		writeSyncError(w, http.StatusInsufficientStorage, messages.ErrorObservabilityReplicaStorageLow,
			"member storage headroom is critical")
		return
	}
	if rv.DataDir == "" {
		http.NotFound(w, r)
		return
	}
	select {
	case rv.statsSlot <- struct{}{}:
		defer func() { <-rv.statsSlot }()
	default:
		http.Error(w, "stats snapshot already in progress", http.StatusTooManyRequests)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), statsSnapshotTimeout)
	defer cancel()

	srcPath := filepath.Join(rv.DataDir, "stats.db")
	var opts sqliteutil.SnapshotOptions
	if rv.SnapshotOptions != nil {
		opts = rv.SnapshotOptions()
	}
	opts.MaxBytes = MaxStatsSnapshotBytes
	snapPath, _, cleanup, err := sqliteutil.SnapshotFile(ctx, srcPath, rv.DataDir, opts)
	if err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist):
			http.NotFound(w, r)
		case errors.Is(err, sqliteutil.ErrInsufficientHeadroom):
			writeSyncError(w, http.StatusInsufficientStorage, messages.ErrorObservabilityReplicaStorageLow,
				"insufficient disk headroom for stats snapshot")
		case errors.Is(err, sqliteutil.ErrSnapshotTooLarge):
			http.Error(w, "stats snapshot too large", http.StatusRequestEntityTooLarge)
		default:
			rv.Log.Warn("stats.db sync snapshot failed", "err", err)
			http.Error(w, "stats snapshot failed", http.StatusServiceUnavailable)
		}
		return
	}
	defer func() { _ = cleanup() }()

	raw, err := os.ReadFile(snapPath)
	if err != nil {
		http.Error(w, "failed to read stats snapshot", http.StatusServiceUnavailable)
		return
	}
	compressed, err := CompressZstd(raw)
	if err != nil {
		http.Error(w, "failed to compress stats snapshot", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.sqlite3")
	w.Header().Set("Content-Encoding", ContentEncodingZstd)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(compressed)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeSyncError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, SyncErrorResponse{Code: code, Message: msg})
}
