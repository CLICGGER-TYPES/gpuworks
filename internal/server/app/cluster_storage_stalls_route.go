//go:build linux && dqlite

package app

import (
	"encoding/json"
	"errors"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"io"
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
)

// storageStallsWarning reads this process's window; tests replace it.
var storageStallsWarning = cluster.StorageStalls

// memberStorageStalls is this member's storage stall warning as the
// listener question and healthz say it, nil while there is none. The
// recorded tier is read from the installation's file only while the warning
// stands (docs/adr/0125-storage-stalls-against-the-election-timeout.md).
func memberStorageStalls(dataDir string) *enrollment.ClusterStorageStalls {
	return stallsAnswer(storageStallsWarning(func() storagetier.Tier {
		recorded, err := RecordedStorageTier(dataDir)
		if err != nil {
			return ""
		}
		return recorded
	}))
}

func stallsAnswer(w *cluster.StorageStallsWarning) *enrollment.ClusterStorageStalls {
	if w == nil {
		return nil
	}
	out := &enrollment.ClusterStorageStalls{
		Code: w.Code, Tier: string(w.Tier), RecordedTier: string(w.RecordedTier),
		ElectionTimeoutMS: w.ElectionTimeout.Milliseconds(), ThresholdMS: w.Threshold.Milliseconds(),
		LogWriteMaxMS: w.LogWriteMax.Milliseconds(), LoopLateMaxMS: w.LoopLateMax.Milliseconds(),
		OverMinutes: w.OverMinutes, WindowMinutes: w.WindowMinutes,
		SuggestedTier: string(w.SuggestedTier), LimitMS: w.Limit.Milliseconds(), Since: w.Since.UTC(),
	}
	for _, step := range w.Steps {
		out.Steps = append(out.Steps, string(step))
	}
	return out
}

// clusterStorageStallsHandler answers the storage stall question on the
// member's own enrollment listener, to a caller that proves a member key this
// member's transport policy admits. It reads no database, so it answers
// while business is closed. local is this member's own configuration: its
// database path says where its transport policy is.
func clusterStorageStallsHandler(bundle *enrollmentBundle, requests *materials.RequestTracker, local Config) (http.HandlerFunc, error) {
	if requests == nil || bundle == nil || bundle.trust == nil || bundle.dataDir == "" {
		return nil, errors.New("the storage stall question requires an authenticated enrollment identity")
	}
	cfg := Config{DataDir: bundle.dataDir, DBPath: local.DBPath}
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
			http.Error(w, "invalid storage stall question", http.StatusBadRequest)
			return
		}
		body, err := json.Marshal(enrollment.ClusterStorageStallsResponse{StorageStalls: memberStorageStalls(bundle.dataDir)})
		if err != nil {
			http.Error(w, "storage stalls unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(append(body, '\n'))
	}), nil
}
