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

// memberRouteObservation snapshots this member's existing verdict on the
// member route to the database leader (memberReachVerdict, ADR 0106) without
// issuing any new probe.
func (r *memberRuntime) memberRouteObservation() *enrollment.ClusterMemberRoute {
	if r == nil || r.reach == nil {
		return nil
	}
	reach := r.reach.current()
	if reach == nil || reach.leader == 0 {
		return nil
	}
	out := &enrollment.ClusterMemberRoute{
		LeaderID: reach.leader,
		Down:     reach.down,
		Failures: reach.failures,
	}
	if reach.down {
		out.Refusal = refusalLeaderUnreachable
	}
	if !reach.failingSince.IsZero() {
		since := reach.failingSince.UTC()
		out.FailingSince = &since
	}
	return out
}

func (a *App) memberRouteObservation() func() *enrollment.ClusterMemberRoute {
	if rt, ok := a.ha.(*memberRuntime); ok && rt != nil {
		return rt.memberRouteObservation
	}
	return nil
}

// clusterMemberRouteHandler answers POST /_cluster/member-route on the
// member's enrollment listener so cluster-status and ClusterObservation on any
// member can read this member's existing member-route reachability verdict
// without issuing a separate probe (GWKS-932).
func clusterMemberRouteHandler(bundle *enrollmentBundle, requests *materials.RequestTracker, local Config, live func() *enrollment.ClusterMemberRoute) (http.HandlerFunc, error) {
	if requests == nil || bundle == nil || bundle.trust == nil || bundle.dataDir == "" {
		return nil, errors.New("the member route question requires an authenticated enrollment identity")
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
			http.Error(w, "invalid member route question", http.StatusBadRequest)
			return
		}
		var answer *enrollment.ClusterMemberRoute
		if live != nil {
			answer = live()
		}
		body, err := json.Marshal(enrollment.ClusterMemberRouteResponse{MemberRoute: answer})
		if err != nil {
			http.Error(w, "member route unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(append(body, '\n'))
	}), nil
}
