//go:build linux && dqlite

package app

import (
	"context"
	"encoding/json"
	"errors"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/obsreplica"
	"gpuworks.ai/gpuworks/internal/sqliteutil"
)

// clusterObsSnapshotTimeout bounds one online VACUUM INTO snapshot and its
// streaming transfer over the enrollment listener.
const clusterObsSnapshotTimeout = 5 * time.Minute

// clusterObsSnapshotOptions overrides snapshot options in tests (nil uses defaults).
var clusterObsSnapshotOptions func() sqliteutil.SnapshotOptions

// clusterObservabilitySnapshotHandler serves POST /_cluster/observability/snapshot
// on the member enrollment listener (ADR 0155 decision 3). It authenticates
// callers against the cluster CA and this member's local transport policy
// (working while business is closed and without a leader), enforces a single
// concurrency slot, checks disk headroom, runs online VACUUM INTO into a
// private scratch directory, streams the compacted SQLite file, and cleans up.
func clusterObservabilitySnapshotHandler(bundle *enrollmentBundle, requests *materials.RequestTracker, local Config, log *slog.Logger, headroom ...func() *enrollment.ClusterStorageHeadroom) (http.HandlerFunc, error) {
	if requests == nil || bundle == nil || bundle.trust == nil || bundle.dataDir == "" {
		return nil, errors.New("cluster observability snapshot requires an authenticated enrollment identity")
	}
	var liveHeadroom func() *enrollment.ClusterStorageHeadroom
	if len(headroom) > 0 {
		liveHeadroom = headroom[0]
	}
	cfg := Config{DataDir: bundle.dataDir, DBPath: local.DBPath, LogFile: local.LogFile}
	slot := make(chan struct{}, 1)
	return requests.Wrap(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "member authentication rejected", http.StatusForbidden)
			return
		}
		requester, err := bundle.trust.VerifyMember(r.TLS.PeerCertificates[0], time.Now().UTC())
		if err != nil || !clusterDiagnosticsAdmitted(cfg, bundle, requester) {
			http.Error(w, "member authentication rejected", http.StatusForbidden)
			return
		}
		var req enrollment.ClusterObservabilitySnapshotRequest
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<10))
		if err != nil || json.Unmarshal(data, &req) != nil || req.MaxBytes < 0 {
			http.Error(w, "invalid observability snapshot request", http.StatusBadRequest)
			return
		}
		var srcPath string
		if req.OriginID > 0 {
			if _, ok := obsreplica.ValidReplicaStore(req.Store); !ok {
				http.Error(w, "unknown observability replica store", http.StatusBadRequest)
				return
			}
			if obsreplica.IsRestoredOrigin(bundle.dataDir, req.OriginID) {
				http.Error(w, "observability live replica not present", http.StatusNotFound)
				return
			}
			srcPath, err = obsreplica.StorePath(bundle.dataDir, req.OriginID, req.Store)
			if err != nil {
				http.Error(w, "invalid observability replica request", http.StatusBadRequest)
				return
			}
		} else {
			filename, ok := obsreplica.ValidStore(req.Store)
			if !ok {
				http.Error(w, "unknown observability store", http.StatusBadRequest)
				return
			}
			srcPath = filepath.Join(bundle.dataDir, filename)
		}
		if liveHeadroom != nil {
			if h := liveHeadroom(); h != nil && h.Level == string(cluster.HeadroomCritical) {
				log.Warn("cluster observability snapshot refused at critical storage headroom",
					"store", req.Store, "origin", req.OriginID, "requester", requester,
					"available_bytes", h.AvailableBytes, "required_bytes", h.RequiredBytes)
				http.Error(w, "storage headroom is critical; snapshot refused", http.StatusInsufficientStorage)
				return
			}
		}
		select {
		case slot <- struct{}{}:
			defer func() { <-slot }()
		default:
			http.Error(w, "an observability snapshot is already in progress", http.StatusTooManyRequests)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), clusterObsSnapshotTimeout)
		defer cancel()
		controller := http.NewResponseController(w)
		// Clear the enrollment listener's short default write deadline before
		// running VACUUM INTO so slow snapshots and error responses are bounded
		// by clusterObsSnapshotTimeout instead of 15s.
		_ = controller.SetWriteDeadline(time.Now().Add(clusterObsSnapshotTimeout))
		stop := context.AfterFunc(ctx, func() {
			_ = controller.SetWriteDeadline(time.Now())
		})
		defer stop()

		var opts sqliteutil.SnapshotOptions
		if clusterObsSnapshotOptions != nil {
			opts = clusterObsSnapshotOptions()
		}
		opts.MaxBytes = req.MaxBytes
		snapPath, size, cleanup, err := sqliteutil.SnapshotFile(ctx, srcPath, bundle.dataDir, opts)
		if err != nil {
			switch {
			case errors.Is(err, os.ErrNotExist):
				http.Error(w, "observability store not present", http.StatusNotFound)
			case errors.Is(err, sqliteutil.ErrInsufficientHeadroom):
				log.Warn("cluster observability snapshot refused for low disk headroom", "store", req.Store, "requester", requester, "err", err)
				http.Error(w, "insufficient disk headroom for snapshot", http.StatusInsufficientStorage)
			case errors.Is(err, sqliteutil.ErrSnapshotTooLarge):
				http.Error(w, "observability snapshot exceeds max_bytes", http.StatusRequestEntityTooLarge)
			default:
				log.Warn("cluster observability snapshot failed", "store", req.Store, "requester", requester, "err", err)
				http.Error(w, "observability snapshot failed", http.StatusServiceUnavailable)
			}
			return
		}
		defer func() { _ = cleanup() }()

		file, err := os.Open(snapPath)
		if err != nil {
			log.Warn("cluster observability snapshot open failed", "store", req.Store, "err", err)
			http.Error(w, "observability snapshot unreadable", http.StatusServiceUnavailable)
			return
		}
		defer func() { _ = file.Close() }()

		w.Header().Set("Content-Type", "application/vnd.sqlite3")
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.Header().Set("Cache-Control", "no-store")
		if req.OriginID > 0 {
			w.Header().Set(enrollment.ClusterObservabilityOriginHeader, strconv.FormatUint(req.OriginID, 10))
		}
		w.WriteHeader(http.StatusOK)

		written, err := io.Copy(w, io.LimitReader(file, size))
		if err != nil || written != size {
			log.Warn("cluster observability snapshot stream ended early", "store", req.Store, "requester", requester, "written", written, "size", size, "err", err)
			panic(http.ErrAbortHandler)
		}
	}), nil
}

// registerClusterObservabilitySnapshot mounts the observability snapshot route
// on the member's enrollment listener.
func registerClusterObservabilitySnapshot(router chi.Router, bundle *enrollmentBundle, requests *materials.RequestTracker, local Config, log *slog.Logger, headroom ...func() *enrollment.ClusterStorageHeadroom) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	handler, err := clusterObservabilitySnapshotHandler(bundle, requests, local, log, headroom...)
	if err != nil {
		log.Error("cluster observability snapshot route is not served", "err", err)
		return
	}
	router.Post(enrollment.ClusterObservabilitySnapshotPath, handler)
}
