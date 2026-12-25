//go:build linux && dqlite

package app

import (
	"encoding/json"
	"errors"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"io"
	"net/http"
	"path/filepath"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
)

// clusterStorageHeadroomHandler answers POST /_cluster/storage-headroom on the
// member's enrollment listener so cluster-status and ClusterObservation can
// read each member's data directory headroom even while business is closed
// (ADR 0109 decision 7).
func clusterStorageHeadroomHandler(bundle *enrollmentBundle, requests *materials.RequestTracker, local Config, live func() *enrollment.ClusterStorageHeadroom) (http.HandlerFunc, error) {
	if requests == nil || bundle == nil || bundle.trust == nil || bundle.dataDir == "" {
		return nil, errors.New("the storage headroom question requires an authenticated enrollment identity")
	}
	cfg := Config{DataDir: bundle.dataDir, DBPath: local.DBPath}
	dbPath := local.DBPath
	if dbPath == "" {
		dbPath = filepath.Join(bundle.dataDir, "gpuworks.db")
	}
	raftDir := dbPath + ".dqlite"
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
		if _, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 1<<10)); err != nil {
			http.Error(w, "invalid storage headroom question", http.StatusBadRequest)
			return
		}
		var answer *enrollment.ClusterStorageHeadroom
		if live != nil {
			answer = live()
		}
		if answer == nil {
			if h, err := cluster.SampleStorageHeadroom(bundle.dataDir, raftDir, diagnostics.FilesystemUsage, nil); err == nil {
				answer = &enrollment.ClusterStorageHeadroom{
					Level:          string(h.Level),
					AvailableBytes: h.AvailableBytes,
					TotalBytes:     h.TotalBytes,
					RequiredBytes:  h.RequiredBytes,
					CriticalBytes:  h.CriticalBytes,
					SampledAt:      h.SampledAt,
				}
			}
		}
		body, err := json.Marshal(enrollment.ClusterStorageHeadroomResponse{StorageHeadroom: answer})
		if err != nil {
			http.Error(w, "storage headroom unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(append(body, '\n'))
	}), nil
}
