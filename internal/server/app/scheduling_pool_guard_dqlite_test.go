//go:build linux && dqlite

package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/testport"
)

// On the real database a scheduling-pool transaction that reads before it
// owns the writer loses to a heartbeat committing on the other pool, for
// good. The first half shows that hazard on the raw scheduling pool; the
// second runs scheduling writes through the member's Store, whose pool takes
// the writer before it reads the member's admission, under the same
// heartbeats, and none may fail.
func TestNativeSchedulingWriteSurvivesHeartbeatsOnTheOtherPool(t *testing.T) {
	db, leader := newSingleVoterMemberFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	node := store.Node{UUID: "scheduling-guard-node", Name: "n"}
	if err := leader.DB().Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	var stop atomic.Bool
	var beats atomic.Int64
	var heart sync.WaitGroup
	heart.Go(func() {
		for n := 0; !stop.Load(); n++ {
			if err := leader.TouchNodesAt(map[string]time.Time{node.UUID: time.Unix(int64(1_700_000_000+n), 0).UTC()}); err == nil {
				beats.Add(1)
			}
		}
	})
	defer func() { stop.Store(true); heart.Wait() }()

	// The hazard: read, then write, on the raw local pool.
	raw := db.Scheduling
	lost := 0
	var first error
	for range 150 {
		tx, err := raw.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM cluster_admissions").Scan(&n); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
		_, err = tx.ExecContext(ctx, "UPDATE cluster_identities SET id = id WHERE 0")
		if err != nil {
			lost++
			if first == nil {
				first = err
			}
		}
		_ = tx.Rollback()
	}
	t.Logf("read-then-write on the raw scheduling pool: %d of 150 failed under %d heartbeats; first error: %v", lost, beats.Load(), first)
	if lost == 0 {
		if os.Getenv("GPUWORKS_TEST_STRICT") == "1" {
			t.Fatal("the hazard did not show on this run, so the guarded half proves nothing")
		}
		t.Skip("the hazard did not show on this run; the guarded half proves nothing without it")
	}

	before := beats.Load()
	for i := range 150 {
		if _, err := leader.AdvanceSchedulingGeneration(ctx); err != nil {
			t.Fatalf("scheduling write %d through the member's Store: %v", i, err)
		}
	}
	if beats.Load() == before {
		t.Fatal("no heartbeat committed while the scheduling writes ran")
	}
	t.Logf("150 scheduling writes through the member's Store, %d heartbeats meanwhile, none failed", beats.Load()-before)
}

// newSingleVoterMemberFixture starts one real authorized voter and opens its
// joined member Store (binding writerGuard to the member's admission key).
// Keeping a single voter prevents a loaded test host from triggering a Raft
// election that moves leadership to another member while this test exercises
// the local-only scheduling pool.
func newSingleVoterMemberFixture(t *testing.T) (*cluster.Database, *store.Store) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), candidateGrantFixtureSetupTimeout)
	defer cancel()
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
	policyPath := filepath.Join(dataDir, "transport.json")
	policy := identity.TransportPolicy{
		ClusterID:     clusterID,
		CAFingerprint: pin,
		Revision:      1,
		AllowedKeys:   []string{fingerprint},
	}
	if err := identity.PublishTransportPolicy(policyPath, 0, policy); err != nil {
		t.Fatal(err)
	}
	cfg := cluster.DatabaseConfig{Dir: filepath.Join(dataDir, "database"), Address: address, Name: "gpuworks.db"}
	db, err := cluster.OpenAuthorizedDatabase(ctx, cfg, policyPath, trust, certificate, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	initStore, err := store.OpenReplicated(ctx, db.SQL, db.Scheduling, bus.New(), store.ReplicatedBackend())
	if err != nil {
		t.Fatal(err)
	}
	if err := initStore.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	expected := store.ClusterIdentity{ClusterID: clusterID, CAFingerprint: pin, Protocol: store.ClusterProtocolVersion}
	if _, err := initStore.InitializeClusterIdentity(ctx, expected); err != nil {
		t.Fatal(err)
	}
	if _, err := initStore.InitializeClusterSeedAdmission(ctx, clusterID, fingerprint, address); err != nil {
		t.Fatal(err)
	}
	member, err := store.OpenJoinedMemberStore(ctx, db, bus.New())
	if err != nil {
		t.Fatal(err)
	}
	return db, member
}
