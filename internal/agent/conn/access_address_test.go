package conn

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/agentconf"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/wsconn"
)

func newTestTLSEntry(t *testing.T, handler http.Handler) (*httptest.Server, *x509.CertPool, string, *atomic.Int64) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	srv := httptest.NewUnstartedServer(handler)
	var conns atomic.Int64
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			conns.Add(1)
		}
	}
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		NextProtos:   []string{"http/1.1"},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, pool, spkiSHA256Hex(cert), &conns
}

func serveFakeSmokeWS(t *testing.T, w http.ResponseWriter, r *http.Request, onHello func(proto.Hello)) {
	t.Helper()
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer ws.CloseNow()
	nc := wsconn.Wrap(websocket.NetConn(context.Background(), ws, websocket.MessageBinary))
	defer nc.Close()
	ys, err := yamux.Server(nc, laneYamuxConfig(proto.LaneData, nil), nil)
	if err != nil {
		return
	}
	defer ys.Close()
	stream, err := ys.AcceptStream()
	if err != nil {
		return
	}
	defer stream.Close()
	br := bufio.NewReader(stream)
	if _, err := br.ReadBytes('\n'); err != nil {
		return
	}
	var env proto.Envelope
	if err := json.NewDecoder(br).Decode(&env); err != nil {
		return
	}
	var h proto.Hello
	if err := json.Unmarshal(env.D, &h); err == nil && onHello != nil {
		onHello(h)
	}
	writeEnv := func(tp string, d any) {
		raw, _ := json.Marshal(d)
		line, _ := json.Marshal(proto.Envelope{T: tp, D: raw})
		_, _ = stream.Write(append(line, '\n'))
	}
	writeEnv(proto.TRegistered, proto.Registered{NodeUUID: "node-1", NodeToken: "tok-1", Proto: proto.ProtoMax})
	writeEnv(proto.THello, proto.Hello{ProtoMin: proto.ProtoMin, ProtoMax: proto.ProtoMax, Version: "test"})
	time.Sleep(50 * time.Millisecond)
}

func TestAccessAddressProbeSameConnAndNoTokenBeforeVerify(t *testing.T) {
	var helloCount atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc(accessAddressEntryProofPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"kind": "single", "proof": "deadbeef0123456789"})
	})
	mux.HandleFunc("/api/v1/agent/connect", func(w http.ResponseWriter, r *http.Request) {
		serveFakeSmokeWS(t, w, r, func(h proto.Hello) {
			if h.Smoke && h.NodeToken == "tok-1" {
				helloCount.Add(1)
			}
		})
	})
	srv, pool, pin, conns := newTestTLSEntry(t, mux)

	// 1. Pin mismatch must NOT send any HTTP request or Hello.
	res := probeAccessAddress(t.Context(), accessAddressProbeOpts{
		TargetURL: srv.URL,
		Pins:      []string{"0000000000000000000000000000000000000000000000000000000000000000"},
		NodeToken: "tok-1",
		RootCAs:   pool,
		Verify: func(context.Context, proto.AccessAddressVerifyRequest) (proto.AccessAddressVerifyResult, error) {
			t.Fatal("verify must not be called on pin mismatch")
			return proto.AccessAddressVerifyResult{}, nil
		},
	})
	if res.OK || res.Reason != proto.AccessAddressReasonPinMismatch {
		t.Fatalf("pin mismatch = %+v, want pin_mismatch", res)
	}
	if helloCount.Load() != 0 {
		t.Fatalf("helloCount = %d after pin mismatch, want 0", helloCount.Load())
	}

	// 2. Proof rejected by verify must NOT send WebSocket upgrade or Hello.
	res = probeAccessAddress(t.Context(), accessAddressProbeOpts{
		TargetURL: srv.URL,
		Pins:      []string{pin},
		NodeToken: "tok-1",
		RootCAs:   pool,
		Verify: func(context.Context, proto.AccessAddressVerifyRequest) (proto.AccessAddressVerifyResult, error) {
			return proto.AccessAddressVerifyResult{OK: false, Reason: proto.AccessAddressReasonProofRejected}, nil
		},
	})
	if res.OK || res.Reason != proto.AccessAddressReasonProofRejected {
		t.Fatalf("proof rejected = %+v, want proof_rejected", res)
	}
	if helloCount.Load() != 0 {
		t.Fatalf("helloCount = %d after proof rejected, want 0", helloCount.Load())
	}

	// 3. Valid pin + valid proof runs entry-proof and Hello.Smoke on ONE TCP/TLS conn.
	beforeConns := conns.Load()
	res = probeAccessAddress(t.Context(), accessAddressProbeOpts{
		TargetURL: srv.URL,
		Pins:      []string{pin},
		NodeUUID:  "node-1",
		NodeToken: "tok-1",
		RootCAs:   pool,
		Verify: func(context.Context, proto.AccessAddressVerifyRequest) (proto.AccessAddressVerifyResult, error) {
			return proto.AccessAddressVerifyResult{OK: true}, nil
		},
	})
	if !res.OK {
		t.Fatalf("valid probe failed: %+v", res)
	}
	if got := conns.Load() - beforeConns; got != 1 {
		t.Fatalf("new TCP/TLS connections for proof+smoke = %d, want 1", got)
	}
	if helloCount.Load() != 1 {
		t.Fatalf("helloCount = %d, want 1", helloCount.Load())
	}
}

func TestAccessAddressProbeConnectionClosedAndRateLimited(t *testing.T) {
	var attempts atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc(accessAddressEntryProofPath, func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Connection", "close")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"kind": "single", "proof": "deadbeef0123456789"})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	res := probeAccessAddress(t.Context(), accessAddressProbeOpts{
		TargetURL: srv.URL,
		NodeToken: "tok-1",
		Verify: func(context.Context, proto.AccessAddressVerifyRequest) (proto.AccessAddressVerifyResult, error) {
			return proto.AccessAddressVerifyResult{OK: true}, nil
		},
	})
	if res.OK || res.Reason != proto.AccessAddressReasonConnectionClosed {
		t.Fatalf("connection close = %+v, want connection_closed", res)
	}
	if attempts.Load() != accessAddressMaxClosedRetries {
		t.Fatalf("attempts = %d, want %d", attempts.Load(), accessAddressMaxClosedRetries)
	}

	// 429 rate_limited preserves Retry-After.
	rlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer rlSrv.Close()
	rlRes := probeAccessAddress(t.Context(), accessAddressProbeOpts{TargetURL: rlSrv.URL, NodeToken: "tok-1"})
	if rlRes.OK || rlRes.Reason != proto.AccessAddressReasonRateLimited || rlRes.RetryAfter != 3*time.Second {
		t.Fatalf("rate limited = %+v, want rate_limited + 3s", rlRes)
	}
}

func TestAccessAddressDowngradeRefusedAndNonPersistable(t *testing.T) {
	stateDir := t.TempDir()
	if err := agentconf.Write(stateDir, agentconf.Config{Server: "https://old.example:8443", Token: "tok-1"}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var statuses []proto.AccessAddressStatus
	send := func(tp string, _ uint64, d any) error {
		if tp == proto.TAccessAddressStatus {
			mu.Lock()
			statuses = append(statuses, d.(proto.AccessAddressStatus))
			mu.Unlock()
		}
		return nil
	}

	probed := false
	mig := NewAccessAddressMigration(AccessAddressConfig{
		StateDir:         stateDir,
		ServerSource:     ServerSourceFile,
		InitialServerURL: "https://old.example:8443",
		Probe: func(context.Context, accessAddressProbeOpts) accessAddressProbeResult {
			probed = true
			return accessAddressProbeResult{OK: true}
		},
	})
	mig.BindSession(t.Context(), send, Credentials{NodeToken: "tok-1"}, func() {})
	mig.OnDesired(proto.AccessAddress{State: proto.AccessAddressStateSet, URL: "http://new.example:8080"})
	if probed {
		t.Fatal("https->http downgrade must never probe")
	}
	conf, _ := agentconf.Load(stateDir)
	if conf.Server != "https://old.example:8443" {
		t.Fatalf("config SERVER changed on downgrade: %q", conf.Server)
	}
	mu.Lock()
	if len(statuses) != 1 || statuses[0].Code != proto.ErrorAgentAccessAddressDowngradeRefused {
		t.Fatalf("statuses = %+v, want AGENT_ACCESS_ADDRESS_DOWNGRADE_REFUSED", statuses)
	}
	mu.Unlock()

	// Non-persistable (env_override) still probes and reports ProbeOK without touching config.
	doneCh := make(chan proto.AccessAddressStatus, 1)
	migEnv := NewAccessAddressMigration(AccessAddressConfig{
		StateDir:         stateDir,
		ServerSource:     ServerSourceEnvOverride,
		InitialServerURL: "https://old.example:8443",
		Probe: func(context.Context, accessAddressProbeOpts) accessAddressProbeResult {
			return accessAddressProbeResult{OK: true}
		},
	})
	migEnv.BindSession(t.Context(), func(tp string, _ uint64, d any) error {
		if tp == proto.TAccessAddressStatus {
			doneCh <- d.(proto.AccessAddressStatus)
		}
		return nil
	}, Credentials{NodeToken: "tok-1"}, func() {})
	migEnv.OnDesired(proto.AccessAddress{State: proto.AccessAddressStateSet, URL: "https://new.example:8443", Pins: []string{"abc"}})
	select {
	case st := <-doneCh:
		if st.Code != proto.ErrorAgentAccessAddressNotPersistable || st.Reason != ServerSourceEnvOverride || !st.ProbeOK {
			t.Fatalf("non-persistable status = %+v", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for non-persistable status")
	}
	conf, _ = agentconf.Load(stateDir)
	if conf.Server != "https://old.example:8443" {
		t.Fatalf("non-persistable agent modified config: %q", conf.Server)
	}
}

func TestAccessAddressSwitchRevertStrandedConfigureYieldAndBackoff(t *testing.T) {
	stateDir := t.TempDir()
	if err := agentconf.Write(stateDir, agentconf.Config{Server: "http://old.example:8080", Token: "tok-1"}); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	var nowMu sync.Mutex
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	reconnected := make(chan struct{}, 2)
	prevAlive := atomic.Bool{}
	mig := NewAccessAddressMigration(AccessAddressConfig{
		StateDir:            stateDir,
		ServerSource:        ServerSourceFile,
		InitialServerURL:    "http://old.example:8080",
		Now:                 clock,
		Jitter:              func(time.Duration) time.Duration { return 0 },
		ConfirmWindow:       10 * time.Minute,
		RevertWindow:        20 * time.Minute,
		RevertProbeInterval: 10 * time.Millisecond,
		Probe: func(context.Context, accessAddressProbeOpts) accessAddressProbeResult {
			return accessAddressProbeResult{OK: true}
		},
		ProbePrevious: func(context.Context, string) bool {
			return prevAlive.Load()
		},
	})
	mig.BindSession(t.Context(), func(string, uint64, any) error { return nil }, Credentials{NodeToken: "tok-1"}, func() {
		reconnected <- struct{}{}
	})

	// Switch http -> https
	mig.OnDesired(proto.AccessAddress{State: proto.AccessAddressStateSet, URL: "https://new.example:8443", Pins: []string{"pin1"}})
	select {
	case <-reconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for switch reconnect")
	}
	if got := mig.CurrentServerURL(); got != "https://new.example:8443" {
		t.Fatalf("CurrentServerURL = %q, want https://new.example:8443", got)
	}
	if !mig.ConsumeImmediateReconnect() {
		t.Fatal("expected immediateReconnect after switch")
	}

	// Simulate restart during confirm window; record survives on disk.
	mig2 := NewAccessAddressMigration(AccessAddressConfig{
		StateDir:            stateDir,
		ServerSource:        ServerSourceFile,
		InitialServerURL:    "https://new.example:8443",
		Now:                 clock,
		Jitter:              func(time.Duration) time.Duration { return 0 },
		ConfirmWindow:       10 * time.Minute,
		RevertWindow:        20 * time.Minute,
		RevertProbeInterval: 10 * time.Millisecond,
		ProbePrevious: func(context.Context, string) bool {
			return prevAlive.Load()
		},
	})
	// Advance to 12 minutes -> previous answers -> http->https switch reverts to http!
	advance(12 * time.Minute)
	prevAlive.Store(true)
	dialCancelled := false
	mig2.WatchActiveSwitch(t.Context(), func() { dialCancelled = true })
	if !dialCancelled {
		t.Fatal("expected revert to cancel dial")
	}
	if got := mig2.CurrentServerURL(); got != "http://old.example:8080" {
		t.Fatalf("after revert CurrentServerURL = %q, want http://old.example:8080", got)
	}
	st := mig2.HelloStatus()
	if st == nil || st.Code != proto.ErrorAgentAccessAddressReverted || st.Reverts != 1 {
		t.Fatalf("unreported revert HelloStatus = %+v", st)
	}
	// Pending preserves unreported revert; Registered with ReportedReverts=1 clears unreported flag.
	mig2.OnRegistered(&proto.AccessAddress{State: proto.AccessAddressStatePending}, "http://old.example:8080")
	if st := mig2.HelloStatus(); st == nil || st.Code != proto.ErrorAgentAccessAddressReverted {
		t.Fatalf("pending cleared revert status: %+v", st)
	}
	mig2.OnRegistered(&proto.AccessAddress{State: proto.AccessAddressStatePending, ReportedReverts: 1}, "http://old.example:8080")
	if st := mig2.HelloStatus(); st != nil {
		t.Fatalf("expected ReportedReverts=1 to clear unreported HelloStatus, got %+v", st)
	}

	// Stranded after > 20 minutes -> doctor reports AGENT_ACCESS_ADDRESS_STRANDED.
	rec := accessAddressRecord{
		Target:       "https://stranded.example:8443",
		Previous:     "http://old.example:8080",
		SwitchedAt:   clock().Add(-25 * time.Minute).Unix(),
		ActiveSwitch: true,
		LastReason:   proto.AccessAddressReasonTimeout,
	}
	if err := saveAccessAddressRecord(stateDir, rec); err != nil {
		t.Fatal(err)
	}
	if err := agentconf.Write(stateDir, agentconf.Config{Server: rec.Target, Token: "tok-1"}); err != nil {
		t.Fatal(err)
	}
	mig3 := NewAccessAddressMigration(AccessAddressConfig{
		StateDir:         stateDir,
		ServerSource:     ServerSourceFile,
		InitialServerURL: rec.Target,
		Now:              clock,
		ConfirmWindow:    10 * time.Minute,
		RevertWindow:     20 * time.Minute,
	})
	mig3.WatchActiveSwitch(t.Context(), func() { t.Fatal("must not revert after 20m") })
	finding := AccessAddressStrandedFinding(stateDir)
	if finding == nil || finding.Code != proto.ErrorAgentAccessAddressStranded || finding.Status != proto.CheckFail {
		t.Fatalf("stranded doctor finding = %+v", finding)
	}
	hasFix := false
	for _, ev := range finding.Evidence {
		if ev.Name == "fix" && strings.Contains(ev.Value, "gpuworks-agent configure") {
			hasFix = true
		}
	}
	if !hasFix {
		t.Fatalf("stranded fix command missing in evidence: %+v", finding.Evidence)
	}

	// Configure yield on startup: changing SERVER in config discards access-address.json.
	if err := agentconf.Write(stateDir, agentconf.Config{Server: "https://manual.example:8443", Token: "tok-1"}); err != nil {
		t.Fatal(err)
	}
	_ = NewAccessAddressMigration(AccessAddressConfig{
		StateDir:         stateDir,
		ServerSource:     ServerSourceFile,
		InitialServerURL: "https://manual.example:8443",
		Now:              clock,
	})
	if _, err := os.Stat(filepath.Join(stateDir, accessAddressFileName)); !os.IsNotExist(err) {
		t.Fatalf("expected startup configure yield to remove access-address.json, stat err=%v", err)
	}

	// Configure yield right before writing config.
	var operatorWriteErr error
	mig4 := NewAccessAddressMigration(AccessAddressConfig{
		StateDir:         stateDir,
		ServerSource:     ServerSourceFile,
		InitialServerURL: "https://manual.example:8443",
		Now:              clock,
		Jitter:           func(time.Duration) time.Duration { return 0 },
		Probe: func(context.Context, accessAddressProbeOpts) accessAddressProbeResult {
			// Simulate operator running `gpuworks-agent configure` while probe is in flight.
			operatorWriteErr = agentconf.Write(stateDir, agentconf.Config{Server: "https://operator.example:8443", Token: "tok-1"})
			return accessAddressProbeResult{OK: true}
		},
	})
	yielded := make(chan struct{}, 1)
	mig4.BindSession(t.Context(), func(string, uint64, any) error { return nil }, Credentials{NodeToken: "tok-1"}, func() {
		yielded <- struct{}{}
	})
	mig4.OnDesired(proto.AccessAddress{State: proto.AccessAddressStateSet, URL: "https://server-desired.example:8443"})
	// OnDesired sets workerCancel before it returns, and the worker clears it as
	// its last step: after the probe, the config decision and any reconnect call.
	waitFor(t, "the switch worker to finish", func() bool {
		mig4.mu.Lock()
		defer mig4.mu.Unlock()
		return mig4.workerCancel == nil
	})
	if operatorWriteErr != nil {
		t.Fatalf("operator config write: %v", operatorWriteErr)
	}
	select {
	case <-yielded:
		t.Fatal("must not reconnect when yielding to configure")
	default:
	}
	conf, err := agentconf.Load(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if conf.Server != "https://operator.example:8443" {
		t.Fatalf("configure change overwritten: %q", conf.Server)
	}
}

func TestProbePreviousAddressAcceptsRealSingleAndMemberProofs(t *testing.T) {
	singleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != accessAddressEntryProofPath || r.URL.Query().Get("nonce") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"kind": "single", "proof": "abc123def456"})
	}))
	defer singleSrv.Close()
	if !probePreviousAddress(t.Context(), singleSrv.URL, nil) {
		t.Fatal("probePreviousAddress rejected valid single ProofResponse")
	}

	memberSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"kind":       "member",
			"key":        "MCowBQYDK2VwAyEAtestkey",
			"signature":  "testsig",
			"generation": 1,
			"ready":      true,
		})
	}))
	defer memberSrv.Close()
	if !probePreviousAddress(t.Context(), memberSrv.URL, nil) {
		t.Fatal("probePreviousAddress rejected valid member ProofResponse")
	}

	bogusSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"nonce": r.URL.Query().Get("nonce")})
	}))
	defer bogusSrv.Close()
	if probePreviousAddress(t.Context(), bogusSrv.URL, nil) {
		t.Fatal("probePreviousAddress accepted non-ProofResponse body")
	}
}

func TestAccessAddressRecordWriteFailureAbortsConfigAndJitterCancelLeavesDiskUntouched(t *testing.T) {
	// 1. If access-address.json cannot be written, gpuworks-agent.conf must stay untouched.
	stateDir := t.TempDir()
	if err := agentconf.Write(stateDir, agentconf.Config{Server: "https://old.example:8443", Token: "tok-1"}); err != nil {
		t.Fatal(err)
	}
	// Block access-address.json with a non-empty directory so os.Rename fails.
	blocker := filepath.Join(stateDir, accessAddressFileName)
	if err := os.MkdirAll(filepath.Join(blocker, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	mig := NewAccessAddressMigration(AccessAddressConfig{
		StateDir:         stateDir,
		ServerSource:     ServerSourceFile,
		InitialServerURL: "https://old.example:8443",
		Jitter:           func(time.Duration) time.Duration { return 0 },
		Probe: func(context.Context, accessAddressProbeOpts) accessAddressProbeResult {
			return accessAddressProbeResult{OK: true}
		},
	})
	reconnected := atomic.Bool{}
	mig.BindSession(t.Context(), func(string, uint64, any) error { return nil }, Credentials{NodeToken: "tok-1"}, func() {
		reconnected.Store(true)
	})
	mig.OnDesired(proto.AccessAddress{State: proto.AccessAddressStateSet, URL: "https://new.example:8443", Pins: []string{"p1"}})
	time.Sleep(100 * time.Millisecond)
	if reconnected.Load() {
		t.Fatal("must not reconnect when access-address.json write fails")
	}
	conf, _ := agentconf.Load(stateDir)
	if conf.Server != "https://old.example:8443" {
		t.Fatalf("gpuworks-agent.conf modified despite access-address.json failure: %q", conf.Server)
	}

	// 2. Cancelling during switch jitter via a new TAccessAddress leaves disk untouched.
	stateDir2 := t.TempDir()
	if err := agentconf.Write(stateDir2, agentconf.Config{Server: "https://old.example:8443", Token: "tok-1"}); err != nil {
		t.Fatal(err)
	}
	probeStarted := make(chan struct{}, 1)
	mig2 := NewAccessAddressMigration(AccessAddressConfig{
		StateDir:         stateDir2,
		ServerSource:     ServerSourceFile,
		InitialServerURL: "https://old.example:8443",
		Jitter:           func(time.Duration) time.Duration { return 300 * time.Millisecond },
		Probe: func(context.Context, accessAddressProbeOpts) accessAddressProbeResult {
			select {
			case probeStarted <- struct{}{}:
			default:
			}
			return accessAddressProbeResult{OK: true}
		},
	})
	mig2.BindSession(t.Context(), func(string, uint64, any) error { return nil }, Credentials{NodeToken: "tok-1"}, func() {})
	mig2.OnDesired(proto.AccessAddress{State: proto.AccessAddressStateSet, URL: "https://new.example:8443", Pins: []string{"p1"}})
	<-probeStarted
	time.Sleep(50 * time.Millisecond)
	mig2.OnDesired(proto.AccessAddress{State: proto.AccessAddressStateUnset})
	time.Sleep(100 * time.Millisecond)
	conf2, _ := agentconf.Load(stateDir2)
	if conf2.Server != "https://old.example:8443" {
		t.Fatalf("cancelled jitter still mutated config: %q", conf2.Server)
	}
	if _, err := os.Stat(filepath.Join(stateDir2, accessAddressFileName)); !os.IsNotExist(err) {
		t.Fatalf("cancelled jitter left access-address.json behind: %v", err)
	}
}

func TestAccessAddressRateLimitedSilentAndDuplicateDesiredIgnored(t *testing.T) {
	// 1. 429 rate_limited must NOT emit AGENT_ACCESS_ADDRESS_PROBE_FAILED.
	stateDir := t.TempDir()
	if err := agentconf.Write(stateDir, agentconf.Config{Server: "https://old.example:8443", Token: "tok-1"}); err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	var statusMu sync.Mutex
	var statuses []proto.AccessAddressStatus
	reconnected := make(chan struct{}, 1)
	mig := NewAccessAddressMigration(AccessAddressConfig{
		StateDir:         stateDir,
		ServerSource:     ServerSourceFile,
		InitialServerURL: "https://old.example:8443",
		Jitter:           func(time.Duration) time.Duration { return 0 },
		Probe: func(context.Context, accessAddressProbeOpts) accessAddressProbeResult {
			if attempts.Add(1) == 1 {
				return accessAddressProbeResult{Reason: proto.AccessAddressReasonRateLimited, RetryAfter: 10 * time.Millisecond}
			}
			return accessAddressProbeResult{OK: true}
		},
	})
	mig.BindSession(t.Context(), func(tp string, _ uint64, d any) error {
		if tp == proto.TAccessAddressStatus {
			statusMu.Lock()
			statuses = append(statuses, d.(proto.AccessAddressStatus))
			statusMu.Unlock()
		}
		return nil
	}, Credentials{NodeToken: "tok-1"}, func() { reconnected <- struct{}{} })
	mig.OnDesired(proto.AccessAddress{State: proto.AccessAddressStateSet, URL: "https://new.example:8443", Pins: []string{"p1"}})
	select {
	case <-reconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for retry after 429")
	}
	statusMu.Lock()
	for _, st := range statuses {
		if st.Code == proto.ErrorAgentAccessAddressProbeFailed {
			t.Fatalf("429 rate_limited erroneously reported PROBE_FAILED: %+v", st)
		}
	}
	statusMu.Unlock()

	// 2. Duplicate identical TAccessAddress does not re-probe a succeeded non-persistable agent
	//    and does not cancel an active probe/backoff worker.
	var envProbes atomic.Int32
	doneCh := make(chan struct{}, 2)
	migEnv := NewAccessAddressMigration(AccessAddressConfig{
		StateDir:         stateDir,
		ServerSource:     ServerSourceEnvOverride,
		InitialServerURL: "https://old.example:8443",
		Probe: func(context.Context, accessAddressProbeOpts) accessAddressProbeResult {
			envProbes.Add(1)
			return accessAddressProbeResult{OK: true}
		},
	})
	migEnv.BindSession(t.Context(), func(tp string, _ uint64, _ any) error {
		if tp == proto.TAccessAddressStatus {
			doneCh <- struct{}{}
		}
		return nil
	}, Credentials{NodeToken: "tok-1"}, func() {})
	desired := proto.AccessAddress{State: proto.AccessAddressStateSet, URL: "https://new.example:8443", Pins: []string{"p1"}}
	migEnv.OnDesired(desired)
	<-doneCh
	migEnv.OnDesired(desired)
	time.Sleep(50 * time.Millisecond)
	if envProbes.Load() != 1 {
		t.Fatalf("duplicate TAccessAddress re-probed non-persistable agent: count=%d", envProbes.Load())
	}

	// Active probe worker in backoff must not be cancelled/restarted on duplicate TAccessAddress.
	var failProbes atomic.Int32
	firstFail := make(chan struct{}, 1)
	migBackoff := NewAccessAddressMigration(AccessAddressConfig{
		StateDir:            stateDir,
		ServerSource:        ServerSourceFile,
		InitialServerURL:    "https://old.example:8443",
		ProbeBackoffInitial: time.Hour,
		Probe: func(context.Context, accessAddressProbeOpts) accessAddressProbeResult {
			failProbes.Add(1)
			select {
			case firstFail <- struct{}{}:
			default:
			}
			return accessAddressProbeResult{Reason: proto.AccessAddressReasonConnect}
		},
	})
	migBackoff.BindSession(t.Context(), func(string, uint64, any) error { return nil }, Credentials{NodeToken: "tok-1"}, func() {})
	migBackoff.OnDesired(desired)
	<-firstFail
	time.Sleep(20 * time.Millisecond)
	migBackoff.OnDesired(desired)
	time.Sleep(50 * time.Millisecond)
	if failProbes.Load() != 1 {
		t.Fatalf("duplicate TAccessAddress restarted active backoff probe: count=%d", failProbes.Load())
	}
}
