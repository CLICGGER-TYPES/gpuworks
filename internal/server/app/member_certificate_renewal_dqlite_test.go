//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/testport"
)

// nearExpiryLifetime is the lifetime of the certificates the joined members
// are restarted with: what is left of a thirty-day certificate on its last
// day, shortened so the test can wait for it to run out. It has to outlast
// the restarts and renewals before the wait.
const nearExpiryLifetime = 5 * time.Minute

// renewalMember is one member of a real three-member cluster: its database
// process, store, enrollment listener and the files a renewal installs into.
type renewalMember struct {
	cfg        cluster.DatabaseConfig
	policyPath string
	dataDir    string
	key        []byte
	keyFP      string
	db         *cluster.Database
	store      *store.Store
	bundle     *enrollmentBundle
}

func (m *renewalMember) certificatePath() string {
	return filepath.Join(m.dataDir, enrollmentDirectory, "server.pem")
}

func (m *renewalMember) start(t *testing.T, ctx context.Context, trust *identity.Trust) {
	t.Helper()
	certificate, err := os.ReadFile(m.certificatePath())
	if err != nil {
		t.Fatal(err)
	}
	cfg := m.cfg
	cfg.TLSCertPath = m.certificatePath()
	db, err := cluster.OpenAuthorizedDatabase(ctx, cfg, m.policyPath, trust, certificate, m.key)
	if err != nil {
		t.Fatal(err)
	}
	m.db = db
}

func (m *renewalMember) stop(t *testing.T) {
	t.Helper()
	if m.db != nil {
		if err := m.db.Close(); err != nil {
			t.Error(err)
		}
		m.db = nil
	}
}

// restart stops the member's database to start it again. Its SQL pools may
// still hold connections the other members just dropped, so closing them can
// report a broken pipe; that says nothing about the restart, which start
// checks.
func (m *renewalMember) restart(t *testing.T, ctx context.Context, trust *identity.Trust) {
	t.Helper()
	if err := m.db.Close(); err != nil {
		t.Logf("closing the database before its restart: %v", err)
	}
	m.db = nil
	m.start(t, ctx, trust)
}

// untilAnswered retries a setup read or write while the cluster settles after
// the restarts above: a pool may still hold a connection to a restarted
// member, and an election can interrupt a statement. Twenty failures in a row
// are a real failure.
func untilAnswered(t *testing.T, ctx context.Context, do func() error) {
	t.Helper()
	for attempt := 1; ; attempt++ {
		err := do()
		if err == nil {
			return
		}
		if attempt == 20 {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func writeMemberCertificate(t *testing.T, path string, certificate []byte) {
	t.Helper()
	if err := replaceEnrollmentFile(path, certificate); err != nil {
		t.Fatal(err)
	}
}

func waitForVoters(t *testing.T, ctx context.Context, db *cluster.Database) {
	t.Helper()
	for {
		members, err := db.Members(ctx)
		voters := 0
		for _, m := range members {
			if m.Role == "voter" {
				voters++
			}
		}
		if err == nil && voters == 3 {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the three members are not all voters (members %+v, last error %v): %v", members, err, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// peerRefuses reports whether the database process at address refuses a TLS
// client presenting certificate. A process that accepts the client waits for
// the dqlite protocol's first word, so acceptance is no answer within the
// deadline; refusal is a TLS alert on the first read.
func peerRefuses(t *testing.T, address string, certificate tls.Certificate) bool {
	t.Helper()
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", address, &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, Certificates: []tls.Certificate{certificate}})
	if err != nil {
		return true
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	var buf [1]byte
	_, err = conn.Read(buf[:])
	var alert tls.AlertError
	if errors.As(err, &alert) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return false
	}
	return err != nil && !errors.Is(err, io.EOF)
}

// TestJoinedMembersNearExpiryRenewAndReplicateAfterTheOldCertificatesExpire
// drives a real three-member cluster whose joined members hold certificates
// that are about to run out. Under the renewer's injected clock they renew
// with the database leader through the production route; the renewal is
// installed where each member's database process and server read it. After
// the old certificates have really expired, the seed's database process is
// restarted, so every connection to the joined members is a new handshake,
// and replication must still commit with each member leading in turn.
//
//	GPUWORKS_TEST_STRICT=1 GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite -run TestJoinedMembersNearExpiryRenewAndReplicateAfterTheOldCertificatesExpire ./internal/server/app/
func TestJoinedMembersNearExpiryRenewAndReplicateAfterTheOldCertificatesExpire(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	now := time.Now().UTC()
	clusterID := strings.Repeat("d", 32)
	ca, caKey, err := identity.NewAuthority(clusterID, now)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := identity.CertificateFingerprint(ca)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := identity.LoadAuthority(ca, caKey, clusterID, pin, now)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := identity.NewTrust(ca, clusterID, pin, now)
	if err != nil {
		t.Fatal(err)
	}
	expected := store.ClusterIdentity{ClusterID: clusterID, CAFingerprint: pin, Protocol: store.ClusterProtocolVersion}
	issue := func(key []byte, address string, lifetime time.Duration) []byte {
		t.Helper()
		csr, err := identity.NewMemberCSR(key)
		if err != nil {
			t.Fatal(err)
		}
		fingerprint, err := identity.CSRKeyFingerprint(csr)
		if err != nil {
			t.Fatal(err)
		}
		certificate, err := authority.IssueMember(csr, fingerprint, address, time.Now().UTC(), lifetime)
		if err != nil {
			t.Fatal(err)
		}
		return certificate
	}
	policy := identity.TransportPolicy{ClusterID: clusterID, CAFingerprint: pin, Revision: 1}
	members := make([]*renewalMember, 3)
	for i := range members {
		m := &renewalMember{dataDir: t.TempDir()}
		if err := os.Chmod(m.dataDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(m.dataDir, enrollmentDirectory), 0700); err != nil {
			t.Fatal(err)
		}
		address := testport.Address(t)
		m.cfg = cluster.DatabaseConfig{Dir: filepath.Join(m.dataDir, "gpuworks.db.dqlite"), Address: address, Name: "gpuworks.db"}
		if i > 0 {
			m.cfg.Seeds = []string{members[0].cfg.Address}
		}
		m.policyPath = filepath.Join(m.dataDir, "transport.json")
		if m.key, err = identity.NewMemberKey(); err != nil {
			t.Fatal(err)
		}
		csr, err := identity.NewMemberCSR(m.key)
		if err != nil {
			t.Fatal(err)
		}
		if m.keyFP, err = identity.CSRKeyFingerprint(csr); err != nil {
			t.Fatal(err)
		}
		// The cluster forms with long certificates: how long that takes on
		// a loaded machine must not decide whether a certificate lasts.
		writeMemberCertificate(t, m.certificatePath(), issue(m.key, address, identity.MemberLifetime))
		policy.AllowedKeys = append(policy.AllowedKeys, m.keyFP)
		members[i] = m
	}
	t.Cleanup(func() {
		for _, m := range slices.Backward(members) {
			m.stop(t)
		}
	})
	slices.Sort(policy.AllowedKeys)
	for i, m := range members {
		if err := identity.PublishTransportPolicy(m.policyPath, 0, policy); err != nil {
			t.Fatal(err)
		}
		m.start(t, ctx, trust)
		if i > 0 {
			continue
		}
		st, err := store.OpenReplicated(ctx, m.db.SQL, m.db.Scheduling, bus.New(), store.ReplicatedBackend())
		if err != nil {
			t.Fatal(err)
		}
		if err := st.InitializeSchema(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := st.InitializeClusterIdentity(ctx, expected); err != nil {
			t.Fatal(err)
		}
		if _, err := st.InitializeClusterSeedAdmission(ctx, clusterID, m.keyFP, m.cfg.Address); err != nil {
			t.Fatal(err)
		}
		admin := store.User{TenantID: store.DefaultTenantID, Username: "renewal-admin", Role: "admin"}
		if err := st.DB().Create(&admin).Error; err != nil {
			t.Fatal(err)
		}
		for _, joined := range members[1:] {
			_, token, err := st.IssueClusterInvitation(ctx, clusterID, admin.ID, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.ClaimClusterInvitation(ctx, clusterID, token, joined.keyFP, joined.cfg.Address); err != nil {
				t.Fatal(err)
			}
		}
	}
	waitForVoters(t, ctx, members[0].db)

	// The joined members restart with certificates on their last minutes, as
	// members still holding their thirty-day certificates are.
	old := make(map[int]tls.Certificate)
	var oldNotAfter time.Time
	for i, m := range members[1:] {
		m.stop(t)
		certificate := issue(m.key, m.cfg.Address, nearExpiryLifetime)
		writeMemberCertificate(t, m.certificatePath(), certificate)
		pair, err := tls.X509KeyPair(certificate, m.key)
		if err != nil {
			t.Fatal(err)
		}
		if pair.Leaf, err = x509.ParseCertificate(pair.Certificate[0]); err != nil {
			t.Fatal(err)
		}
		old[i+1] = pair
		oldNotAfter = pair.Leaf.NotAfter
		m.start(t, ctx, trust)
	}
	waitForVoters(t, ctx, members[0].db)
	t.Logf("joined members run with certificates expiring at %s", oldNotAfter.Format(time.RFC3339))

	signer, err := auth.NewTokenSigner("renewal-dqlite-master", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	silent := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, m := range members {
		if m.store, err = store.OpenJoinedMemberStore(ctx, m.db, bus.New()); err != nil {
			t.Fatal(err)
		}
		certificate, err := os.ReadFile(m.certificatePath())
		if err != nil {
			t.Fatal(err)
		}
		member, err := identity.NewMemberCertificate(trust, certificate, m.key, time.Now().UTC(), identity.MemberCertificateOptions{Path: m.certificatePath(), Chain: true})
		if err != nil {
			t.Fatal(err)
		}
		config, err := enrollmentClientTLS(&tls.Config{MinVersion: tls.VersionTLS13, GetCertificate: member.GetCertificate, GetClientCertificate: member.GetClientCertificate}, ca)
		if err != nil {
			t.Fatal(err)
		}
		m.bundle = &enrollmentBundle{info: EnrollmentInfo{ClusterID: clusterID, CAFingerprint: pin, Protocol: store.ClusterProtocolVersion, PublicURL: "https://127.0.0.1"}, dataDir: m.dataDir, issuer: authority, tls: config, trust: trust, ca: ca, member: member}
		var public http.Handler
		untilAnswered(t, ctx, func() (err error) {
			public, err = api.ClusterEnrollmentRouter(ctx, api.ClusterEnrollmentDeps{Store: m.store, Signer: signer, Issuer: authority, PublicURL: m.bundle.info.PublicURL})
			return err
		})
		server, err := newEnrollmentServer("127.0.0.1:0", enrollmentMaterialHandler(m.bundle, m.store, public, nil), m.bundle.tls, silent)
		if err != nil {
			t.Fatal(err)
		}
		if err := server.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			stop, done := context.WithTimeout(context.Background(), 5*time.Second)
			defer done()
			_ = server.Close(stop)
		})
		untilAnswered(t, ctx, func() error {
			return m.store.SetClusterEnrollmentOriginForVerifiedKey(ctx, expected, m.keyFP, "https://"+server.Addr())
		})
	}

	// Renewal, decided under an injected clock ten seconds before the old
	// certificates run out, and asked of whichever member leads.
	clock := oldNotAfter.Add(-10 * time.Second)
	reloaded := true
	for i, m := range members[1:] {
		var log bytes.Buffer
		renewer := newMemberCertificateRenewer(m.bundle, m.store, Config{DataDir: m.dataDir, DBPath: filepath.Join(m.dataDir, "gpuworks.db")}, slog.New(slog.NewTextHandler(&log, nil)))
		renewer.now = func() time.Time { return clock }
		if _, err := renewer.check(ctx); err != nil {
			t.Fatalf("member %d did not renew: %v\n%s", i+1, err, log.String())
		}
		renewed := m.bundle.leaf()
		if renewed.Equal(old[i+1].Leaf) || renewed.NotAfter.Before(oldNotAfter.Add(identity.MemberLifetime-time.Hour)) {
			t.Fatalf("member %d presents %s after renewal", i+1, renewed.NotAfter)
		}
		helper, err := os.ReadFile(filepath.Join(m.cfg.Dir+".helper-tls", "cert.pem"))
		if err != nil {
			t.Fatal(err)
		}
		if leaf, err := identity.ParseMemberCertificate(helper); err != nil || !leaf.Equal(renewed) {
			t.Fatalf("member %d's database process file does not hold the renewal: %v", i+1, err)
		}
		presented, err := m.store.PresentedDatabaseCertificate(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if presented.Equal(renewed) {
			t.Logf("member %d's database process presents the renewal without a restart", i+1)
			continue
		}
		// A database process that reads its certificate only at start: the
		// member says so, reports the earlier expiry, and takes the renewal
		// when it restarts.
		reloaded = false
		if !strings.Contains(log.String(), "database process presents an earlier member certificate") || !renewer.expiresAt().Equal(old[i+1].Leaf.NotAfter) {
			t.Fatalf("member %d did not report its database process's earlier certificate: %s", i+1, log.String())
		}
		t.Logf("member %d's database process reads its certificate only at start; restarting it", i+1)
		m.restart(t, ctx, trust)
		probe, err := store.OpenJoinedMemberStore(ctx, m.db, bus.New())
		if err != nil {
			t.Fatal(err)
		}
		if presented, err := probe.PresentedDatabaseCertificate(ctx); err != nil || !presented.Equal(renewed) {
			t.Fatalf("member %d's restarted database process does not present the renewal: %v", i+1, err)
		}
	}
	t.Logf("database processes reread their certificate: %v", reloaded)
	waitForVoters(t, ctx, members[0].db)

	// Wait, on the real clock the database processes use, for the old
	// certificates to run out.
	if wait := time.Until(oldNotAfter.Add(2 * time.Second)); wait > 0 {
		t.Logf("waiting %s for the old certificates to expire", wait.Round(time.Second))
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(wait):
		}
	}
	// Every connection to the joined members is now a new handshake.
	members[0].restart(t, ctx, trust)
	waitForVoters(t, ctx, members[0].db)
	for i := range members[1:] {
		if !peerRefuses(t, members[0].cfg.Address, old[i+1]) {
			t.Fatalf("the seed's database process accepted member %d's expired certificate", i+1)
		}
	}
	if _, err := members[0].db.SQL.ExecContext(ctx, "CREATE TABLE renewal_probe (leader INTEGER NOT NULL)"); err != nil {
		t.Fatalf("the cluster cannot commit past the old certificates' expiry: %v", err)
	}
	// Each joined member leads in turn and commits: a majority of new
	// connections reaches it and accepts it.
	for i, m := range members[1:] {
		// The leader refuses a transfer to itself.
		if leader, err := m.db.Leader(ctx); err != nil || leader.ID != m.db.ID {
			if err := members[0].db.Transfer(ctx, m.db.ID); err != nil {
				t.Fatalf("leadership did not move to member %d: %v", i+1, err)
			}
		}
		if leader, err := m.db.Leader(ctx); err != nil || leader.ID != m.db.ID {
			t.Fatalf("member %d does not lead after the transfer: %+v %v", i+1, leader, err)
		}
		if _, err := m.db.SQL.ExecContext(ctx, "INSERT INTO renewal_probe (leader) VALUES (?)", int64(m.db.ID)); err != nil {
			t.Fatalf("member %d leads but cannot commit past the old certificates' expiry: %v", i+1, err)
		}
	}
	var rows int
	if err := members[0].db.SQL.QueryRowContext(ctx, "SELECT COUNT(DISTINCT leader) FROM renewal_probe").Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("replicated rows from %d leaders: %v", rows, err)
	}
}
