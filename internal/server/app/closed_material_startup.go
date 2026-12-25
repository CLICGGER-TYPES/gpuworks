//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The facts listener precedes Store classification and receiver construction.
// Known material and peer enrollment routes must deny temporarily rather than
// advertise a missing route (404), which would cause joining members to abort
// instead of retrying. Discovery authenticates this denial; it grants no
// material or enrollment authority. A member that awaits a cluster upgrade
// says so on material denials (hold).
func registerClosedMaterialUnavailable(router chi.Router, bundle *enrollmentBundle, session joinedRaftSession, requests *materials.RequestTracker, hold *clusterUpgradeHold) {
	reader, supported := session.(quorumDiscoveryReader)
	expected := store.ClusterIdentity{ClusterID: bundle.info.ClusterID, CAFingerprint: bundle.info.CAFingerprint, Protocol: bundle.info.Protocol}
	denyMaterial := requests.Wrap(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if digest := chi.URLParam(r, "digest"); digest != "" && !materials.ValidDigest(digest) {
			http.NotFound(w, r)
			return
		}
		refuse := func(w http.ResponseWriter) {
			refuseUnstartedMaterialReceiver(w, hold)
		}
		if !authenticateClosedStartupPeer(w, r, bundle, reader, supported, expected, refuse) {
			return
		}
		refuse(w)
	})
	denyPeer := requests.Wrap(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !authenticateClosedStartupPeer(w, r, bundle, reader, supported, expected, refuseUnstartedPeerEnrollment) {
			return
		}
		if digest := chi.URLParam(r, "digest"); digest != "" && !materials.ValidDigest(digest) {
			http.Error(w, "invalid catalog digest", http.StatusBadRequest)
			return
		}
		refuseUnstartedPeerEnrollment(w)
	})

	router.Post(materials.BatchPath, denyMaterial)
	for _, method := range []string{http.MethodHead, http.MethodGet, http.MethodPost} {
		router.Method(method, materials.ReplicaPath+"/{digest}", denyMaterial)
	}
	router.Get(materials.PackagePath+"/{digest}", denyMaterial)
	for _, action := range []string{"verify", "materialize", "installed"} {
		router.Post(materials.ManifestPath+"/{digest}/"+action, denyMaterial)
	}

	for _, path := range []string{
		enrollment.CatalogPackagesPath,
		enrollment.CatalogPackagesPath + "/{digest}",
		enrollment.TransportPolicyPath,
		enrollment.TransportAuthorizationPath,
		enrollment.ClusterMembershipPath,
		enrollment.ClusterEnrollmentOriginPath,
		enrollment.SecretsPath,
		enrollment.ClusterCertificateRenewalPath,
		enrollment.AdmissionMemberIDPath,
		enrollment.BaselinePath,
		enrollment.ClearAddressPath,
		enrollment.MemberLeavePath,
		enrollment.ReplacementPath,
	} {
		router.Post(path, denyPeer)
	}
}

// authenticateClosedStartupPeer verifies an mTLS peer during the
// pre-classification closed startup window using the read-only discovery
// snapshot. When it returns false, it has already written the HTTP response.
func authenticateClosedStartupPeer(
	w http.ResponseWriter,
	r *http.Request,
	bundle *enrollmentBundle,
	reader quorumDiscoveryReader,
	supported bool,
	expected store.ClusterIdentity,
	onUnavailable func(http.ResponseWriter),
) bool {
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		http.Error(w, "invalid material request", http.StatusBadRequest)
		return false
	}
	if r.TLS == nil || !r.TLS.HandshakeComplete || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 {
		http.Error(w, "member authentication required", http.StatusUnauthorized)
		return false
	}
	leaf := r.TLS.PeerCertificates[0]
	key, err := bundle.trust.VerifyMember(leaf, time.Now().UTC())
	if err != nil {
		http.Error(w, "member authentication rejected", http.StatusForbidden)
		return false
	}
	if !supported {
		onUnavailable(w)
		return false
	}
	ctx, cancel := context.WithTimeout(r.Context(), store.ClusterMembershipGrantTimeout)
	defer cancel()
	admission, members, err := reader.ReadQuorumDiscoveryForCluster(ctx, expected, key)
	if err != nil {
		if errors.Is(err, store.ErrClusterAdmissionRejected) || errors.Is(err, store.ErrClusterIdentityConflict) {
			http.Error(w, "member authentication rejected", http.StatusForbidden)
			return false
		}
		onUnavailable(w)
		return false
	}
	if admission.KeyFingerprint != key || admission.RevokedAt != nil || !factsCertificateCovers(leaf, admission.Address) {
		http.Error(w, "member authentication rejected", http.StatusForbidden)
		return false
	}
	provider := bundle.leaf()
	providerKey, err := bundle.trust.VerifyMember(provider, time.Now().UTC())
	if err != nil {
		onUnavailable(w)
		return false
	}
	matches := 0
	for _, member := range members {
		if member.KeyFingerprint == providerKey && factsCertificateCovers(provider, member.Address) {
			matches++
		}
	}
	if matches != 1 {
		http.Error(w, "member identity rejected", http.StatusForbidden)
		return false
	}
	return true
}

// refuseUnstartedMaterialReceiver answers an authenticated member while this
// member is closed: there is no receiver, so no byte was inspected, and the
// label lets the sender treat this member as unavailable instead of as a
// verdict on its material. A member that awaits a cluster upgrade also says
// that (ADR 0109 decision 13 rule 1), with the same label.
func refuseUnstartedMaterialReceiver(w http.ResponseWriter, hold *clusterUpgradeHold) {
	w.Header().Set(materials.MaterialRefusalHeader, materials.MaterialRefusalNotStarted)
	materials.MarkAwaitingUpgrade(w, hold)
	http.Error(w, "material receiver unavailable", http.StatusServiceUnavailable)
}

// refuseUnstartedPeerEnrollment answers an authenticated peer or joining
// member while this member is still in pre-classification closed startup with
// a retryable 503 refusal carrying Retry-After and CLUSTER_UNAVAILABLE.
func refuseUnstartedPeerEnrollment(w http.ResponseWriter) {
	messages.WriteRefusal(w, messages.Retryable(
		api.ErrorClusterUnavailable,
		proto.ConnectRetryAfterSeconds*time.Second,
		nil,
		"cluster member enrollment is starting up",
	))
}
