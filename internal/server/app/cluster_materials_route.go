//go:build linux && dqlite

package app

import (
	"encoding/json"
	"errors"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"io"
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/server/enrollment"
)

// clusterMaterialsHandler answers the materials question on the member's own
// enrollment listener, to a caller that proves a member key this member's
// transport policy admits. It reads only in-memory gap state, never the
// database, so it answers while business is closed (ADR 0148 decisions 4
// and 6).
func clusterMaterialsHandler(bundle *enrollmentBundle, requests *materials.RequestTracker, local Config, read func() *enrollment.ClusterMemberMaterials) (http.HandlerFunc, error) {
	if requests == nil || bundle == nil || bundle.trust == nil || bundle.dataDir == "" {
		return nil, errors.New("the materials question requires an authenticated enrollment identity")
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
			http.Error(w, "invalid materials question", http.StatusBadRequest)
			return
		}
		var materials *enrollment.ClusterMemberMaterials
		if read != nil {
			materials = read()
		}
		body, err := json.Marshal(enrollment.ClusterMaterialsResponse{Materials: materials})
		if err != nil {
			http.Error(w, "materials unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(append(body, '\n'))
	}), nil
}
