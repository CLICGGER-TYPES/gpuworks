//go:build linux && dqlite

package app

import (
	"encoding/json"
	"errors"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"io"
	"net/http"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/enrollment"
)

// clusterBuildHandler answers the cluster build question on the member's own
// enrollment listener, to a caller that proves a member key this member's
// transport policy admits. It reads only in-memory process state, never the
// database, so it answers while business is closed (ADR 0151 decision 6).
func clusterBuildHandler(bundle *enrollmentBundle, requests *materials.RequestTracker, local Config, read func() enrollment.ClusterBuildResponse) (http.HandlerFunc, error) {
	if requests == nil || bundle == nil || bundle.trust == nil || bundle.dataDir == "" {
		return nil, errors.New("the cluster build question requires an authenticated enrollment identity")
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
			http.Error(w, "invalid cluster build question", http.StatusBadRequest)
			return
		}
		var answer enrollment.ClusterBuildResponse
		if read != nil {
			answer = read()
		}
		answer.Build = strings.TrimSpace(answer.Build)
		if answer.Build == "" {
			answer.Build = memberBuild()
		}
		body, err := json.Marshal(answer)
		if err != nil {
			http.Error(w, "cluster build unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(append(body, '\n'))
	}), nil
}

// clusterBuildString returns the build string this member reports over
// /_cluster/build and compares against peers (ADR 0151 decision 6).
func (a *App) clusterBuildString() string {
	if a != nil {
		if runtime, ok := a.ha.(*memberRuntime); ok {
			if b := strings.TrimSpace(runtime.ownBuild()); b != "" {
				return b
			}
		}
	}
	return memberBuild()
}

// memberBuildObservation reports this closed member's build identity and
// whether a business generation is currently active or draining on it.
func (a *App) memberBuildObservation() enrollment.ClusterBuildResponse {
	return enrollment.ClusterBuildResponse{
		Build:        a.clusterBuildString(),
		BusinessOpen: a != nil && a.currentClosedBusiness() != nil,
	}
}
