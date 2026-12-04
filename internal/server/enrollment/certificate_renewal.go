package enrollment

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
)

// ClusterCertificateRenewalPath is the member route that renews the calling
// member's certificate (docs/adr/0119). The caller authenticates with the
// certificate it renews, so it must call before that certificate expires.
const ClusterCertificateRenewalPath = "/_cluster/certificate-renewal"

// MaxCertificateRenewalRequest bounds the request body: one CSR.
const MaxCertificateRenewalRequest = 8 << 10

// ClusterCertificateRenewalRequest carries a CSR for the key the caller
// authenticated with. Nothing else is taken from the caller: the hosts and
// the lifetime come from the cluster's admission of that key.
type ClusterCertificateRenewalRequest struct {
	CSRPEM string `json:"csr_pem"`
}

// ClusterCertificateRenewalResponse is the renewed public certificate.
type ClusterCertificateRenewalResponse struct {
	CertificatePEM string `json:"certificate_pem"`
}

// ErrCertificateRenewalRefused is the issuer's verdict that the caller may
// not have a certificate: its admission is revoked or no longer matches the
// certificate it presented. Retrying does not change it.
var ErrCertificateRenewalRefused = errors.New("cluster refused to renew the member certificate")

// RenewClusterCertificate asks the member that owns expectedPeerKey to renew
// this member's certificate, authenticating with that certificate. The
// renewal is returned only if it is valid at now under trust, binds the same
// key and covers every host the current certificate covers.
func (c *Client) RenewClusterCertificate(ctx context.Context, certificatePEM, keyPEM []byte, trust *identity.Trust, expectedPeerKey string, now time.Time) ([]byte, error) {
	if trust == nil || expectedPeerKey == "" {
		return nil, errors.New("certificate renewal requires the pinned authority and the issuer's key")
	}
	current, err := identity.NewMemberCertificate(trust, certificatePEM, keyPEM, now, identity.MemberCertificateOptions{})
	if err != nil {
		return nil, err
	}
	csr, err := identity.NewMemberCSR(keyPEM)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(ClusterCertificateRenewalRequest{CSRPEM: string(csr)})
	if err != nil {
		return nil, err
	}
	data, err := c.memberRequestForPeerWithBody(ctx, certificatePEM, keyPEM, ClusterCertificateRenewalPath, body, maxCertificateResponse, expectedPeerKey, http.StatusOK)
	if err != nil {
		var status *StatusError
		if errors.As(err, &status) && status.Code == http.StatusForbidden {
			return nil, errors.Join(ErrCertificateRenewalRefused, err)
		}
		return nil, err
	}
	var response ClusterCertificateRenewalResponse
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&response); err != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid certificate renewal response")
	}
	renewed := []byte(response.CertificatePEM)
	if pair, err := tls.X509KeyPair(renewed, keyPEM); err != nil || len(pair.Certificate) != 1 {
		return nil, errors.New("renewed certificate does not hold exactly one certificate for this member's key")
	}
	if err := current.Replace(renewed, now); err != nil {
		if leaf, parseErr := identity.ParseMemberCertificate(renewed); parseErr == nil && now.Before(leaf.NotBefore) {
			return nil, fmt.Errorf("renewed certificate is valid from %s, after this member's clock (%s): the clock is behind the issuer's: %w", leaf.NotBefore.Format(time.RFC3339), now.Format(time.RFC3339), err)
		}
		return nil, err
	}
	return renewed, nil
}
