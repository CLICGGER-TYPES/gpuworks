package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ErrClusterRevocationUndelivered is returned by ReleaseExpiredAtAddress when
// Step 3 did not confirm revocation delivery within DeliveryBound so the claim
// handler answers with a retryable 503 CLUSTER_UNAVAILABLE without consuming
// the invitation (ADR 0137 decision 19).
var ErrClusterRevocationUndelivered = errors.New("cluster revocation delivery unconfirmed")

// ClusterEnrollmentDeps are specific to the authenticated cluster bootstrap
// listener. They do not enable multi-member business startup in the main App.
type ClusterEnrollmentDeps struct {
	Store     *store.Store
	Signer    *auth.TokenSigner
	Issuer    ClusterCertificateIssuer
	PublicURL string
	// StorageTier is the cluster's recorded timing profile (empty for the
	// standard one), told to every member that is issued a certificate.
	StorageTier string
	// Membership serves the member list, removal and replacement; nil on a
	// member without a database node of its own, which serves none of them.
	Membership ClusterMembership
	// ReleaseExpiredAtAddress, when non-nil, is called before claiming an
	// invitation at address to release any expired non-member admission
	// occupying that address (ADR 0137 decision 19).
	ReleaseExpiredAtAddress func(ctx context.Context, address string, now time.Time) error
	// LiveMembers, when non-nil, returns live Raft members for validating
	// replacement bindings at invitation issue and claim time (ADR 0137 decision 22).
	LiveMembers func(ctx context.Context) ([]store.ClusterLiveMember, error)
	// CheckAdmissionInUse, when non-nil, reports whether key's admission is
	// still "in use" (database member or within read window) for certificate
	// recovery (ADR 0137 decision 19). Errors are treated conservatively as in use.
	CheckAdmissionInUse func(ctx context.Context, key string, now time.Time) (bool, error)
	// Closure, when non-nil and returning a non-nil refusal, rejects every
	// management-plane request on this router (data superseded, clock skew
	// beyond limit, member not admitted / revoked, or own trust-root negative
	// verdict — ADR 0109 decision 19).
	Closure func() *messages.Refusal
	// ClusterClock, when non-nil, returns the leader-adjusted UTC wall clock
	// used to check management session expiry on this member.
	ClusterClock func() time.Time
	// Proxies is whom the listener trusts to name a request's client in its
	// audit event; nil trusts nobody.
	Proxies *auth.ProxyTrust
}

// ClusterCertificateIssuer owns signing policy and private material. The
// assembly layer loads it explicitly; HTTP handlers only see public outputs.
type ClusterCertificateIssuer interface {
	VerifyIdentity(clusterID, fingerprint string, now time.Time) ([]byte, error)
	CSRKeyFingerprint(csrPEM []byte) (string, error)
	// IssueMemberCertificate signs for the one member certificate lifetime
	// (docs/adr/0119).
	IssueMemberCertificate(csrPEM []byte, admittedKey, address, additionalHost string, now time.Time) ([]byte, error)
}

type clusterEnrollment struct {
	store                   *store.Store
	signer                  *auth.TokenSigner
	authority               ClusterCertificateIssuer
	identity                store.ClusterIdentity
	caPEM                   string
	storageTier             string
	certificateURL          string
	releaseExpiredAtAddress func(ctx context.Context, address string, now time.Time) error
	liveMembers             func(ctx context.Context) ([]store.ClusterLiveMember, error)
	checkAdmissionInUse     func(ctx context.Context, key string, now time.Time) (bool, error)
	clusterClock            func() time.Time
}

// ClusterEnrollmentRouter exposes enrollment's public-certificate operations.
// It must be served over TLS. Reverse-proxy headers cannot supply that proof.
// No handler here returns cluster secrets or starts a database member.
func ClusterEnrollmentRouter(ctx context.Context, d ClusterEnrollmentDeps) (http.Handler, error) {
	if d.Store == nil || d.Signer == nil || d.Issuer == nil {
		return nil, errors.New("cluster enrollment requires store and management authentication")
	}
	endpoint, err := url.Parse(d.PublicURL)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || endpoint.Opaque != "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return nil, errors.New("cluster enrollment requires an explicit HTTPS origin")
	}
	cluster, err := d.Store.ClusterIdentity(ctx)
	if err != nil {
		return nil, err
	}
	if cluster.Protocol != store.ClusterProtocolVersion {
		return nil, errors.New("unsupported cluster enrollment protocol")
	}
	caPEM, err := d.Issuer.VerifyIdentity(cluster.ClusterID, cluster.CAFingerprint, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	a := &clusterEnrollment{
		store:                   d.Store,
		signer:                  d.Signer,
		authority:               d.Issuer,
		identity:                cluster,
		caPEM:                   string(caPEM),
		storageTier:             d.StorageTier,
		certificateURL:          strings.TrimSuffix(d.PublicURL, "/") + "/api/v1/cluster/enrollment/certificate",
		releaseExpiredAtAddress: d.ReleaseExpiredAtAddress,
		liveMembers:             d.LiveMembers,
		checkAdmissionInUse:     d.CheckAdmissionInUse,
		clusterClock:            d.ClusterClock,
	}
	r := chi.NewRouter()
	r.Use(middleware.RequestID, middleware.Recoverer)
	// As on the core router: what writeErr knows of the request, and the
	// write ledger opened where each handler begins, so a refusal after the
	// handler committed is never a 503 (ADR 0147 decision 3 B).
	r.Use(answerScope)
	route := func(r chi.Router, method, pattern string, h http.HandlerFunc) {
		r.Method(method, pattern, openLedger(method, pattern, h))
	}
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if r.TLS == nil || !r.TLS.HandshakeComplete {
				writeProductError(w, http.StatusUpgradeRequired, ErrorClusterTLSRequired, "cluster enrollment requires HTTPS", nil)
				return
			}
			if r.URL.RawQuery != "" {
				writeProductError(w, http.StatusBadRequest, ErrorClusterRequestInvalid, "cluster credentials and parameters must not appear in the URL", nil)
				return
			}
			if d.Closure != nil {
				if refusal := d.Closure(); refusal != nil {
					messages.WriteRefusal(w, refusal)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	})
	// Inviting a member configures the server (ADR 0101 decision 4).
	configure := enrollmentActionWithClock(d.Store, d.Signer, auth.ActionServerConfigure, d.ClusterClock, d.Proxies)
	route(r.With(configure), http.MethodPost, "/api/v1/cluster/invitations", a.invite)
	if d.Membership != nil {
		// Changing the membership configures the server, as inviting a
		// member does (docs/adr/0137 decision 6).
		members := &clusterMembers{membership: d.Membership}
		route(r.With(configure), http.MethodGet, "/api/v1/cluster/members", members.list)
		route(r.With(configure), http.MethodPost, "/api/v1/cluster/members/remove", members.remove)
		route(r.With(configure), http.MethodPost, "/api/v1/cluster/members/replace", members.replace)
	}
	route(r, http.MethodPost, "/api/v1/cluster/enrollment/certificate", a.enroll)
	route(r, http.MethodPost, "/api/v1/cluster/enrollment/certificate/recover", a.recoverCertificate)
	return r, nil
}

func (a *clusterEnrollment) current(w http.ResponseWriter, r *http.Request) bool {
	current, err := a.store.ClusterIdentity(r.Context())
	if err != nil || current.ClusterID != a.identity.ClusterID || current.CAFingerprint != a.identity.CAFingerprint || current.Protocol != a.identity.Protocol {
		// Read only, nothing written yet: a refusal before work (ADR 0147
		// decision 2), registered for each route that calls this and
		// proven by TestEnrollmentIdentityRefusalComesBeforeWork.
		writeUnavailable(w, ErrorClusterUnavailable, "cluster enrollment identity is unavailable", nil)
		return false
	}
	return true
}

func (a *clusterEnrollment) invite(w http.ResponseWriter, r *http.Request) {
	var req dto.ClusterInvitationRequest
	if !decodeClusterRequest(w, r, &req) || !a.current(w, r) {
		return
	}
	seconds := int64(900)
	if req.ValidForSeconds != nil {
		seconds = *req.ValidForSeconds
	}
	if seconds < 1 || seconds > 3600 {
		writeProductError(w, 400, ErrorClusterRequestInvalid, "invitation lifetime must be between 1 and 3600 seconds", nil)
		return
	}
	claims, unavailable, ok := claimsFromRequestWithClock(a.store, a.signer, a.clusterClock, r)
	if unavailable {
		messages.WriteRefusal(w, messages.Retryable(ErrorClusterUnavailable, clusterMembershipRetry, nil, "cluster database is unavailable"))
		return
	}
	if !ok {
		writeProductError(w, 401, ErrorAuthenticationRequired, "authentication required", nil)
		return
	}
	var invitation store.ClusterInvitation
	var token string
	var err error
	if req.ReplacesKeyFingerprint != "" {
		if !clusterMemberKey(req.ReplacesKeyFingerprint) {
			writeProductError(w, http.StatusBadRequest, ErrorClusterRequestInvalid, "replaces_key_fingerprint must be a member key fingerprint", nil)
			return
		}
		var live []store.ClusterLiveMember
		if a.liveMembers != nil {
			live, err = a.liveMembers(r.Context())
			if err != nil {
				messages.WriteRefusal(w, messages.Retryable(ErrorClusterUnavailable, clusterMembershipRetry, nil, "cluster membership is unavailable"))
				return
			}
		}
		invitation, token, err = a.store.IssueClusterInvitationWithReplacement(r.Context(), a.identity.ClusterID, claims.UserID, time.Duration(seconds)*time.Second, req.AuthorizedEnrollmentOrigin, req.ReplacesKeyFingerprint, live)
	} else {
		invitation, token, err = a.store.IssueClusterInvitationWithOrigin(r.Context(), a.identity.ClusterID, claims.UserID, time.Duration(seconds)*time.Second, req.AuthorizedEnrollmentOrigin)
	}
	if err != nil {
		clusterOperationError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, dto.ClusterInvitationResponse{ClusterID: a.identity.ClusterID, CAFingerprint: a.identity.CAFingerprint, Protocol: a.identity.Protocol, EnrollmentURL: a.certificateURL, AuthorizedEnrollmentOrigin: invitation.AuthorizedEnrollmentOrigin, ReplacesKeyFingerprint: invitation.ReplacesKeyFingerprint, Token: token, ExpiresAt: invitation.ExpiresAt})
}

func (a *clusterEnrollment) enroll(w http.ResponseWriter, r *http.Request) {
	var req dto.ClusterCertificateRequest
	if !decodeClusterRequest(w, r, &req) || !a.requestIdentity(w, r, req.ClusterID, req.Protocol) {
		return
	}
	values := r.Header.Values("Authorization")
	if len(values) != 1 || !strings.HasPrefix(values[0], "Bearer ") {
		writeProductError(w, 401, ErrorClusterInvitationRequired, "cluster invitation bearer is required", nil)
		return
	}
	key, err := a.authority.CSRKeyFingerprint([]byte(req.CSRPEM))
	if err != nil {
		invalidClusterCertificate(w)
		return
	}
	address, err := store.NormalizeClusterMemberAddress(req.Address)
	if err != nil {
		invalidClusterCertificate(w)
		return
	}
	if a.releaseExpiredAtAddress != nil {
		if relErr := a.releaseExpiredAtAddress(r.Context(), address, time.Now().UTC()); relErr != nil {
			if errors.Is(relErr, ErrClusterRevocationUndelivered) {
				messages.WriteRefusal(w, messages.Retryable(ErrorClusterUnavailable, clusterMembershipRetry,
					map[string]any{"reason": messages.ClusterUnavailableRevocationUndelivered},
					"previous expired admission was revoked; waiting for cluster members to confirm revocation"))
				return
			}
			var pe *messages.ProductError
			if errors.As(relErr, &pe) && pe.Code() != messages.ErrorClusterMembershipUnavailable && pe.Code() != ErrorClusterUnavailable {
				writeProductError(w, http.StatusForbidden, ErrorClusterAdmissionRejected, "cluster invitation or member admission rejected", nil)
				return
			}
			if errors.Is(relErr, store.ErrClusterAdmissionRejected) || errors.Is(relErr, store.ErrClusterInvitationRejected) {
				writeProductError(w, http.StatusForbidden, ErrorClusterAdmissionRejected, "cluster invitation or member admission rejected", nil)
				return
			}
			messages.WriteRefusal(w, messages.Retryable(ErrorClusterUnavailable, clusterMembershipRetry, nil,
				"cluster membership is temporarily unavailable while releasing expired admissions"))
			return
		}
	}
	var live []store.ClusterLiveMember
	var liveErr error
	if a.liveMembers != nil {
		live, liveErr = a.liveMembers(r.Context())
	}
	admission, err := a.store.ClaimClusterInvitationWithReplacement(r.Context(), req.ClusterID, strings.TrimPrefix(values[0], "Bearer "), key, address, req.EnrollmentOrigin, live, liveErr)
	if err != nil {
		if errors.Is(err, store.ErrClusterLiveMembersUnavailable) {
			messages.WriteRefusal(w, messages.Retryable(ErrorClusterUnavailable, clusterMembershipRetry, nil,
				"live cluster membership is temporarily unavailable to validate replacement binding"))
			return
		}
		clusterOperationError(w, err)
		return
	}
	// Sign only after resolving the administrator-approved host from committed
	// admission and invitation state. If signing fails after an unknown response,
	// the same CSR can recover the public certificate without a new bearer.
	_, approved, err := a.store.ClusterCertificateAuthorization(r.Context(), req.ClusterID, key)
	if err != nil {
		clusterOperationError(w, err)
		return
	}
	certificate, err := a.authority.IssueMemberCertificate([]byte(req.CSRPEM), key, admission.Address, enrollmentOriginHost(approved), time.Now().UTC())
	if err != nil {
		invalidClusterCertificate(w)
		return
	}
	a.writeCertificate(r.Context(), w, http.StatusCreated, admission, certificate)
}

func (a *clusterEnrollment) recoverCertificate(w http.ResponseWriter, r *http.Request) {
	var req dto.ClusterCertificateRecoveryRequest
	if !decodeClusterRequest(w, r, &req) || !a.requestIdentity(w, r, req.ClusterID, req.Protocol) {
		return
	}
	key, err := a.authority.CSRKeyFingerprint([]byte(req.CSRPEM))
	if err != nil {
		invalidClusterCertificate(w)
		return
	}
	// This is intentionally a public-certificate lookup, not member
	// authentication. No secret material may be returned by this operation.
	admission, approved, err := a.store.ClusterCertificateAuthorization(r.Context(), req.ClusterID, key)
	if err != nil {
		clusterOperationError(w, err)
		return
	}
	if a.checkAdmissionInUse != nil {
		// ADR 0137 decision 19: recovery refuses non-member admissions past
		// their read window with 403 CLUSTER_ADMISSION_REJECTED; membership or
		// binding read errors are treated conservatively as in-use.
		if inUse, checkErr := a.checkAdmissionInUse(r.Context(), key, time.Now().UTC()); checkErr == nil && !inUse {
			writeProductError(w, http.StatusForbidden, ErrorClusterAdmissionRejected, "cluster admission read window expired", nil)
			return
		}
	}
	certificate, err := a.authority.IssueMemberCertificate([]byte(req.CSRPEM), key, admission.Address, enrollmentOriginHost(approved), time.Now().UTC())
	if err != nil {
		invalidClusterCertificate(w)
		return
	}
	a.writeCertificate(r.Context(), w, http.StatusOK, admission, certificate)
}

func enrollmentOriginHost(origin string) string {
	if origin == "" {
		return ""
	}
	parsed, _ := url.Parse(origin) // Store returned a canonical persisted origin.
	return parsed.Hostname()
}

func (a *clusterEnrollment) requestIdentity(w http.ResponseWriter, r *http.Request, clusterID string, protocol uint) bool {
	if !a.current(w, r) {
		return false
	}
	if clusterID != a.identity.ClusterID || protocol != a.identity.Protocol {
		writeProductError(w, http.StatusConflict, ErrorClusterIdentityMismatch, "cluster identity or protocol does not match", nil)
		return false
	}
	return true
}

func (a *clusterEnrollment) writeCertificate(ctx context.Context, w http.ResponseWriter, status int, admission store.ClusterAdmission, certificate []byte) {
	replaces, _ := a.store.ClusterAdmissionReplacesKey(ctx, a.identity.ClusterID, admission.KeyFingerprint)
	writeJSON(w, status, dto.ClusterCertificateResponse{ClusterID: a.identity.ClusterID, Protocol: a.identity.Protocol, Address: admission.Address, KeyFingerprint: admission.KeyFingerprint, CertificatePEM: string(certificate), CACertificatePEM: a.caPEM, StorageTier: a.storageTier, ReplacesKeyFingerprint: replaces})
}

func decodeClusterRequest(w http.ResponseWriter, r *http.Request, value any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 96<<10)
	decoder := json.NewDecoder(r.Body)
	var raw json.RawMessage
	if err := decoder.Decode(&raw); err != nil {
		invalidClusterCertificate(w)
		return false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		invalidClusterCertificate(w)
		return false
	}
	if len(raw) == 0 || raw[0] != '{' {
		invalidClusterCertificate(w)
		return false
	}
	decoder = json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		invalidClusterCertificate(w)
		return false
	}
	return true
}

func invalidClusterCertificate(w http.ResponseWriter) {
	writeProductError(w, http.StatusBadRequest, ErrorClusterRequestInvalid, "invalid cluster enrollment request", nil)
}

func clusterOperationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrClusterAdministratorRequired):
		writeProductError(w, http.StatusForbidden, ErrorAdministratorRequired, "administrator role required", nil)
	case errors.Is(err, store.ErrClusterInvitationRejected), errors.Is(err, store.ErrClusterAdmissionRejected):
		writeProductError(w, http.StatusForbidden, ErrorClusterAdmissionRejected, "cluster invitation or member admission rejected", nil)
	case errors.Is(err, store.ErrClusterEnrollmentOriginInvalid):
		writeProductError(w, http.StatusBadRequest, ErrorClusterRequestInvalid, "invalid cluster enrollment origin", nil)
	default:
		var pe *messages.ProductError
		if errors.As(err, &pe) && pe.Code() == messages.ErrorClusterMemberReplacementRefused {
			writeProductError(w, http.StatusConflict, pe.Code(), pe.Error(), pe.Params())
			return
		}
		// A refusal answers as one: nothing ran, or its outcome is unknown
		// once the request may have changed something (ADR 0147 decisions
		// 2 and 3 B). Anything else may have run, as the text says, so it is
		// not a 503 an entry or a client would send again (decision 2).
		var refusal *messages.Refusal
		if errors.As(err, &refusal) {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeProductError(w, http.StatusInternalServerError, ErrorClusterUnavailable, "cluster operation failed; query the existing admission before retrying", nil)
	}
}
