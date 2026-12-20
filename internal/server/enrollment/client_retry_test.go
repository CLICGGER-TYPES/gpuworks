package enrollment

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
)

func TestRetryableJoinConnErrorRules(t *testing.T) {
	cases := []struct {
		name              string
		err               error
		handshakeDone     bool
		wroteRequest      bool
		allowCertRequired bool
		want              bool
	}{
		{"conn refused", syscall.ECONNREFUSED, false, false, false, true},
		{"conn refused after handshake", syscall.ECONNREFUSED, true, false, false, true},
		{"conn reset before handshake", syscall.ECONNRESET, false, false, false, true},
		{"eof before handshake", io.EOF, false, false, false, true},
		{"unexpected eof before handshake", io.ErrUnexpectedEOF, false, false, false, true},
		{"conn reset after handshake", syscall.ECONNRESET, true, false, false, false},
		{"eof after handshake", io.EOF, true, false, false, false},
		{"unexpected eof after handshake", io.ErrUnexpectedEOF, true, false, false, false},
		{"conn reset after write", syscall.ECONNRESET, true, true, false, false},
		{"eof after write", io.EOF, true, true, false, false},
		{"tls alert certificate_revoked", tls.AlertError(44), false, false, false, false},
		{"tls alert bad_certificate", tls.AlertError(42), false, false, false, false},
		{"tls alert unknown_ca", tls.AlertError(48), false, false, false, false},
		{"tls alert certificate_required disallowed (mTLS)", tlsAlertCertificateRequired, false, false, false, false},
		{"tls alert certificate_required disallowed after handshake (mTLS)", tlsAlertCertificateRequired, true, true, false, false},
		{"tls alert certificate_required allowed before handshake", tlsAlertCertificateRequired, false, false, true, true},
		{"tls alert certificate_required allowed after TLS1.3 client write", tlsAlertCertificateRequired, true, true, true, true},
		{"wrapped readLoopPeekFailLocked tls.AlertError(116) allowed", fmt.Errorf("readLoopPeekFailLocked: %w", &net.OpError{Op: "remote error", Err: tlsAlertCertificateRequired}), true, true, true, true},
		{"wrapped tls.AlertError(116) disallowed on mTLS", &net.OpError{Op: "remote error", Err: tlsAlertCertificateRequired}, true, true, false, false},
		{"tls alert bad_certificate still disallowed when cert_required allowed", tls.AlertError(42), false, false, true, false},
		{"tls alert certificate_revoked still disallowed when cert_required allowed", tls.AlertError(44), false, false, true, false},
		{"tls alert unknown_ca still disallowed when cert_required allowed", tls.AlertError(48), false, false, true, false},
		{"tls alert handshake_failure still disallowed when cert_required allowed", tls.AlertError(40), false, false, true, false},
		{"tls alert access_denied still disallowed when cert_required allowed", tls.AlertError(49), false, false, true, false},
		{"tls record header error", tls.RecordHeaderError{Msg: "bad record"}, false, false, true, false},
		{"server cert verify error", errors.New("enrollment endpoint must present its leaf and pinned authority"), false, false, true, false},
		{"context canceled", context.Canceled, false, false, true, false},
		{"context deadline", context.DeadlineExceeded, false, false, true, false},
	}
	for _, tc := range cases {
		if got := retryableJoinConnError(tc.err, tc.handshakeDone, tc.wroteRequest, tc.allowCertRequired); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
	if alert, ok := remoteTLSAlert((*net.OpError)(nil)); ok || alert != 0 {
		t.Errorf("typed nil *net.OpError: got (%v, %v), want (0, false)", alert, ok)
	}
}

type stubRoundTripper struct{}

func (stubRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("unused")
}

func TestClientOmitsCertificateFailsClosed(t *testing.T) {
	dummyDial := func(network, addr string) (net.Conn, error) { return nil, errors.New("unused") }
	dummyDialCtx := func(ctx context.Context, network, addr string) (net.Conn, error) { return nil, errors.New("unused") }
	cases := []struct {
		name   string
		client *http.Client
		want   bool
	}{
		{"nil client", nil, false},
		{"nil transport", &http.Client{}, false},
		{"custom round tripper", &http.Client{Transport: stubRoundTripper{}}, false},
		{"typed nil *http.Transport", &http.Client{Transport: (*http.Transport)(nil)}, false},
		{"nil TLSClientConfig", &http.Client{Transport: &http.Transport{}}, false},
		{"custom DialTLSContext", &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13}, DialTLSContext: dummyDialCtx}}, false},
		{"custom DialTLS", &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13}, DialTLS: dummyDial}}, false},
		{"configured Certificates", &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{{}}}}}, false},
		{"configured GetClientCertificate", &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return nil, nil }}}}, false},
		{"standard transport without client cert", &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13}}}, true},
	}
	for _, tc := range cases {
		if got := clientOmitsCertificate(tc.client); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestDoWithConnRetryRetriesEOFAndStopsOnTLSAlert(t *testing.T) {
	// TLS listener that immediately closes the first two TCP connections
	// (EOF during TLS handshake before any HTTP request is written) and
	// serves HTTP 200 on the third.
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	ts.StartTLS()
	ts.Close() // grab its self-signed TLS config, then serve through our flaky listener

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	flaky := &dropFirstNListener{Listener: ln, drop: 2, seen: &attempts}
	tlsLn := tls.NewListener(flaky, ts.TLS)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})}
	go func() { _ = srv.Serve(tlsLn) }()
	t.Cleanup(func() { _ = srv.Close() })

	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
			DisableKeepAlives: true,
		},
		Timeout: 2 * time.Second,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resp, err := doWithConnRetry(ctx, client, func(reqCtx context.Context) (*http.Request, error) {
		return http.NewRequestWithContext(reqCtx, http.MethodPost, "https://"+ln.Addr().String()+"/", nil)
	})
	if err != nil {
		t.Fatalf("expected retry across early handshake EOFs to succeed, got %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || attempts.Load() < 3 {
		t.Fatalf("status=%d attempts=%d want 200 and >=3", resp.StatusCode, attempts.Load())
	}

	// StatusError preserves structured ProductCode without echoing raw text.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"CLUSTER_ADMISSION_REJECTED","error":"secret-token-should-not-echo"}`))
	}))
	t.Cleanup(errSrv.Close)
	resp, err = client.Post(errSrv.URL, "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	statusErr := parseEnrollmentStatusError(resp)
	if statusErr.Code != http.StatusForbidden || statusErr.ProductCode != "CLUSTER_ADMISSION_REJECTED" {
		t.Fatalf("unexpected StatusError: %+v", statusErr)
	}
	if statusErr.Error() != "member request rejected: HTTP 403" {
		t.Fatalf("StatusError leaked body: %q", statusErr.Error())
	}
}

func TestDoWithConnRetryBoundsRetriesWithoutContextDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	client := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		Timeout:   250 * time.Millisecond,
	}
	start := time.Now()
	resp, err := doWithConnRetry(context.Background(), client, func(reqCtx context.Context) (*http.Request, error) {
		return http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+addr+"/", nil)
	})
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("expected ECONNREFUSED after bounded retry without ctx deadline, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("doWithConnRetry without ctx deadline took %v, expected bounded by client.Timeout", elapsed)
	}
}

type dropFirstNListener struct {
	net.Listener
	drop int32
	seen *atomic.Int32
}

func (l *dropFirstNListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.seen.Add(1) <= l.drop {
			_ = c.Close()
			continue
		}
		return c, nil
	}
}

func newSwitchingEnrollmentTLSServer(t *testing.T, handler http.Handler) (*fixture, *atomic.Pointer[tls.Config], *atomic.Int32) {
	t.Helper()
	f := &fixture{cluster: strings.Repeat("c", 32)}
	var err error
	f.ca, f.caKey, err = identity.NewAuthority(f.cluster, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	f.pin, err = identity.CertificateFingerprint(f.ca)
	if err != nil {
		t.Fatal(err)
	}
	f.issuer, err = identity.LoadAuthority(f.ca, f.caKey, f.cluster, f.pin, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	srvKey, err := identity.NewMemberKey()
	if err != nil {
		t.Fatal(err)
	}
	srvCSR, err := identity.NewMemberCSR(srvKey)
	if err != nil {
		t.Fatal(err)
	}
	srvFP, err := identity.CSRKeyFingerprint(srvCSR)
	if err != nil {
		t.Fatal(err)
	}
	srvCert, err := f.issuer.IssueMember(srvCSR, srvFP, "127.0.0.1:9443", time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(append(srvCert, f.ca...), srvKey)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(f.ca) {
		t.Fatal("failed to parse test CA")
	}
	strict := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{pair},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}
	var active atomic.Pointer[tls.Config]
	active.Store(strict)
	var handshakes atomic.Int32

	f.server = httptest.NewUnstartedServer(handler)
	f.server.Config.ErrorLog = log.New(io.Discard, "", 0)
	f.server.TLS = &tls.Config{
		MinVersion: tls.VersionTLS13,
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			cfg := active.Load()
			handshakes.Add(1)
			return cfg, nil
		},
	}
	f.server.StartTLS()
	t.Cleanup(f.server.Close)
	return f, &active, &handshakes
}

func TestEnrollmentClientRetriesCertificateRequiredUntilListenerRelaxes(t *testing.T) {
	for _, recoverMode := range []bool{false, true} {
		name := "exchange"
		if recoverMode {
			name = "recover"
		}
		t.Run(name, func(t *testing.T) {
			joinKey, err := identity.NewMemberKey()
			if err != nil {
				t.Fatal(err)
			}
			var f *fixture
			var active *atomic.Pointer[tls.Config]
			var handshakes *atomic.Int32
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					CSRPEM string `json:"csr_pem"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				fp, err := identity.CSRKeyFingerprint([]byte(req.CSRPEM))
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				cert, err := f.issuer.IssueMember([]byte(req.CSRPEM), fp, "127.0.0.1:9010", time.Now().UTC(), time.Hour)
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				status := http.StatusCreated
				if recoverMode {
					status = http.StatusOK
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(dto.ClusterCertificateResponse{
					ClusterID:        f.cluster,
					Protocol:         proto.ClusterProtocolVersion,
					Address:          "127.0.0.1:9010",
					KeyFingerprint:   fp,
					CertificatePEM:   string(cert),
					CACertificatePEM: string(f.ca),
				})
			})
			f, active, handshakes = newSwitchingEnrollmentTLSServer(t, handler)

			client := f.client(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			// Flip from RequireAndVerifyClientCert to VerifyClientCertIfGiven
			// after the client hits at least 3 real TLS 1.3 certificate_required alerts.
			var flipperWG sync.WaitGroup
			flipperWG.Go(func() {
				for handshakes.Load() < 3 && ctx.Err() == nil {
					time.Sleep(10 * time.Millisecond)
				}
				if ctx.Err() != nil {
					return
				}
				relaxed := active.Load().Clone()
				relaxed.ClientAuth = tls.VerifyClientCertIfGiven
				active.Store(relaxed)
			})
			defer func() {
				cancel()
				flipperWG.Wait()
			}()

			var res dto.ClusterCertificateResponse
			if recoverMode {
				res, err = client.Recover(ctx, joinKey, "127.0.0.1:9010")
			} else {
				res, err = client.Exchange(ctx, "valid-invitation-token", joinKey, "127.0.0.1:9010")
			}
			if err != nil {
				t.Fatalf("%s failed across certificate_required -> relaxed switch: %v", name, err)
			}
			if res.CertificatePEM == "" || handshakes.Load() < 4 {
				t.Fatalf("%s: expected >=4 attempts across switch, got handshakes=%d", name, handshakes.Load())
			}
		})
	}
}

func TestEnrollmentClientStopsImmediatelyOnOtherTLSAlertsAndMTLS(t *testing.T) {
	t.Run("mtls-client-never-retries-tls-alerts", func(t *testing.T) {
		f, _, handshakes := newSwitchingEnrollmentTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		// Mint a client cert signed by a DIFFERENT CA: server enforces
		// RequireAndVerifyClientCert against f.ca -> TLS alert bad_certificate / unknown_ca
		// (or certificate_required if client declines to present an unmatched cert).
		otherCluster := strings.Repeat("d", 32)
		otherCA, otherCAKey, err := identity.NewAuthority(otherCluster, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		otherPin, err := identity.CertificateFingerprint(otherCA)
		if err != nil {
			t.Fatal(err)
		}
		otherAuth, err := identity.LoadAuthority(otherCA, otherCAKey, otherCluster, otherPin, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		badKey, err := identity.NewMemberKey()
		if err != nil {
			t.Fatal(err)
		}
		badCSR, err := identity.NewMemberCSR(badKey)
		if err != nil {
			t.Fatal(err)
		}
		badFP, err := identity.CSRKeyFingerprint(badCSR)
		if err != nil {
			t.Fatal(err)
		}
		badCert, err := otherAuth.IssueMember(badCSR, badFP, "127.0.0.1:9011", time.Now().UTC(), time.Hour)
		if err != nil {
			t.Fatal(err)
		}

		client := f.client(t)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		start := time.Now()
		_, err = client.FetchSecrets(ctx, badCert, badKey)
		if err == nil {
			t.Fatal("expected mTLS FetchSecrets with wrong CA cert to fail")
		}
		if handshakes.Load() != 1 {
			t.Fatalf("mTLS FetchSecrets retried on TLS alert: handshakes=%d, want 1 (err=%v)", handshakes.Load(), err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("mTLS FetchSecrets did not fail immediately: elapsed=%v err=%v", elapsed, err)
		}
	})

	t.Run("uncerted-exchange-fails-immediately-on-wrong-server-pin", func(t *testing.T) {
		f, _, handshakes := newSwitchingEnrollmentTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		wrongPin := strings.Repeat("0", 64)
		client, err := NewClient(f.server.URL+certificatePath, f.cluster, wrongPin, proto.ClusterProtocolVersion)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		joinKey, err := identity.NewMemberKey()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		start := time.Now()
		_, err = client.Exchange(ctx, "valid-invitation-token", joinKey, "127.0.0.1:9012")
		if err == nil {
			t.Fatal("expected Exchange with wrong server CA pin to fail")
		}
		if handshakes.Load() != 1 {
			t.Fatalf("Exchange retried on server cert verification failure: handshakes=%d, want 1 (err=%v)", handshakes.Load(), err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("Exchange did not fail immediately on pin mismatch: elapsed=%v err=%v", elapsed, err)
		}
	})

	t.Run("uncerted-exchange-bounds-retries-when-server-stays-strict", func(t *testing.T) {
		f, _, handshakes := newSwitchingEnrollmentTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		client := f.client(t)
		joinKey, err := identity.NewMemberKey()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 350*time.Millisecond)
		defer cancel()
		_, err = client.Exchange(ctx, "valid-invitation-token", joinKey, "127.0.0.1:9013")
		if err == nil {
			t.Fatal("expected Exchange to fail when server never leaves RequireAndVerifyClientCert")
		}
		if alert, ok := remoteTLSAlert(err); !ok || alert != tlsAlertCertificateRequired {
			t.Fatalf("expected last error to be tls certificate_required (116), got %v", err)
		}
		if handshakes.Load() < 2 {
			t.Fatalf("expected retries before deadline, got handshakes=%d", handshakes.Load())
		}
	})
}

func TestDoWithConnRetryCapsRetriesAtJoinConnRetryForOrShorterDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	client := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		Timeout:   2 * time.Second,
	}

	t.Run("shorter caller deadline stops before cap", func(t *testing.T) {
		saved := joinConnRetryFor
		joinConnRetryFor = 500 * time.Millisecond
		t.Cleanup(func() { joinConnRetryFor = saved })

		var attempts atomic.Int32
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
		defer cancel()
		start := time.Now()
		resp, err := doWithConnRetry(ctx, client, func(reqCtx context.Context) (*http.Request, error) {
			attempts.Add(1)
			return http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+addr+"/", nil)
		})
		elapsed := time.Since(start)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("expected ECONNREFUSED, got %v", err)
		}
		if attempts.Load() < 1 {
			t.Fatalf("expected at least 1 attempt, got %d", attempts.Load())
		}
		if elapsed >= 200*time.Millisecond {
			t.Fatalf("retry did not stop at 40ms caller deadline (cap=500ms): elapsed=%v attempts=%d", elapsed, attempts.Load())
		}
	})

	t.Run("longer caller deadline stops at cap and returns last connection error", func(t *testing.T) {
		saved := joinConnRetryFor
		joinConnRetryFor = 180 * time.Millisecond
		t.Cleanup(func() { joinConnRetryFor = saved })

		var attempts atomic.Int32
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		start := time.Now()
		resp, err := doWithConnRetry(ctx, client, func(reqCtx context.Context) (*http.Request, error) {
			attempts.Add(1)
			return http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+addr+"/", nil)
		})
		elapsed := time.Since(start)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("expected last connection error ECONNREFUSED, got %v", err)
		}
		if ctx.Err() != nil {
			t.Fatalf("caller 5s context should still be active, got %v", ctx.Err())
		}
		if attempts.Load() < 2 {
			t.Fatalf("expected multiple attempts before 180ms cap, got %d", attempts.Load())
		}
		if elapsed > time.Second {
			t.Fatalf("retry exceeded 180ms cap (caller deadline 5s): elapsed=%v attempts=%d", elapsed, attempts.Load())
		}
	})
}
