// Package enrollment implements authenticated bootstrap requests. It does not
// start the application, change Raft membership or persist private material.
package enrollment

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"reflect"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
)

const certificatePath = "/api/v1/cluster/enrollment/certificate"
const maxCertificateResponse = 128 << 10

type Client struct {
	endpoint, clusterID, pin string
	http                     *http.Client
}

// NewClient pins the destination before any invitation is sent. EnrollmentURL
// comes from the administrator's invitation, along with its expected identity.
// Redirects and environment proxies cannot relocate the credential exchange.
func NewClient(enrollmentURL, clusterID, pin string, protocol uint) (*Client, error) {
	u, err := url.Parse(enrollmentURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" || u.Path != certificatePath {
		return nil, errors.New("enrollment requires the exact HTTPS certificate endpoint without credentials or query")
	}
	if protocol != proto.ClusterProtocolVersion {
		return nil, errors.New("unsupported enrollment protocol")
	}
	if port := u.Port(); port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return nil, errors.New("invalid enrollment endpoint port")
		}
	}
	tlsConfig, err := identity.EnrollmentTLSConfig(clusterID, pin, u.Hostname())
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		TLSClientConfig: tlsConfig, TLSHandshakeTimeout: 5 * time.Second,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		ResponseHeaderTimeout: 10 * time.Second, MaxResponseHeaderBytes: 16 << 10,
		DisableKeepAlives: true,
	}
	return &Client{endpoint: u.String(), clusterID: clusterID, pin: pin,
		http: &http.Client{Transport: transport, Timeout: 15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (c *Client) Close() { c.http.CloseIdleConnections() }

// Exchange uses a key already persisted by the caller. A failed request has an
// unknown commit outcome; retain the key and use Recover instead of assuming
// the invitation is unconsumed or generating another member identity.
func (c *Client) Exchange(ctx context.Context, token string, keyPEM []byte, address string) (dto.ClusterCertificateResponse, error) {
	return c.ExchangeWithOrigin(ctx, token, keyPEM, address, "")
}

func (c *Client) ExchangeWithOrigin(ctx context.Context, token string, keyPEM []byte, address, origin string) (dto.ClusterCertificateResponse, error) {
	if token == "" {
		return dto.ClusterCertificateResponse{}, errors.New("invitation is required")
	}
	return c.request(ctx, token, keyPEM, address, origin, false)
}

// Recover requests only a public certificate for the existing CSR binding.
// It never retrieves a CA private key, master secret or other private assets.
func (c *Client) Recover(ctx context.Context, keyPEM []byte, address string) (dto.ClusterCertificateResponse, error) {
	return c.RecoverForOrigin(ctx, keyPEM, address, "")
}

func (c *Client) RecoverForOrigin(ctx context.Context, keyPEM []byte, address, origin string) (dto.ClusterCertificateResponse, error) {
	return c.request(ctx, "", keyPEM, address, origin, true)
}

func parseEnrollmentStatusError(response *http.Response) *StatusError {
	var body struct {
		Code   string         `json:"code"`
		Params map[string]any `json:"params"`
	}
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 4<<10))
	_ = json.Unmarshal(raw, &body)
	return &StatusError{Code: response.StatusCode, ProductCode: body.Code, Params: body.Params}
}

// tlsAlertCertificateRequired is the RFC 8446 §6.2 TLS 1.3 alert code
// ("certificate_required") sent by a server enforcing RequireAndVerifyClientCert
// when a client presents an empty certificate message.
const tlsAlertCertificateRequired tls.AlertError = 116

// remoteTLSAlert extracts the RFC 8446 / IANA TLS alert code from err when err
// carries either an exported tls.AlertError (e.g. QUIC) or a crypto/tls
// *net.OpError{Op: "remote error"} wrapping the unexported crypto/tls.alert
// uint8 value.
func remoteTLSAlert(err error) (tls.AlertError, bool) {
	if opErr, ok := err.(*net.OpError); ok && opErr == nil {
		return 0, false
	}
	var alert tls.AlertError
	if errors.As(err, &alert) {
		return alert, true
	}
	for cur := err; cur != nil; {
		var opErr *net.OpError
		if !errors.As(cur, &opErr) || opErr == nil {
			break
		}
		if opErr.Op == "remote error" && opErr.Err != nil {
			v := reflect.ValueOf(opErr.Err)
			if v.Kind() == reflect.Uint8 && v.Type().PkgPath() == "crypto/tls" && v.Type().Name() == "alert" {
				return tls.AlertError(v.Uint()), true
			}
		}
		cur = opErr.Err
	}
	return 0, false
}

// retryableJoinConnError reports the connection-layer failures the join command
// retries with backoff within its context deadline (ADR 0109 decision 19):
// connection refused, connection reset or EOF before or during the handshake
// with no TLS alert, and — exclusively when allowCertRequired is true (un-certed
// first-time certificate claim/recovery before the source member finishes
// database classification and switches its enrollment listener from
// RequireAndVerifyClientCert to VerifyClientCertIfGiven) — TLS 1.3 alert
// certificate_required (116).
//
// In TLS 1.3 the client completes its local Handshake and net/http writes the
// HTTP request after sending an empty Certificate+Finished, while the server
// aborts its server-side handshake with certificate_required before passing the
// connection to http.Server (zero application bytes are processed), so
// alert==116 is safe to retry even after client-side handshakeDone/wroteRequest.
// All other TLS alerts (bad_certificate, certificate_revoked, unknown_ca, etc.),
// server certificate verification failures, and mTLS calls (allowCertRequired
// false) fail immediately.
func retryableJoinConnError(err error, handshakeDone, wroteRequest, allowCertRequired bool) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if alert, ok := remoteTLSAlert(err); ok {
		return allowCertRequired && alert == tlsAlertCertificateRequired
	}
	var recErr tls.RecordHeaderError
	if errors.As(err, &recErr) {
		return false
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	if handshakeDone || wroteRequest {
		return false
	}
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// clientOmitsCertificate reports whether client is positively verified to use
// a standard *http.Transport with no custom TLS dialer and an explicit
// TLSClientConfig that configures no client certificate. It fails closed
// (returns false) for nil clients, custom RoundTrippers, custom DialTLS hooks,
// nil TLSClientConfig, or any configured client certificate callback/chain.
func clientOmitsCertificate(client *http.Client) bool {
	if client == nil {
		return false
	}
	tr, ok := client.Transport.(*http.Transport)
	//nolint:staticcheck // Deliberately fail closed on deprecated DialTLS too.
	if !ok || tr == nil || tr.DialTLSContext != nil || tr.DialTLS != nil || tr.TLSClientConfig == nil {
		return false
	}
	return len(tr.TLSClientConfig.Certificates) == 0 && tr.TLSClientConfig.GetClientCertificate == nil
}

// joinConnRetryFor bounds connection-layer retries for a single enrollment or
// inter-member join request, matching the 90s cap on join 503 retries
// (ADR 0109 decision 19). A shorter caller context deadline still wins.
var joinConnRetryFor = 90 * time.Second

// doWithConnRetry sends an mTLS or general join request through client,
// retrying only connection refused and pre-handshake reset/EOF without any TLS
// alert (ADR 0109 decision 19).
func doWithConnRetry(ctx context.Context, client *http.Client, makeRequest func(context.Context) (*http.Request, error)) (*http.Response, error) {
	return doWithConnRetryPolicy(ctx, client, false, makeRequest)
}

// doWithConnRetryPolicy sends a request through client with bounded backoff
// until min(callerDeadline, now+joinConnRetryFor) (or min(client.Timeout,
// joinConnRetryFor), default 15s, when ctx has no deadline).
// allowCertRequired is honored only when clientOmitsCertificate(client) is true.
func doWithConnRetryPolicy(ctx context.Context, client *http.Client, allowCertRequired bool, makeRequest func(context.Context) (*http.Request, error)) (*http.Response, error) {
	retryCertRequired := allowCertRequired && clientOmitsCertificate(client)
	delay := 50 * time.Millisecond
	const maxDelay = time.Second
	now := time.Now()
	var retryDeadline time.Time
	if callerDeadline, hasDeadline := ctx.Deadline(); hasDeadline {
		retryDeadline = callerDeadline
		if capDeadline := now.Add(joinConnRetryFor); joinConnRetryFor > 0 && capDeadline.Before(retryDeadline) {
			retryDeadline = capDeadline
		}
	} else {
		budget := client.Timeout
		if budget <= 0 {
			budget = 15 * time.Second
		}
		if joinConnRetryFor > 0 && budget > joinConnRetryFor {
			budget = joinConnRetryFor
		}
		retryDeadline = now.Add(budget)
	}
	for {
		var handshakeDone, wroteRequest atomic.Bool
		trace := &httptrace.ClientTrace{
			TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
				if err == nil {
					handshakeDone.Store(true)
				}
			},
			WroteRequest: func(httptrace.WroteRequestInfo) { wroteRequest.Store(true) },
		}
		reqCtx := httptrace.WithClientTrace(ctx, trace)
		req, err := makeRequest(reqCtx)
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err == nil || ctx.Err() != nil || !retryableJoinConnError(err, handshakeDone.Load(), wroteRequest.Load(), retryCertRequired) {
			return resp, err
		}
		if !retryDeadline.IsZero() && !time.Now().Add(delay).Before(retryDeadline) {
			return nil, err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, err
		case <-timer.C:
		}
		delay = min(delay*2, maxDelay)
	}
}

func (c *Client) request(ctx context.Context, token string, keyPEM []byte, address, origin string, recover bool) (dto.ClusterCertificateResponse, error) {
	var result dto.ClusterCertificateResponse
	if origin != "" && !canonicalEnrollmentOrigin(origin) {
		return result, errors.New("member public origin must be canonical HTTPS")
	}
	address, err := identity.NormalizeMemberAddress(address)
	if err != nil {
		return result, err
	}
	host, _, _ := net.SplitHostPort(address)
	csr, err := identity.NewMemberCSR(keyPEM)
	if err != nil {
		return result, err
	}
	expectedKey, err := identity.CSRKeyFingerprint(csr)
	if err != nil {
		return result, err
	}
	endpoint := c.endpoint
	var body any = dto.ClusterCertificateRequest{ClusterID: c.clusterID, Protocol: proto.ClusterProtocolVersion, Address: address, EnrollmentOrigin: origin, CSRPEM: string(csr)}
	wantStatus := http.StatusCreated
	if recover {
		endpoint += "/recover"
		wantStatus = http.StatusOK
		body = dto.ClusterCertificateRecoveryRequest{ClusterID: c.clusterID, Protocol: proto.ClusterProtocolVersion, CSRPEM: string(csr)}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return result, err
	}
	response, err := doWithConnRetryPolicy(ctx, c.http, true, func(reqCtx context.Context) (*http.Request, error) {
		request, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		request.Header.Set("Content-Type", "application/json")
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		return request, nil
	})
	if err != nil {
		return result, err
	}
	defer response.Body.Close()
	if response.StatusCode != wantStatus {
		// Do not echo a remote body: it may reflect the invitation or include
		// untrusted operational instructions. Keep status and product code.
		return result, parseEnrollmentStatusError(response)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxCertificateResponse+1))
	if err != nil || len(data) > maxCertificateResponse {
		return result, errors.New("enrollment response is incomplete or too large")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil {
		return dto.ClusterCertificateResponse{}, errors.New("invalid enrollment response")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return dto.ClusterCertificateResponse{}, errors.New("trailing enrollment response")
	}
	if result.ClusterID != c.clusterID || result.Protocol != proto.ClusterProtocolVersion || result.Address != address || result.KeyFingerprint != expectedKey {
		return dto.ClusterCertificateResponse{}, errors.New("enrollment response identity mismatch")
	}
	trust, err := identity.NewTrust([]byte(result.CACertificatePEM), c.clusterID, c.pin, time.Now().UTC())
	if err != nil {
		return dto.ClusterCertificateResponse{}, err
	}
	pair, err := tls.X509KeyPair([]byte(result.CertificatePEM), keyPEM)
	if err != nil {
		return dto.ClusterCertificateResponse{}, errors.New("enrollment certificate does not match the persisted member key")
	}
	if len(pair.Certificate) != 1 {
		return dto.ClusterCertificateResponse{}, errors.New("enrollment response must contain exactly one member certificate")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return dto.ClusterCertificateResponse{}, err
	}
	fingerprint, err := trust.VerifyMember(leaf, time.Now().UTC())
	if err != nil || fingerprint != expectedKey {
		return dto.ClusterCertificateResponse{}, errors.New("enrollment certificate identity rejected")
	}
	if err := leaf.VerifyHostname(host); err != nil {
		return dto.ClusterCertificateResponse{}, errors.New("enrollment certificate member address mismatch")
	}
	if origin != "" {
		publicURL, _ := url.Parse(origin)
		if err := leaf.VerifyHostname(publicURL.Hostname()); err != nil {
			return dto.ClusterCertificateResponse{}, errors.New("enrollment certificate public origin mismatch")
		}
	}
	return result, nil
}
