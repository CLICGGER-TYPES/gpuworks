package conn

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/version"
)

const (
	accessAddressEntryProofPath   = "/api/v1/entry-proof"
	accessAddressMaxProofBytes    = 64 * 1024
	accessAddressMaxClosedRetries = 3
	accessAddressDialTimeout      = 5 * time.Second
	accessAddressVerifyTimeout    = 10 * time.Second
)

var errConnectionClosedBetweenProofAndUpgrade = errors.New("connection closed between entry-proof and websocket upgrade")

type accessAddressProbeResult struct {
	OK         bool
	Reason     string
	RetryAfter time.Duration
}

type accessAddressVerifyFunc func(ctx context.Context, req proto.AccessAddressVerifyRequest) (proto.AccessAddressVerifyResult, error)

type accessAddressProbeOpts struct {
	TargetURL string
	Pins      []string
	NodeUUID  string
	NodeToken string
	RootCAs   *x509.CertPool
	Log       *slog.Logger
	Verify    accessAddressVerifyFunc
}

func probeAccessAddress(ctx context.Context, opts accessAddressProbeOpts) accessAddressProbeResult {
	u, err := url.Parse(strings.TrimSpace(opts.TargetURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return accessAddressProbeResult{Reason: proto.AccessAddressReasonOther}
	}
	for attempt := 0; attempt < accessAddressMaxClosedRetries; attempt++ {
		if ctx.Err() != nil {
			return accessAddressProbeResult{Reason: proto.AccessAddressReasonTimeout}
		}
		res, closedBetween := probeAccessAddressOnce(ctx, u, opts)
		if !closedBetween {
			return res
		}
	}
	return accessAddressProbeResult{Reason: proto.AccessAddressReasonConnectionClosed}
}

func probeAccessAddressOnce(ctx context.Context, u *url.URL, opts accessAddressProbeOpts) (accessAddressProbeResult, bool) {
	rawConn, reason := dialPinnedHTTP11(ctx, u, opts.Pins, opts.RootCAs)
	if reason != "" {
		return accessAddressProbeResult{Reason: reason}, false
	}
	defer func() {
		if rawConn != nil {
			_ = rawConn.Close()
		}
	}()

	nonce, err := randomAccessAddressNonce()
	if err != nil {
		return accessAddressProbeResult{Reason: proto.AccessAddressReasonOther}, false
	}
	proofPath := strings.TrimRight(u.Path, "/") + accessAddressEntryProofPath + "?nonce=" + url.QueryEscape(nonce)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.Scheme+"://"+u.Host+proofPath, nil)
	if err != nil {
		return accessAddressProbeResult{Reason: proto.AccessAddressReasonOther}, false
	}
	req.Host = u.Host
	req.Header.Set("Connection", "keep-alive")
	req.Header.Set("User-Agent", "gpuworks-agent/"+version.Version)

	if dl, ok := ctx.Deadline(); ok {
		_ = rawConn.SetDeadline(dl)
	} else {
		_ = rawConn.SetDeadline(time.Now().Add(accessAddressDialTimeout))
	}
	if err := req.Write(rawConn); err != nil {
		return accessAddressProbeResult{Reason: classifyProbeError(err)}, false
	}
	br := bufio.NewReader(rawConn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return accessAddressProbeResult{Reason: classifyProbeError(err)}, false
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, accessAddressMaxProofBytes+1))
	_ = resp.Body.Close()
	if readErr != nil {
		return accessAddressProbeResult{Reason: classifyProbeError(readErr)}, false
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return accessAddressProbeResult{
			Reason:     proto.AccessAddressReasonRateLimited,
			RetryAfter: parseRetryAfterHeader(resp.Header.Get("Retry-After")),
		}, false
	}
	if resp.StatusCode != http.StatusOK || len(body) == 0 || len(body) > accessAddressMaxProofBytes {
		return accessAddressProbeResult{Reason: proto.AccessAddressReasonProofRejected}, false
	}
	if resp.Close {
		return accessAddressProbeResult{}, true
	}

	// Verify the proof over the current authenticated ctrl session BEFORE
	// sending any WebSocket upgrade or node token over rawConn.
	if opts.Verify == nil {
		return accessAddressProbeResult{Reason: proto.AccessAddressReasonProofRejected}, false
	}
	verifyCtx, cancel := context.WithTimeout(ctx, accessAddressVerifyTimeout)
	verdict, verifyErr := opts.Verify(verifyCtx, proto.AccessAddressVerifyRequest{
		URL:   opts.TargetURL,
		Nonce: nonce,
		Proof: json.RawMessage(body),
	})
	cancel()
	if verifyErr != nil {
		if errors.Is(verifyErr, errAccessAddressSessionLost) {
			return accessAddressProbeResult{Reason: proto.AccessAddressReasonSessionLost}, false
		}
		if errors.Is(verifyErr, context.DeadlineExceeded) || errors.Is(verifyErr, context.Canceled) {
			return accessAddressProbeResult{Reason: proto.AccessAddressReasonTimeout}, false
		}
		return accessAddressProbeResult{Reason: proto.AccessAddressReasonProofRejected}, false
	}
	if !verdict.OK {
		reason := verdict.Reason
		if reason == "" {
			reason = proto.AccessAddressReasonProofRejected
		}
		return accessAddressProbeResult{Reason: reason}, false
	}

	// Clear deadline before handing the verified connection to the smoke
	// WebSocket + yamux handshake on the EXACT SAME socket.
	_ = rawConn.SetDeadline(time.Time{})
	handed := &bufferedConn{Conn: rawConn, r: br}
	rawConn = nil // ownership transferred to handed / smokeClient

	var once sync.Mutex
	used := false
	dialSingle := func(context.Context, string, string) (net.Conn, error) {
		once.Lock()
		defer once.Unlock()
		if used {
			return nil, errConnectionClosedBetweenProofAndUpgrade
		}
		used = true
		return handed, nil
	}
	transport := &http.Transport{
		DialContext:         dialSingle,
		DialTLSContext:      dialSingle,
		ForceAttemptHTTP2:   false,
		TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{},
		MaxIdleConns:        1,
		MaxIdleConnsPerHost: 1,
	}
	defer transport.CloseIdleConnections()
	smokeClient := &http.Client{Transport: transport}

	smokeLog := opts.Log
	if smokeLog == nil {
		smokeLog = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	smokeConn := New(Credentials{
		ServerURL:   opts.TargetURL,
		NodeUUID:    opts.NodeUUID,
		NodeToken:   opts.NodeToken,
		ConnectMode: "agent_dial",
		Smoke:       true,
		DataLane:    false,
	}, nil, nil, gpu.NoAccelerator{}, smokeLog)
	smokeConn.smokeClient = smokeClient

	err = smokeConn.Run(ctx)
	if err == nil {
		return accessAddressProbeResult{OK: true}, false
	}
	if errors.Is(err, errConnectionClosedBetweenProofAndUpgrade) || isPreUpgradeCloseError(err) {
		return accessAddressProbeResult{}, true
	}
	var rej *RejectError
	if errors.As(err, &rej) {
		return accessAddressProbeResult{Reason: proto.AccessAddressReasonRejected}, false
	}
	return accessAddressProbeResult{Reason: classifyProbeError(err)}, false
}

func dialPinnedHTTP11(ctx context.Context, u *url.URL, pins []string, rootCAs *x509.CertPool) (net.Conn, string) {
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	addr := net.JoinHostPort(host, port)
	dialer := &net.Dialer{Timeout: accessAddressDialTimeout}
	tcpConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, classifyProbeError(err)
	}
	if u.Scheme != "https" {
		return tcpConn, ""
	}
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: host,
		RootCAs:    rootCAs,
		NextProtos: []string{"http/1.1"},
	}
	tlsConn := tls.Client(tcpConn, tlsCfg)
	hsCtx, cancel := context.WithTimeout(ctx, accessAddressDialTimeout)
	err = tlsConn.HandshakeContext(hsCtx)
	cancel()
	if err != nil {
		_ = tlsConn.Close()
		return nil, classifyProbeError(err)
	}
	state := tlsConn.ConnectionState()
	if len(state.PeerCertificates) == 0 {
		_ = tlsConn.Close()
		return nil, proto.AccessAddressReasonTLS
	}
	gotPin := spkiSHA256Hex(state.PeerCertificates[0])
	if len(pins) == 0 || !slices.Contains(pins, gotPin) {
		_ = tlsConn.Close()
		return nil, proto.AccessAddressReasonPinMismatch
	}
	return tlsConn, ""
}

func probePreviousAddress(ctx context.Context, prevURL string, rootCAs *x509.CertPool) bool {
	u, err := url.Parse(strings.TrimSpace(prevURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	nonce, err := randomAccessAddressNonce()
	if err != nil {
		return false
	}
	tr := &http.Transport{
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: rootCAs, NextProtos: []string{"http/1.1"}},
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: accessAddressDialTimeout}
	endpoint := strings.TrimRight(prevURL, "/") + accessAddressEntryProofPath + "?nonce=" + url.QueryEscape(nonce)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", "gpuworks-agent/"+version.Version)
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var body struct {
		Kind      string `json:"kind"`
		Proof     string `json:"proof"`
		Key       string `json:"key"`
		Signature string `json:"signature"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, accessAddressMaxProofBytes)).Decode(&body); err != nil {
		return false
	}
	return (body.Kind == "single" && body.Proof != "") ||
		(body.Kind == "member" && body.Key != "" && body.Signature != "")
}

func spkiSHA256Hex(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

func randomAccessAddressNonce() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func parseRetryAfterHeader(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Second
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return time.Second
}

func isPreUpgradeCloseError(err error) bool {
	return errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, net.ErrClosed)
}

func classifyProbeError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return proto.AccessAddressReasonTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return proto.AccessAddressReasonTimeout
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return proto.AccessAddressReasonDNS
	}
	var (
		certErr     x509.CertificateInvalidError
		hostErr     x509.HostnameError
		unknownAuth x509.UnknownAuthorityError
		sysRoots    x509.SystemRootsError
		recErr      tls.RecordHeaderError
		verifyErr   *tls.CertificateVerificationError
		alertErr    tls.AlertError
	)
	if errors.As(err, &certErr) || errors.As(err, &hostErr) || errors.As(err, &unknownAuth) ||
		errors.As(err, &sysRoots) || errors.As(err, &recErr) || errors.As(err, &verifyErr) ||
		errors.As(err, &alertErr) {
		return proto.AccessAddressReasonTLS
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return proto.AccessAddressReasonConnect
	}
	return proto.AccessAddressReasonOther
}

// bufferedConn serves any bytes buffered in r before reading directly from Conn.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) {
	if b.r.Buffered() > 0 {
		return b.r.Read(p)
	}
	return b.Conn.Read(p)
}

func normalizeAccessAddressURL(raw string) string {
	v := proto.NormalizeServerURL(raw)
	if v == "" {
		return ""
	}
	u, err := url.Parse(v)
	if err != nil {
		return v
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	return strings.TrimRight(u.String(), "/")
}

func isHTTPSURL(raw string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "https://")
}

func accessAddressFixCommand(stateDir, serverURL string) string {
	if strings.TrimSpace(stateDir) == "" {
		stateDir = "/opt/gpuworks"
	}
	if strings.TrimSpace(serverURL) == "" {
		serverURL = "<reachable-server-url>"
	}
	return fmt.Sprintf("gpuworks-agent configure --state %s --server %s < token && sudo systemctl restart gpuworks-agent", stateDir, serverURL)
}
