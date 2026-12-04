//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// registerCertificateRenewal serves the member route that renews the calling
// member's certificate (docs/adr/0119). The caller proves its key with the
// certificate it renews, on this TLS connection; the issuer then confirms the
// key's admission with a fresh replicated write and signs only what that
// admission says: the admitted address and the approved public host, for
// identity.MemberLifetime.
func registerCertificateRenewal(router chi.Router, bundle *enrollmentBundle, st *store.Store, log *slog.Logger) {
	router.Post(enrollment.ClusterCertificateRenewalPath, func(w http.ResponseWriter, r *http.Request) {
		certificate, status, code, err := renewMemberCertificate(r, bundle, st, time.Now().UTC())
		if err != nil {
			if log != nil {
				log.Warn("refused to renew a member certificate", "status", status, "code", code, "err", err)
			}
			messages.WriteHTTPError(w, status, messages.NewProductError(code, err.Error(), nil))
			return
		}
		if log != nil {
			log.Info("renewed a member certificate", "member_key", certificate.key, "address", certificate.address, "not_after", certificate.notAfter)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(enrollment.ClusterCertificateRenewalResponse{CertificatePEM: string(certificate.pem)})
	})
}

type issuedRenewal struct {
	pem          []byte
	key, address string
	notAfter     time.Time
}

func renewMemberCertificate(r *http.Request, bundle *enrollmentBundle, st *store.Store, now time.Time) (issuedRenewal, int, string, error) {
	refused := func(reason string) (issuedRenewal, int, string, error) {
		return issuedRenewal{}, http.StatusForbidden, api.ErrorClusterCertificateRenewalRefused, errors.New(reason)
	}
	invalid := func(reason string) (issuedRenewal, int, string, error) {
		return issuedRenewal{}, http.StatusBadRequest, api.ErrorClusterRequestInvalid, errors.New(reason)
	}
	unavailable := func(reason string) (issuedRenewal, int, string, error) {
		return issuedRenewal{}, http.StatusServiceUnavailable, api.ErrorClusterUnavailable, errors.New(reason)
	}
	if bundle == nil || bundle.trust == nil || bundle.issuer == nil || st == nil {
		return unavailable("this member cannot issue member certificates")
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		return invalid("renewal parameters must not appear in the URL")
	}
	if r.TLS == nil || !r.TLS.HandshakeComplete || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 {
		return refused("renewal requires the member certificate being renewed")
	}
	presented := r.TLS.PeerCertificates[0]
	key, err := bundle.trust.VerifyMember(presented, now)
	if err != nil {
		return refused("the presented member certificate is not valid")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, enrollment.MaxCertificateRenewalRequest+1))
	if err != nil || len(body) > enrollment.MaxCertificateRenewalRequest {
		return invalid("invalid certificate renewal request")
	}
	var request enrollment.ClusterCertificateRenewalRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF {
		return invalid("invalid certificate renewal request")
	}
	csr := []byte(request.CSRPEM)
	if csrKey, err := identity.CSRKeyFingerprint(csr); err != nil || csrKey != key {
		return invalid("the CSR is not for the key that authenticated this request")
	}
	// A key this member already reads as not admitted (revoked, or never
	// admitted) is refused by a read, before it can queue a replicated write:
	// a revoked member keeps a certificate that chains until it expires and
	// could otherwise fill the writer with refused grants.
	if _, err := st.ClusterAdmissionForVerifiedKey(r.Context(), bundle.info.ClusterID, key); errors.Is(err, store.ErrClusterAdmissionRejected) {
		return refused("the member is no longer admitted")
	}
	// A read can succeed while the cluster has lost its majority; issuing a
	// credential takes a write that a majority confirms, as private material
	// does.
	grantCtx, cancel := context.WithTimeout(r.Context(), materialAuthorizationGrantTimeout)
	grant, err := st.GrantClusterMaterials(grantCtx, bundle.info.ClusterID, key)
	cancel()
	if errors.Is(err, store.ErrClusterAdmissionRejected) {
		return refused("the member is no longer admitted")
	} else if err != nil {
		return unavailable("the member's admission could not be confirmed")
	}
	admission, approved, err := st.ClusterCertificateAuthorization(r.Context(), bundle.info.ClusterID, key)
	if errors.Is(err, store.ErrClusterAdmissionRejected) || errors.Is(err, store.ErrClusterEnrollmentOriginInvalid) || errors.Is(err, store.ErrClusterIdentityConflict) {
		return refused("the member is no longer admitted")
	} else if err != nil {
		return unavailable("the member's admission could not be read")
	}
	if admission.Address != grant.Address {
		return unavailable("the member's admission changed during renewal")
	}
	host, _, err := net.SplitHostPort(admission.Address)
	if err != nil || presented.VerifyHostname(host) != nil {
		return refused("the admitted address is not the presented certificate's")
	}
	additional := ""
	if approved != "" {
		if origin, err := url.Parse(approved); err == nil {
			additional = origin.Hostname()
		}
	}
	certificate, err := bundle.issuer.IssueMemberCertificate(csr, key, admission.Address, additional, now)
	if err != nil {
		return unavailable("the cluster authority could not issue the renewal")
	}
	renewed, err := identity.ParseMemberCertificate(certificate)
	if err != nil {
		return unavailable("the cluster authority issued an unreadable renewal")
	}
	// Peers reach this member at every host its certificate names. A renewal
	// that dropped one would cut them off, so it is not issued.
	if !identity.CertificateCoversHosts(presented, renewed) {
		return refused("the member's admission no longer covers every host of its certificate")
	}
	return issuedRenewal{pem: certificate, key: key, address: admission.Address, notAfter: renewed.NotAfter}, http.StatusOK, "", nil
}
