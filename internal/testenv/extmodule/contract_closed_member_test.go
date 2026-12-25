//go:build linux && dqlite

package extmodule

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
	"gpuworks.ai/gpuworks/internal/testenv/testport"
)

func requireClosedMemberDatabaseHelper(t *testing.T) {
	t.Helper()
	path := os.Getenv("GPUWORKS_DQLITE_BIN")
	if info, err := os.Stat(path); path != "" && err == nil && info.Mode().IsRegular() {
		return
	}
	if os.Getenv("GPUWORKS_TEST_STRICT") == "1" {
		t.Fatal("GPUWORKS_DQLITE_BIN must name the gpuworks-dqlite executable")
	}
	t.Skip("GPUWORKS_DQLITE_BIN does not name the gpuworks-dqlite executable")
}

// closedChannelModule is an extension module with a schema that grows by one
// migration on upgrade, and implements both ClosedMemberAnswerer and
// ClosedMemberStreamer.
type closedChannelModule struct {
	steps int
	label string
}

func (closedChannelModule) Name() string { return "closedchan" }

func (m closedChannelModule) Migrations() store.MigrationSet {
	all := []store.Migration{
		{Version: 1, Name: "create_items", Apply: func(tx *gorm.DB) error {
			return tx.Exec("CREATE TABLE ext_closedchan_items (id INTEGER PRIMARY KEY)").Error
		}},
		{Version: 2, Name: "create_tags", Apply: func(tx *gorm.DB) error {
			return tx.Exec("CREATE TABLE ext_closedchan_tags (id INTEGER PRIMARY KEY)").Error
		}},
	}
	return store.MigrationSet{Namespace: "closedchan", TablePrefix: "ext_closedchan_", Migrations: all[:m.steps]}
}

func (m closedChannelModule) AnswerClosedMember(_ context.Context, cfg app.Config, question []byte) ([]byte, error) {
	return []byte(m.label + ":" + filepath.Base(cfg.DataDir) + ":" + string(question)), nil
}

func (m closedChannelModule) StreamClosedMember(_ context.Context, _ app.Config, question []byte, w http.ResponseWriter) error {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(append([]byte("stream:"+m.label+":"+string(question)+":"), bytes.Repeat([]byte("z"), app.MemberQuestionLimit+4096)...)); err != nil {
		return err
	}
	return nil
}

type contractClusterMember struct {
	name             string
	cfg              app.Config
	enroll, database string
	logFile          string
	app              *app.App
	stopRun          context.CancelFunc
	done             chan error
	token            string
}

func newContractClusterMember(t *testing.T, name string, ports proto.PortRange, mod app.Module) *contractClusterMember {
	t.Helper()
	root := t.TempDir()
	data := filepath.Join(root, "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	m := &contractClusterMember{
		name:     name,
		enroll:   testport.Address(t),
		database: testport.Address(t),
		logFile:  filepath.Join(root, "server.log"),
		cfg: app.Config{
			DataDir:       data,
			DBPath:        filepath.Join(data, "gpuworks.db"),
			Addr:          testport.Address(t),
			AdminUser:     "admin",
			AdminPassword: testenv.AdminPassword,
			EnginePorts:   ports,
			Extensions:    app.Extensions{Modules: []app.Module{mod}},
		},
	}
	t.Cleanup(func() {
		if t.Failed() {
			logged, _ := os.ReadFile(m.logFile)
			if len(logged) > 64<<10 {
				logged = logged[len(logged)-64<<10:]
			}
			t.Logf("%s server log (tail):\n%s", m.name, logged)
		}
	})
	return m
}

func (m *contractClusterMember) seed(t *testing.T) {
	t.Helper()
	created, err := app.New(m.cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if err := created.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	if _, err := app.InitializeEnrollment(ctx, m.cfg, m.enroll, "https://"+m.enroll); err != nil {
		t.Fatal(err)
	}
	if _, err := app.ActivateDatabaseAddress(ctx, m.cfg, m.database); err != nil {
		t.Fatal(err)
	}
}

func (m *contractClusterMember) run(t *testing.T) {
	t.Helper()
	file, err := os.OpenFile(m.logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	a, err := app.New(m.cfg, slog.New(slog.NewTextHandler(file, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatalf("%s: %v", m.name, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	m.app, m.stopRun, m.done, m.token = a, cancel, done, ""
	t.Cleanup(func() {
		if m.app == a {
			m.stop(t)
		}
	})
}

func (m *contractClusterMember) stop(t *testing.T) {
	t.Helper()
	m.stopRun()
	select {
	case err := <-m.done:
		if err != nil {
			t.Errorf("%s stopped with %v", m.name, err)
		}
	case <-time.After(time.Minute):
		t.Fatalf("%s did not stop within a minute", m.name)
	}
	if err := m.app.Close(); err != nil {
		t.Fatalf("%s close: %v", m.name, err)
	}
	m.app = nil
}

func (m *contractClusterMember) ready() int {
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Get("http://" + m.cfg.Addr + "/api/v1/readyz")
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func (m *contractClusterMember) awaitReady(t *testing.T) {
	t.Helper()
	contractEventually(t, m.name+" ready", 3*time.Minute, func() bool { return m.ready() == http.StatusOK })
}

func (m *contractClusterMember) login(t *testing.T) string {
	t.Helper()
	if m.token != "" {
		return m.token
	}
	body, _ := json.Marshal(map[string]string{"username": "admin", "password": testenv.AdminPassword})
	var token string
	contractEventually(t, "login on "+m.name, time.Minute, func() bool {
		resp, err := http.Post("http://"+m.cfg.Addr+"/api/v1/auth/login", "application/json", bytes.NewReader(body))
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return false
		}
		var out struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Token == "" {
			return false
		}
		token = out.Token
		return true
	})
	m.token = token
	return token
}

func (m *contractClusterMember) invite(t *testing.T, joiner *contractClusterMember) dto.ClusterInvitationResponse {
	t.Helper()
	ca, err := os.ReadFile(filepath.Join(m.cfg.DataDir, "cluster-enrollment", "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("cluster CA unavailable")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}
	defer transport.CloseIdleConnections()
	body, _ := json.Marshal(map[string]any{"valid_for_seconds": 3600, "authorized_enrollment_origin": "https://" + joiner.enroll})
	req, _ := http.NewRequest(http.MethodPost, "https://"+m.enroll+"/api/v1/cluster/invitations", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+m.login(t))
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Transport: transport, Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var inv dto.ClusterInvitationResponse
	if err := json.NewDecoder(resp.Body).Decode(&inv); err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("invitation for %s: %d %v", joiner.name, resp.StatusCode, err)
	}
	return inv
}

func (m *contractClusterMember) join(t *testing.T, seed *contractClusterMember) *app.ClusterRaftSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	inv := seed.invite(t, m)
	target := app.ClusterJoinTarget{
		ClusterID: inv.ClusterID, CAFingerprint: inv.CAFingerprint, Protocol: inv.Protocol,
		EnrollmentURL: inv.EnrollmentURL, EnrollmentOrigin: "https://" + m.enroll, EnrollmentListen: m.enroll, Address: m.database,
	}
	for _, step := range []struct {
		name string
		run  func() error
	}{
		{"prepare", func() error { _, err := app.PrepareClusterJoin(ctx, m.cfg, target); return err }},
		{"materials", func() error { _, err := app.ReceiveClusterMaterials(ctx, m.cfg, target, inv.Token); return err }},
		{"transport policy", func() error { return app.ReceiveClusterTransportPolicy(ctx, m.cfg, target) }},
		{"catalog", func() error { return app.ReceiveClusterCatalog(ctx, m.cfg, target) }},
		{"transport", func() error { return app.VerifyClusterJoinTransport(ctx, m.cfg, target) }},
		{"origin", func() error { return app.RegisterClusterJoinOrigin(ctx, m.cfg, target) }},
	} {
		if err := step.run(); err != nil {
			t.Fatalf("%s join %s: %v", m.name, step.name, err)
		}
	}
	session, _, err := app.JoinCluster(ctx, m.cfg, target)
	if err != nil {
		t.Fatalf("%s join: %v", m.name, err)
	}
	return session
}

func contractEventually(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(within); !ok(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within %s", what, within)
		}
	}
}

func mintUnadmittedCallerConfig(t *testing.T, seedDataDir string) app.Config {
	t.Helper()
	dir := filepath.Join(seedDataDir, "cluster-enrollment")
	cfgBytes, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var info app.EnrollmentInfo
	if err := json.Unmarshal(cfgBytes, &info); err != nil {
		t.Fatal(err)
	}
	caPEM, err := os.ReadFile(filepath.Join(dir, "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	caKeyPEM, err := os.ReadFile(filepath.Join(dir, "ca.key"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	auth, err := identity.LoadAuthority(caPEM, caKeyPEM, info.ClusterID, info.CAFingerprint, now)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM, err := identity.NewMemberKey()
	if err != nil {
		t.Fatal(err)
	}
	csr, err := identity.NewMemberCSR(keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	fp, err := identity.CSRKeyFingerprint(csr)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, err := auth.IssueMember(csr, fp, "127.0.0.1:9999", now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	callerData := t.TempDir()
	enrollDir := filepath.Join(callerData, "cluster-enrollment")
	if err := os.MkdirAll(enrollDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{
		"config.json": cfgBytes,
		"ca.pem":      caPEM,
		"server.pem":  certPEM,
		"server.key":  keyPEM,
	} {
		if err := os.WriteFile(filepath.Join(enrollDir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return app.Config{DataDir: callerData}
}

func TestClosedMemberExtensionChannelContract(t *testing.T) {
	requireClosedMemberDatabaseHelper(t)
	t.Setenv("GPUWORKS_MASTER_SECRET", "")

	start, end := testenv.ReserveEnginePorts(t)
	ports := proto.PortRange{Start: start, End: end}
	seed := newContractClusterMember(t, "seed", ports, closedChannelModule{steps: 1, label: "seed"})
	second := newContractClusterMember(t, "second", ports, closedChannelModule{steps: 1, label: "second"})
	third := newContractClusterMember(t, "third", ports, closedChannelModule{steps: 1, label: "third"})

	seed.seed(t)
	seed.run(t)
	seed.awaitReady(t)

	s2 := second.join(t, seed)
	s3 := third.join(t, seed)
	if err := s2.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s3.Close(); err != nil {
		t.Fatal(err)
	}
	second.run(t)
	third.run(t)
	seed.stop(t)
	seed.run(t)
	for _, m := range []*contractClusterMember{seed, second, third} {
		m.awaitReady(t)
	}

	// Discover all 3 members with origins and pinned key fingerprints.
	peers, err := app.DiscoverClusterPeers(t.Context(), seed.cfg, 15*time.Second)
	if err != nil {
		t.Fatalf("DiscoverClusterPeers: %v", err)
	}
	if len(peers) != 3 {
		t.Fatalf("DiscoverClusterPeers = %+v, want 3 peers", peers)
	}
	byOrigin := map[string]app.ClusterPeerEndpoint{}
	for _, p := range peers {
		if p.ID == 0 || p.Address == "" || p.EnrollmentOrigin == "" || p.KeyFingerprint == "" {
			t.Fatalf("incomplete peer endpoint: %+v", p)
		}
		byOrigin[p.EnrollmentOrigin] = p
	}

	// Pick a follower to swap to an ahead-of-schema build so its business stays CLOSED.
	target := third
	caller := seed
	if st, err := app.ClusterUpgradeStepOnPeer(t.Context(), seed.cfg, "https://"+third.enroll, byOrigin["https://"+third.enroll].KeyFingerprint, enrollment.ClusterUpgradeStatus, 10*time.Second); err == nil && st.Leader {
		target = second
	}
	targetPeer := byOrigin["https://"+target.enroll]

	// First verify open member also serves /_cluster/x/<module>.
	if out, err := app.AskClosedMember(t.Context(), caller.cfg, targetPeer.EnrollmentOrigin, targetPeer.KeyFingerprint, "closedchan", []byte("while-open")); err != nil || string(out) != target.name+":data:while-open" {
		t.Fatalf("AskClosedMember while open = %q, %v", out, err)
	}

	// Restart target with an extra extension migration so its business stays CLOSED.
	target.stop(t)
	target.cfg.Extensions = app.Extensions{Modules: []app.Module{closedChannelModule{steps: 2, label: target.name + "-closed"}}}
	target.run(t)

	// Wait until target's enrollment listener answers with KnownExtensions=2 and business is CLOSED (readyz 503).
	contractEventually(t, target.name+" closed ahead-of-schema", time.Minute, func() bool {
		if target.ready() != http.StatusServiceUnavailable {
			return false
		}
		view, err := app.ClusterUpgradeStepOnPeer(t.Context(), caller.cfg, targetPeer.EnrollmentOrigin, targetPeer.KeyFingerprint, enrollment.ClusterUpgradeStatus, 5*time.Second)
		return err == nil && view.KnownExtensions == 2 && view.AppliedExtensions == 1
	})

	// (a) AskClosedMember, StreamClosedMember, and ClusterUpgradeStepOnPeer all work while target's business is CLOSED.
	reply, err := app.AskClosedMember(t.Context(), caller.cfg, targetPeer.EnrollmentOrigin, targetPeer.KeyFingerprint, "closedchan", []byte("while-closed"))
	if err != nil || string(reply) != target.name+"-closed:data:while-closed" {
		t.Fatalf("AskClosedMember while closed = %q, %v", reply, err)
	}
	var streamed bytes.Buffer
	if err := app.StreamClosedMember(t.Context(), caller.cfg, targetPeer.EnrollmentOrigin, targetPeer.KeyFingerprint, "closedchan", []byte("backup"), &streamed); err != nil {
		t.Fatalf("StreamClosedMember while closed: %v", err)
	}
	wantPrefix := "stream:" + target.name + "-closed:backup:"
	if !strings.HasPrefix(streamed.String(), wantPrefix) || streamed.Len() != len(wantPrefix)+app.MemberQuestionLimit+4096 {
		t.Fatalf("StreamClosedMember got %d bytes (prefix ok=%v)", streamed.Len(), strings.HasPrefix(streamed.String(), wantPrefix))
	}
	step, err := app.ClusterUpgradeStepOnPeer(t.Context(), caller.cfg, targetPeer.EnrollmentOrigin, targetPeer.KeyFingerprint, enrollment.ClusterUpgradeStatus, 10*time.Second)
	if err != nil || step.KnownExtensions != 2 || step.AppliedExtensions != 1 {
		t.Fatalf("ClusterUpgradeStepOnPeer while closed = %+v, %v", step, err)
	}

	// (b) Un-admitted member gets 403 on both ask and stream; unknown module gets 404; wrong pin fails TLS.
	unadmittedCfg := mintUnadmittedCallerConfig(t, seed.cfg.DataDir)
	var statusErr *enrollment.StatusError
	if _, err := app.AskClosedMember(t.Context(), unadmittedCfg, targetPeer.EnrollmentOrigin, targetPeer.KeyFingerprint, "closedchan", []byte("nope")); !errors.As(err, &statusErr) || statusErr.Code != http.StatusForbidden {
		t.Fatalf("unadmitted AskClosedMember = %v, want 403", err)
	}
	if err := app.StreamClosedMember(t.Context(), unadmittedCfg, targetPeer.EnrollmentOrigin, targetPeer.KeyFingerprint, "closedchan", []byte("nope"), io.Discard); !errors.As(err, &statusErr) || statusErr.Code != http.StatusForbidden {
		t.Fatalf("unadmitted StreamClosedMember = %v, want 403", err)
	}
	if _, err := app.AskClosedMember(t.Context(), caller.cfg, targetPeer.EnrollmentOrigin, targetPeer.KeyFingerprint, "unknownmod", []byte("ping")); !errors.As(err, &statusErr) || statusErr.Code != http.StatusNotFound {
		t.Fatalf("unknown module AskClosedMember = %v, want 404", err)
	}
	if _, err := app.AskClosedMember(t.Context(), caller.cfg, targetPeer.EnrollmentOrigin, strings.Repeat("a", 64), "closedchan", []byte("ping")); err == nil || errors.As(err, &statusErr) {
		t.Fatalf("wrong peer key pin = %v, want TLS error", err)
	}

	// (c) Oversized request gets 413 from the real member listener.
	oversized := bytes.Repeat([]byte("q"), app.MemberQuestionLimit+1)
	if _, err := app.AskClosedMember(t.Context(), caller.cfg, targetPeer.EnrollmentOrigin, targetPeer.KeyFingerprint, "closedchan", oversized); err == nil {
		t.Fatal("oversized AskClosedMember was not rejected locally")
	}
	callerEnrollDir := filepath.Join(caller.cfg.DataDir, "cluster-enrollment")
	cfgRaw, err := os.ReadFile(filepath.Join(callerEnrollDir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var callerInfo app.EnrollmentInfo
	if err := json.Unmarshal(cfgRaw, &callerInfo); err != nil {
		t.Fatal(err)
	}
	callerCert, err := os.ReadFile(filepath.Join(callerEnrollDir, "server.pem"))
	if err != nil {
		t.Fatal(err)
	}
	callerKey, err := os.ReadFile(filepath.Join(callerEnrollDir, "server.key"))
	if err != nil {
		t.Fatal(err)
	}
	rawClient, err := enrollment.NewClient(targetPeer.EnrollmentOrigin+"/api/v1/cluster/enrollment/certificate", callerInfo.ClusterID, callerInfo.CAFingerprint, callerInfo.Protocol)
	if err != nil {
		t.Fatal(err)
	}
	defer rawClient.Close()
	if _, err := rawClient.AskClusterExtension(t.Context(), callerCert, callerKey, "closedchan", oversized, app.MemberQuestionLimit, targetPeer.KeyFingerprint); !errors.As(err, &statusErr) || statusErr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized AskClusterExtension = %v, want 413", err)
	}

	// (d) Stop the other two members so NO DB leader exists (quorum lost).
	// AskClosedMember and StreamClosedMember from a stopped member's on-disk
	// credentials still work against the lone closed member, and
	// DiscoverClusterPeers still resolves the persisted members without error.
	for _, m := range []*contractClusterMember{seed, second, third} {
		if m != target {
			m.stop(t)
		}
	}
	noLeaderReply, err := app.AskClosedMember(t.Context(), caller.cfg, targetPeer.EnrollmentOrigin, targetPeer.KeyFingerprint, "closedchan", []byte("no-leader"))
	if err != nil || string(noLeaderReply) != target.name+"-closed:data:no-leader" {
		t.Fatalf("AskClosedMember without DB leader = %q, %v", noLeaderReply, err)
	}
	var noLeaderStream bytes.Buffer
	if err := app.StreamClosedMember(t.Context(), caller.cfg, targetPeer.EnrollmentOrigin, targetPeer.KeyFingerprint, "closedchan", []byte("no-leader-stream"), &noLeaderStream); err != nil || !strings.HasPrefix(noLeaderStream.String(), "stream:"+target.name+"-closed:no-leader-stream:") {
		t.Fatalf("StreamClosedMember without DB leader = %d bytes, %v", noLeaderStream.Len(), err)
	}
	persistedPeers, err := app.DiscoverClusterPeers(t.Context(), target.cfg, 3*time.Second)
	if err != nil || len(persistedPeers) != 3 {
		t.Fatalf("DiscoverClusterPeers without DB leader = %+v, %v; want 3 persisted peers", persistedPeers, err)
	}
}
