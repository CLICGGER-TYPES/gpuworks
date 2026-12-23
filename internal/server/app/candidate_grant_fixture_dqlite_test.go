//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/testport"
)

type candidateGrantFixture struct {
	authority    *identity.Authority
	authorityKey []byte
	stores       []*store.Store
	databases    []*cluster.Database
	bundles      []*enrollmentBundle
	receivers    []*materialReceiver
	pointers     []store.MaterialManifestRecord
	keys         []string
	pairs        []tls.Certificate
	requests     atomic.Int64
	// asked counts every request each member's material endpoint received;
	// down makes a member's endpoint drop its connections unanswered.
	asked  [3]atomic.Int64
	down   [3]atomic.Bool
	mu     sync.Mutex
	before func()
	// served, when set, runs after a member's holder answered a batch read
	// and before that answer reaches the caller: whatever it changes, the
	// answer does not see, and the caller's next step does. index is the
	// member and answer the holder's answer.
	served func(index int, answer *httptest.ResponseRecorder)
	// intercept, when set, sees every request to a fixture's member
	// endpoints first: index is the member, and an answer of true means it
	// has handled the request.
	intercept func(index int, w http.ResponseWriter, r *http.Request) bool
}

// The fixture owns actual authorized native voters and production mTLS batch
// handlers. Its immutable inventory has no catalog or benchmark consumers and
// needs only the installed shared master and one agent override.
//
// It is built under the test's own context, with its own generous bound
// (candidateGrantFixtureSetupTimeout), not under a test's budget: three real
// database helpers forming a cluster take as long as the machine lets them,
// and a test's budget is for the behavior it checks, so a test starts its
// budget once the fixture is up.
func newCandidateGrantFixture(t *testing.T) *candidateGrantFixture {
	t.Helper()
	return newCandidateGrantFixtureWithSourceID(t, 0)
}

// candidateGrantFixtureSetupTimeout bounds building the fixture, so a
// cluster that never forms fails with the step it was in rather than at
// go test -timeout. It is not a budget: the build took 24-44 s on a build
// machine at load 55-61, and the build plus the first proof took past 60 s
// at load 41-85, so ten minutes is far above any cluster that forms. Nothing
// started here keeps the context: the database helpers run until their
// Close, not until the context ends.
const candidateGrantFixtureSetupTimeout = 10 * time.Minute

func newCandidateGrantFixtureWithSourceID(t *testing.T, sourceID uint64) *candidateGrantFixture {
	t.Helper()
	started := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), candidateGrantFixtureSetupTimeout)
	defer cancel()
	defer func() { t.Logf("candidate grant fixture built in %s", time.Since(started).Round(time.Millisecond)) }()
	f := &candidateGrantFixture{}
	now := time.Now().UTC()
	clusterID := strings.Repeat("a", 32)
	ca, caKey, err := identity.NewAuthority(clusterID, now)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := identity.CertificateFingerprint(ca)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := identity.NewTrust(ca, clusterID, pin, now)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := identity.LoadAuthority(ca, caKey, clusterID, pin, now)
	if err != nil {
		t.Fatal(err)
	}
	f.authority = authority
	f.authorityKey = caKey
	expected := store.ClusterIdentity{ClusterID: clusterID, CAFingerprint: pin, Protocol: store.ClusterProtocolVersion}
	var configs []cluster.DatabaseConfig
	var certificates, privateKeys [][]byte
	policy := identity.TransportPolicy{ClusterID: clusterID, CAFingerprint: pin, Revision: 1}
	for range 3 {
		address := testport.Address(t)
		key, err := identity.NewMemberKey()
		if err != nil {
			t.Fatal(err)
		}
		csr, err := identity.NewMemberCSR(key)
		if err != nil {
			t.Fatal(err)
		}
		fingerprint, err := identity.CSRKeyFingerprint(csr)
		if err != nil {
			t.Fatal(err)
		}
		certificate, err := authority.IssueMember(csr, fingerprint, address, now, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		dataDir := t.TempDir()
		if err := os.Chmod(dataDir, 0700); err != nil {
			t.Fatal(err)
		}
		configs = append(configs, cluster.DatabaseConfig{Dir: filepath.Join(dataDir, "database"), Address: address, Name: "gpuworks.db"})
		certificates, privateKeys = append(certificates, certificate), append(privateKeys, key)
		f.keys = append(f.keys, fingerprint)
		policy.AllowedKeys = append(policy.AllowedKeys, fingerprint)
	}
	slices.Sort(policy.AllowedKeys)
	for i, cfg := range configs {
		policyPath := filepath.Join(filepath.Dir(cfg.Dir), "transport.json")
		if err := identity.PublishTransportPolicy(policyPath, 0, policy); err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			cfg.Seeds = []string{configs[0].Address}
		}
		if i == 1 && sourceID != 0 {
			if _, err := cluster.PrepareJoinIdentity(ctx, cfg.Dir, cfg.Address, cfg.Seeds); err != nil {
				t.Fatal(err)
			}
			// Use a real persisted joining ID with the high uint64 bit set. The
			// native SDK loads this ID unchanged; SQL stores its int64 bit pattern.
			info := fmt.Sprintf("ID: %d\nAddress: %q\nRole: 0\n", sourceID, cfg.Address)
			if err := os.WriteFile(filepath.Join(cfg.Dir, "info.yaml"), []byte(info), 0600); err != nil {
				t.Fatal(err)
			}
		}
		db, err := cluster.OpenAuthorizedDatabase(ctx, cfg, policyPath, trust, certificates[i], privateKeys[i])
		if err != nil {
			t.Fatal(err)
		}
		f.databases = append(f.databases, db)
		t.Cleanup(func() {
			if err := db.Close(); err != nil {
				t.Error(err)
			}
		})
		if i == 0 {
			st, err := store.OpenReplicated(ctx, db.SQL, db.Scheduling, bus.New(), store.ReplicatedBackend())
			if err != nil {
				t.Fatal(err)
			}
			if err := st.InitializeSchema(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := st.InitializeClusterIdentity(ctx, expected); err != nil {
				t.Fatal(err)
			}
			if _, err := st.InitializeClusterSeedAdmission(ctx, clusterID, f.keys[0], configs[0].Address); err != nil {
				t.Fatal(err)
			}
			admin := store.User{TenantID: store.DefaultTenantID, Username: "grant-proof-admin", Role: "admin"}
			if err := st.DB().Create(&admin).Error; err != nil {
				t.Fatal(err)
			}
			for index := 1; index < 3; index++ {
				_, token, err := st.IssueClusterInvitation(ctx, clusterID, admin.ID, time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := st.ClaimClusterInvitation(ctx, clusterID, token, f.keys[index], configs[index].Address); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	waitForAllVoters(t, ctx, f.databases)
	for i, db := range f.databases {
		var st *store.Store
		retryClusterSetup(t, ctx, fmt.Sprintf("open joined store %d", i), func() error {
			var openErr error
			st, openErr = store.OpenJoinedMemberStore(ctx, db, bus.New())
			return openErr
		})
		f.stores = append(f.stores, st)
		pair, err := tls.X509KeyPair(append(bytes.Clone(certificates[i]), ca...), privateKeys[i])
		if err != nil {
			t.Fatal(err)
		}
		f.pairs = append(f.pairs, pair)
		serverTLS, err := enrollmentClientTLS(&tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}}, ca)
		if err != nil {
			t.Fatal(err)
		}
		bundle := &enrollmentBundle{info: EnrollmentInfo{ClusterID: clusterID, CAFingerprint: pin, Protocol: store.ClusterProtocolVersion}, tls: serverTLS, trust: trust, ca: ca}
		f.bundles = append(f.bundles, bundle)
		receiverRoot := filepath.Join(filepath.Dir(configs[i].Dir), "material-replicas")
		if err := os.MkdirAll(receiverRoot, 0700); err != nil {
			t.Fatal(err)
		}
		receiver, err := newMaterialReceiver(receiverRoot, db.ID)
		if err != nil {
			t.Fatal(err)
		}
		f.receivers = append(f.receivers, receiver)
		handler := enrollmentMaterialHandlerWithReceiver(bundle, st, http.NotFoundHandler(), nil, receiver)
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.asked[i].Add(1)
			f.mu.Lock()
			intercept := f.intercept
			f.mu.Unlock()
			if intercept != nil && intercept(i, w, r) {
				return
			}
			if f.down[i].Load() {
				if hijacker, ok := w.(http.Hijacker); ok {
					if conn, _, err := hijacker.Hijack(); err == nil {
						_ = conn.Close()
						return
					}
				}
			}
			if r.Method == http.MethodPost && r.URL.Path == materialBatchPath {
				f.requests.Add(1)
				f.mu.Lock()
				before, served := f.before, f.served
				f.mu.Unlock()
				if before != nil {
					before()
				}
				if served != nil {
					answer := httptest.NewRecorder()
					handler.ServeHTTP(answer, r)
					served(i, answer)
					for key, values := range answer.Header() {
						w.Header()[key] = values
					}
					w.WriteHeader(answer.Code)
					_, _ = w.Write(answer.Body.Bytes())
					return
				}
			}
			handler.ServeHTTP(w, r)
		}))
		server.TLS = serverTLS.Clone()
		server.StartTLS()
		t.Cleanup(server.Close)
		bundle.info.PublicURL = server.URL
		retryClusterSetup(t, ctx, fmt.Sprintf("set enrollment origin %d", i), func() error {
			return st.SetClusterEnrollmentOriginForVerifiedKey(ctx, expected, f.keys[i], server.URL)
		})
	}
	master, override := []byte("shared tiny master"), []byte("tiny agent override")
	for i, receiver := range f.receivers {
		dataDir := filepath.Dir(receiver.Root())
		if err := os.MkdirAll(filepath.Join(dataDir, "dl"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dataDir, "master.key"), master, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dataDir, "dl", "tiny-agent"), override, 0600); err != nil {
			t.Fatal(err)
		}
		// A member's canonical copies hold the agent override; the master
		// key, a secret, is only at its consumer path (ADR 0148 decision 1).
		f.put(t, ctx, i, override)
	}
	for source := 1; source < 3; source++ {
		f.pointers = append(f.pointers, f.publish(t, ctx, source))
	}
	f.openHolders(t)
	return f
}

// want gives member index's holder routes a wanted set of digests, as its
// last derivation would, so it serves them (ADR 0148 decision 1).
func (f *candidateGrantFixture) want(index int, digests ...string) {
	var wanted materialWanted
	for _, digest := range digests {
		wanted.Items = append(wanted.Items, materialsync.Item{Class: MaterialModelLogo, Key: digest, Path: "model-logos/" + digest + ".png"})
	}
	f.receivers[index].Holders().RememberWanted(wanted)
}

// openHolders opens every member's holder routes as its replication loop
// does after its first derivation and cleanup, with the fixture's members as
// the database members it observed and the publications as that cleanup
// reads them (ADR 0148 decision 1). The fixture runs no loop of its own.
func (f *candidateGrantFixture) openHolders(t *testing.T) {
	t.Helper()
	f.readPublications(t)
	members := make([]store.ClusterTransportMember, 0, len(f.databases))
	for i, db := range f.databases {
		members = append(members, store.ClusterTransportMember{ID: db.ID, KeyFingerprint: f.keys[i]})
	}
	for _, receiver := range f.receivers {
		openMaterialHoldersForTest(receiver, materialWanted{}, members...)
	}
}

// publish records a member as a source of the fixture's two material files:
// its manifest is put on every member and its pointer written to the
// database. The fixture publishes the second and third member; a test that
// needs the first as a source as well calls it.
func (f *candidateGrantFixture) publish(t *testing.T, ctx context.Context, source int) store.MaterialManifestRecord {
	t.Helper()
	master, override := []byte("shared tiny master"), []byte("tiny agent override")
	expected := f.expected()
	manifest := materialManifest{Version: materialManifestVersion, ClusterID: expected.ClusterID, SourceMemberID: f.databases[source].ID, SourceKey: f.keys[source], Classes: slices.Clone(manifestMaterialClasses), Files: []materialManifestFile{
		{Class: MaterialAgentOverride, Path: "dl/tiny-agent", SHA256: materialTestDigest(override), Bytes: int64(len(override))},
		{Class: MaterialMasterSecret, Path: "master.key", SHA256: materialTestDigest(master), Bytes: int64(len(master))},
	}}
	slices.SortFunc(manifest.Files, func(a, b materialManifestFile) int { return strings.Compare(string(a.Class), string(b.Class)) })
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseMaterialManifest(raw, expected, manifest.SourceMemberID, manifest.SourceKey); err != nil {
		t.Fatal(err)
	}
	for i := range f.receivers {
		f.put(t, ctx, i, raw)
	}
	pointer := store.MaterialManifestRecord{SourceMemberID: int64(manifest.SourceMemberID), ClusterID: expected.ClusterID, SourceKey: f.keys[source], Digest: materialTestDigest(raw), Bytes: int64(len(raw)), RecordedAt: time.Now().UTC()}
	retryClusterSetup(t, ctx, fmt.Sprintf("publish manifest pointer %d", source), func() error {
		existing, err := f.stores[0].MaterialManifestBySource(ctx, pointer.SourceMemberID)
		if err == nil && existing.Digest == pointer.Digest {
			return nil
		}
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		return f.stores[0].DB().WithContext(ctx).Create(&pointer).Error
	})
	return pointer
}

// readPublications runs every member's cleanup read of the publications:
// it ends the transits they supersede and takes the secrets they list. The
// holder routes serve publications from each request's own read, so a new
// pointer needs no cleanup to be served (ADR 0148 decision 1).
func (f *candidateGrantFixture) readPublications(t *testing.T) {
	t.Helper()
	clusterID := f.expected().ClusterID
	for i, receiver := range f.receivers {
		retryClusterSetup(t, t.Context(), fmt.Sprintf("read publications %d", i), func() error {
			_, err := receiver.Holders().CopiesKept(t.Context(), f.stores[i].MaterialRepo(), clusterID, receiver.Root())
			return err
		})
	}
}

func (f *candidateGrantFixture) put(t *testing.T, ctx context.Context, index int, body []byte) {
	t.Helper()
	receiver := f.receivers[index]
	digest := materialTestDigest(body)
	if _, err := receiver.Receive(ctx, digest, bytes.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	retryClusterSetup(t, ctx, fmt.Sprintf("record replica reference %d", index), func() error {
		return f.stores[index].RecordLocalMaterialReplicaReference(ctx, digest, receiver.MemberID(), filepath.Join(receiver.Root(), digest[:2], digest))
	})
}

func (f *candidateGrantFixture) prove(ctx context.Context) (bool, CandidateProofMetrics, error) {
	proof := f.proveRecorded(ctx)
	return proof.ready, proof.metrics, proof.err
}

// recordedProof is one candidate proof's outcome, with the step it stopped
// at and that step's error.
type recordedProof struct {
	ready   bool
	metrics CandidateProofMetrics
	stage   candidateProofFailureStage
	cause   error
	err     error
}

func (p recordedProof) String() string {
	return fmt.Sprintf("ready=%t grants=%d stage=%s cause=%v err=%v", p.ready, p.metrics.MembershipGrant.Calls, p.stage, p.cause, p.err)
}

func (f *candidateGrantFixture) proveRecorded(ctx context.Context) recordedProof {
	recorder := &candidateProofRecorder{}
	ready, err := checkJoinedStoreMaterialReadiness(context.WithValue(ctx, candidateProofMetricsKey{}, recorder), f.stores[0], f.bundles[0], f.databases[0].ID, Config{DataDir: filepath.Dir(f.receivers[0].Root())})
	stage, cause := recorder.Failure()
	return recordedProof{ready: ready, metrics: recorder.Snapshot(), stage: stage, cause: cause, err: err}
}
