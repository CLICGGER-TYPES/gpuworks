//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"log/slog"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

const enrollmentShutdownTimeout = 5 * time.Second

// enrollmentWriteTimeout is the listener's absolute bound on writing one
// answer. A handler whose answer takes longer (a diagnostics part) sets its
// own deadline. Tests shorten it.
var enrollmentWriteTimeout = 15 * time.Second

type enrollmentServer struct {
	mu               sync.Mutex
	addr             string
	handler          *enrollmentHandlerGate
	config           *tls.Config
	activeTLS        atomic.Pointer[tls.Config]
	log              *slog.Logger
	run              *enrollmentServerRun
	materialReceiver *materials.Receiver
	materialRequests *materials.RequestTracker
}

type enrollmentServerRun struct {
	server   *http.Server
	listener net.Listener
	served   chan struct{}
	done     chan struct{}
	stopOnce sync.Once
	serveErr error
	stopErr  error
}

func newEnrollmentServer(addr string, handler http.Handler, config *tls.Config, log *slog.Logger) (*enrollmentServer, error) {
	if strings.TrimSpace(addr) == "" || handler == nil {
		return nil, errors.New("enrollment HTTPS requires an address and handler")
	}
	certificates, err := enrollmentCertificates(config)
	if err != nil {
		return nil, err
	}
	config = config.Clone()
	if config.MinVersion == 0 {
		config.MinVersion = tls.VersionTLS12
	}
	if config.MinVersion < tls.VersionTLS12 || config.MinVersion > tls.VersionTLS13 || (config.MaxVersion != 0 && config.MaxVersion < config.MinVersion) {
		return nil, errors.New("enrollment HTTPS requires valid TLS 1.2 or later versions")
	}
	for _, certificate := range certificates {
		if len(certificate.Certificate) == 0 {
			return nil, errors.New("enrollment HTTPS certificate is empty")
		}
		leaf, err := x509.ParseCertificate(certificate.Certificate[0])
		if err != nil {
			return nil, errors.New("enrollment HTTPS certificate is invalid")
		}
		key, ok := certificate.PrivateKey.(crypto.Signer)
		if !ok || key == nil {
			return nil, errors.New("enrollment HTTPS requires a signing private key")
		}
		value := reflect.ValueOf(key)
		if (value.Kind() == reflect.Pointer || value.Kind() == reflect.Slice) && value.IsNil() {
			return nil, errors.New("enrollment HTTPS signing private key is nil")
		}
		if private, ok := key.(ed25519.PrivateKey); ok && len(private) != ed25519.PrivateKeySize {
			return nil, errors.New("enrollment HTTPS signing private key is invalid")
		}
		public, err := x509.MarshalPKIXPublicKey(key.Public())
		if err != nil || !bytes.Equal(public, leaf.RawSubjectPublicKeyInfo) {
			return nil, errors.New("enrollment HTTPS certificate and private key differ")
		}
		if now := time.Now(); now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
			return nil, errors.New("enrollment HTTPS certificate is not currently valid")
		}
	}
	if log == nil {
		log = slog.Default()
	}
	server := &enrollmentServer{addr: addr, handler: newEnrollmentHandlerGate(handler), config: config, log: log}
	server.activeTLS.Store(config.Clone())
	return server, nil
}

// replaceClosedHandler swaps the base router, TLS configuration (via
// GetConfigForClient), and material receiver onto this running listener
// without closing or reopening the socket (ADR 0109 decision 19).
func (s *enrollmentServer) replaceClosedHandler(prepared *enrollmentServer) (*materials.Receiver, error) {
	if s == nil || prepared == nil || s == prepared {
		return nil, errors.New("closed enrollment replacement requires distinct servers")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prepared.mu.Lock()
	defer prepared.mu.Unlock()
	if s.addr != prepared.addr {
		return nil, errors.New("closed enrollment replacement changed listener address")
	}
	if prepared.run != nil {
		return nil, errors.New("prepared closed enrollment server must not be started")
	}
	// Swap the base handler and material receiver BEFORE publishing the
	// relaxed TLS config (VerifyClientCertIfGiven) via activeTLS so an
	// un-certed first-time joiner cannot pass TLS against the old closed-facts
	// router and observe a transient 404 (ADR 0109 decision 19).
	oldReceiver := s.materialReceiver
	s.materialReceiver = prepared.materialReceiver
	if s.materialRequests == nil {
		s.materialRequests = prepared.materialRequests
	}
	s.handler.replaceBase(prepared.handler.baseHandler())
	s.config = prepared.config.Clone()
	s.activeTLS.Store(prepared.config.Clone())
	return oldReceiver, nil
}

// adoptPreparedHandler reuses this server's running TLS listener. The prepared
// server is only a source of routes and must never have been started. A changed
// listener address or TLS identity needs a separate restart, not a live swap.
func (s *enrollmentServer) adoptPreparedHandler(prepared *enrollmentServer) error {
	if s == nil || prepared == nil || s == prepared {
		return errors.New("enrollment handler transfer requires distinct servers")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prepared.mu.Lock()
	defer prepared.mu.Unlock()
	if prepared.run != nil || s.addr != prepared.addr || !sameEnrollmentTLS(s.config, prepared.config) {
		return errors.New("prepared enrollment handler does not match the active listener")
	}
	if s.materialRequests != prepared.materialRequests {
		return errors.New("prepared enrollment handler has a different material work owner")
	}
	if s.materialReceiver != prepared.materialReceiver {
		return errors.New("prepared enrollment handler has a different material receiver")
	}
	s.handler.install(prepared.handler.baseHandler())
	return nil
}

func (s *enrollmentServer) withdrawPreparedHandler() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handler.withdraw()
}

func (s *enrollmentServer) withdrawPreparedHandlerAndWait(ctx context.Context) (*enrollmentHandlerDrain, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handler.withdrawAndWait(ctx)
}

// enrollmentCertificates are the certificates a listener with config presents
// now: its fixed list, or what its GetCertificate selects.
func enrollmentCertificates(config *tls.Config) ([]tls.Certificate, error) {
	if config == nil {
		return nil, errors.New("enrollment HTTPS requires a server certificate")
	}
	if len(config.Certificates) != 0 {
		return config.Certificates, nil
	}
	if config.GetCertificate == nil {
		return nil, errors.New("enrollment HTTPS requires a server certificate")
	}
	certificate, err := config.GetCertificate(&tls.ClientHelloInfo{})
	if err != nil || certificate == nil {
		return nil, errors.New("enrollment HTTPS requires a server certificate")
	}
	return []tls.Certificate{*certificate}, nil
}

func sameEnrollmentTLS(a, b *tls.Config) bool {
	if a == nil || b == nil || a.MinVersion != b.MinVersion || a.MaxVersion != b.MaxVersion || a.ClientAuth != b.ClientAuth || a.SessionTicketsDisabled != b.SessionTicketsDisabled || len(a.Certificates) != len(b.Certificates) || (a.GetCertificate == nil) != (b.GetCertificate == nil) {
		return false
	}
	// Custom TLS hooks may close over different trust state even when their
	// function pointers match. A live transfer cannot prove them equivalent.
	// GetCertificate is the exception: it only selects the member certificate
	// (docs/adr/0119), and what both present now is compared below.
	if a.GetConfigForClient != nil || b.GetConfigForClient != nil || a.VerifyPeerCertificate != nil || b.VerifyPeerCertificate != nil || a.VerifyConnection != nil || b.VerifyConnection != nil {
		return false
	}
	if !slices.Equal(a.CipherSuites, b.CipherSuites) || !slices.Equal(a.CurvePreferences, b.CurvePreferences) || !slices.Equal(a.NextProtos, b.NextProtos) {
		return false
	}
	presentedA, errA := enrollmentCertificates(a)
	presentedB, errB := enrollmentCertificates(b)
	if errA != nil || errB != nil || len(presentedA) != len(presentedB) {
		return false
	}
	for i := range presentedA {
		if len(presentedA[i].Certificate) != len(presentedB[i].Certificate) {
			return false
		}
		for j := range presentedA[i].Certificate {
			if !bytes.Equal(presentedA[i].Certificate[j], presentedB[i].Certificate[j]) {
				return false
			}
		}
	}
	if (a.ClientCAs == nil) != (b.ClientCAs == nil) {
		return false
	}
	return a.ClientCAs == nil || a.ClientCAs.Equal(b.ClientCAs)
}

func (s *enrollmentServer) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.run != nil {
		select {
		case <-s.run.done:
		default:
			return errors.New("enrollment HTTPS server is already running or stopping")
		}
	}
	if s.materialRequests != nil {
		if err := s.materialRequests.Reopen(); err != nil {
			return err
		}
	}
	s.handler.withdraw()
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.addr)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		_ = listener.Close()
		return err
	}
	liveTLS := s.activeTLS.Load().Clone()
	liveTLS.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
		return s.activeTLS.Load(), nil
	}
	run := &enrollmentServerRun{
		listener: tls.NewListener(listener, liveTLS),
		served:   make(chan struct{}), done: make(chan struct{}),
		server: &http.Server{
			Handler: s.handler, ErrorLog: slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
			ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
			WriteTimeout: enrollmentWriteTimeout, IdleTimeout: 30 * time.Second,
		},
	}
	s.run = run
	go func() {
		run.serveErr = run.server.Serve(run.listener)
		if errors.Is(run.serveErr, http.ErrServerClosed) {
			run.serveErr = nil
		}
		close(run.served)
		if run.serveErr == nil {
			return
		}
		shutdown, cancel := context.WithTimeout(context.Background(), enrollmentShutdownTimeout)
		defer cancel()
		_ = run.close(shutdown)
	}()
	go func() {
		select {
		case <-ctx.Done():
			// The run's context ends when the member stops: the close waits
			// for the admitted material requests as long as the stop's other
			// steps that wait for storage (ADR 0112, decision 10).
			shutdown, cancel := context.WithTimeout(context.Background(), memberStopStep(cluster.ProcessStorageTier()))
			defer cancel()
			_ = run.close(shutdown)
		case <-run.done:
		}
	}()
	return nil
}

func (s *enrollmentServer) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run == nil {
		return s.addr
	}
	return s.run.listener.Addr().String()
}

func (s *enrollmentServer) Wait() error {
	s.mu.Lock()
	run := s.run
	s.mu.Unlock()
	if run == nil {
		return errors.New("enrollment HTTPS server has not started")
	}
	<-run.done
	return run.stopErr
}

// Close waits for graceful shutdown. On timeout it force-closes connections;
// callers must also Wait before restarting after an unsuccessful Close.
func (s *enrollmentServer) Close(ctx context.Context) error {
	s.mu.Lock()
	s.handler.withdraw()
	run := s.run
	requests := s.materialRequests
	if requests != nil {
		requests.CloseAdmissions()
	}
	s.mu.Unlock()
	var err error
	if run == nil {
		if requests != nil {
			return requests.Wait(ctx)
		}
		return nil
	}
	err = run.close(ctx)
	if requests != nil {
		waitErr := requests.Wait(ctx)
		if waitErr == nil && ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			select {
			case <-run.done:
				// A prior forced close can retain its old timeout result. A
				// later call may release its owner only after Serve stopped and
				// every material handler has actually returned.
				return nil
			default:
			}
		}
		err = errors.Join(err, waitErr)
	}
	return err
}

func (r *enrollmentServerRun) close(ctx context.Context) error {
	select {
	case <-r.done:
		return r.stopErr
	default:
	}
	r.stopOnce.Do(func() {
		go func() {
			r.stopErr = r.server.Shutdown(ctx)
			if r.stopErr != nil {
				r.stopErr = errors.Join(r.stopErr, r.server.Close())
			}
			// Shutdown may win the race before Serve registers its listener.
			r.stopErr = errors.Join(r.stopErr, r.closeListener())
			<-r.served
			r.stopErr = errors.Join(r.stopErr, r.serveErr)
			close(r.done)
		}()
	})
	select {
	case <-r.done:
		return r.stopErr
	case <-ctx.Done():
		return errors.Join(ctx.Err(), r.server.Close(), r.closeListener())
	}
}

func (r *enrollmentServerRun) closeListener() error {
	err := r.listener.Close()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}
