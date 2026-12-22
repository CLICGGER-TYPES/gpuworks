//go:build linux && dqlite

package materials

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// Bundle is the member enrollment identity view required by cluster material
// transport, verification, replication, and holder routes.
type Bundle struct {
	DataDir       string
	ClusterID     string
	CAFingerprint string
	Protocol      uint
	PublicURL     string
	Trust         *identity.Trust
	Presented     func() (tls.Certificate, bool)
}

// HasCertificate reports whether the bundle presents a member certificate.
func (b *Bundle) HasCertificate() bool {
	if b == nil || b.Presented == nil {
		return false
	}
	_, ok := b.Presented()
	return ok
}

// Leaf is the member certificate presented now; nil when there is none.
func (b *Bundle) Leaf() *x509.Certificate {
	if b == nil || b.Presented == nil {
		return nil
	}
	pair, ok := b.Presented()
	if !ok {
		return nil
	}
	return pair.Leaf
}

// GetClientCertificate presents the current member certificate on a client
// connection so renewals reach every later dial.
func (b *Bundle) GetClientCertificate(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
	if b == nil || b.Presented == nil {
		return nil, errors.New("member has no certificate to present")
	}
	pair, ok := b.Presented()
	if !ok {
		return nil, errors.New("member has no certificate to present")
	}
	return &pair, nil
}

// UpgradeHold is the narrow view of a member's cluster upgrade hold needed by
// material eligibility and material transport refusals (ADR 0109 decision 13).
type UpgradeHold interface {
	AwaitsUpgrade() bool
	Renewed(blocked, verdict bool, peers []RenewalPeerOutcome)
	Verdict(cause materialmodel.AdmissionCloseCause)
}

// MaterialAwaitingHeader rides on a material refusal of a member that awaits a
// cluster upgrade.
const (
	MaterialAwaitingHeader         = "X-Gpuworks-Material-Awaiting"
	MaterialAwaitingClusterUpgrade = "cluster-upgrade"
)

// ErrCandidateMaterialNoMajority reports that too few peers voted in a
// candidate material proof.
var ErrCandidateMaterialNoMajority = errors.New("candidate material copies do not form a majority")

// MaterialOfSource names the source member whose material a proof step was
// checking when err occurred.
type MaterialOfSource struct {
	Source uint64
	Err    error
}

func (e *MaterialOfSource) Error() string {
	return fmt.Sprintf("material of member %d: %v", e.Source, e.Err)
}

func (e *MaterialOfSource) Unwrap() error { return e.Err }

// SameBootstrapMaterialPointers reports whether two manifest pointer lists
// describe the exact same publications in the same order.
func SameBootstrapMaterialPointers(before, after []materialmodel.MaterialManifestRecord) bool {
	if len(before) != len(after) {
		return false
	}
	for i, pointer := range before {
		current := after[i]
		if pointer.SourceMemberID != current.SourceMemberID || pointer.ClusterID != current.ClusterID || pointer.SourceKey != current.SourceKey || pointer.Digest != current.Digest || pointer.Bytes != current.Bytes || !pointer.RecordedAt.Equal(current.RecordedAt) {
			return false
		}
	}
	return true
}

// MaterialAuthorizationGrantTimeout bounds one enrollment material grant write.
const MaterialAuthorizationGrantTimeout = 1500 * time.Millisecond

// MemberRequestShape answers whether r has the shape every member material
// request has: no query, a verified client certificate on this TLS connection,
// and, when emptyBody, no request body. It writes the error response when not.
func MemberRequestShape(w http.ResponseWriter, r *http.Request, emptyBody bool) bool {
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		http.Error(w, "invalid material request", http.StatusBadRequest)
		return false
	}
	if r.TLS == nil || !r.TLS.HandshakeComplete || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 {
		http.Error(w, "member authentication required", http.StatusUnauthorized)
		return false
	}
	if emptyBody {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1))
		if err != nil || len(body) != 0 {
			http.Error(w, "material request must be empty", http.StatusBadRequest)
			return false
		}
	}
	return true
}

// AuthorizeEnrollmentMember authorizes an authenticated cluster member request
// against the replicated admission table before invoking next.
func AuthorizeEnrollmentMember(bundle *Bundle, repo materialmodel.Repo, emptyBody bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !MemberRequestShape(w, r, false) {
			return
		}
		leaf := r.TLS.PeerCertificates[0]
		key, err := bundle.Trust.VerifyMember(leaf, time.Now().UTC())
		if err != nil {
			http.Error(w, "member authentication rejected", http.StatusForbidden)
			return
		}
		if emptyBody {
			body, err := io.ReadAll(io.LimitReader(r.Body, 1))
			if err != nil || len(body) != 0 {
				http.Error(w, "material request must be empty", http.StatusBadRequest)
				return
			}
		}
		grantCtx, cancelGrant := context.WithTimeout(r.Context(), MaterialAuthorizationGrantTimeout)
		grant, err := repo.GrantClusterMaterials(grantCtx, bundle.ClusterID, key)
		cancelGrant()
		if err != nil {
			status := http.StatusServiceUnavailable
			if errors.Is(err, materialmodel.ErrClusterAdmissionRejected) {
				status = http.StatusForbidden
			} else {
				w.Header().Set(MaterialRefusalHeader, MaterialRefusalAuthorization)
			}
			http.Error(w, "material authorization unavailable", status)
			return
		}
		host, _, err := net.SplitHostPort(grant.Address)
		if err != nil || leaf.VerifyHostname(host) != nil {
			http.Error(w, "member address rejected", http.StatusForbidden)
			return
		}
		if r.Context().Err() != nil {
			return
		}
		next(w, r)
	}
}
