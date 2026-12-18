//go:build linux && dqlite

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type fakeSparseJoinedSession struct {
	awaiting      atomic.Bool
	leaseCalls    atomic.Int32
	startCalls    atomic.Int32
	classifyCalls atomic.Int32
	closes        atomic.Int32
	startErr      error
	gotProof      store.SparseMembershipProof
	classify      func(context.Context, *bus.Bus) (*store.Store, bool, error)
}

func (s *fakeSparseJoinedSession) AwaitingMembershipProof() bool { return s.awaiting.Load() }

func (s *fakeSparseJoinedSession) WithSparseJoinedLease(ctx context.Context, use func(context.Context, string, uint64, string) error) error {
	s.leaseCalls.Add(1)
	return use(ctx, "/tmp/fake/gpuworks.db", 40, "127.0.0.1:9004")
}

func (s *fakeSparseJoinedSession) StartProvenSpareRaft(_ context.Context, proof store.SparseMembershipProof, _, _ []byte, _ string, _ []byte) error {
	s.startCalls.Add(1)
	s.gotProof = proof
	if s.startErr != nil {
		return s.startErr
	}
	s.awaiting.Store(false)
	return nil
}

func (s *fakeSparseJoinedSession) OpenClassifiedStore(ctx context.Context, b *bus.Bus) (*store.Store, bool, error) {
	s.classifyCalls.Add(1)
	if s.classify == nil {
		return nil, false, errors.New("unexpected classify call")
	}
	return s.classify(ctx, b)
}

func (s *fakeSparseJoinedSession) Close() error {
	s.closes.Add(1)
	return nil
}

func writeFakeSparseEnrollmentDir(t *testing.T, dataDir string) (clusterID, caPin, selfKey string) {
	t.Helper()
	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	now := time.Now().UTC()
	clusterID = strings.Repeat("a", 32)
	caPEM, caKeyPEM, err := identity.NewAuthority(clusterID, now)
	if err != nil {
		t.Fatal(err)
	}
	caPin, err = identity.CertificateFingerprint(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := identity.LoadAuthority(caPEM, caKeyPEM, clusterID, caPin, now)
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
	selfKey, err = identity.CSRKeyFingerprint(csr)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, err := authority.IssueMember(csr, selfKey, "127.0.0.1:19904", now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	master := "sparse-test-master-secret"
	if err := os.WriteFile(filepath.Join(dataDir, "master.key"), []byte(master), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(dataDir, enrollmentDirectory)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgRaw, err := json.Marshal(EnrollmentInfo{
		ClusterID:     clusterID,
		CAFingerprint: caPin,
		Protocol:      store.ClusterProtocolVersion,
		ListenAddress: "127.0.0.1:19904",
		PublicURL:     "https://127.0.0.1:19904",
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{
		"config.json":    cfgRaw,
		"ca.pem":         caPEM,
		"ca.key":         caKeyPEM,
		"server.pem":     certPEM,
		"server.key":     keyPEM,
		"master.binding": enrollmentMasterBinding(caKeyPEM, []byte(master)),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return clusterID, caPin, selfKey
}

func TestSparseJoinedClassificationRetriesTransientProofThenStartsAndClassifies(t *testing.T) {
	dataDir := t.TempDir()
	clusterID, caPin, selfKey := writeFakeSparseEnrollmentDir(t, dataDir)
	st, err := store.Open(filepath.Join(t.TempDir(), "classified.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	session := &fakeSparseJoinedSession{
		classify: func(context.Context, *bus.Bus) (*store.Store, bool, error) {
			return st, true, nil
		},
	}
	session.awaiting.Store(true)

	var attempts atomic.Int32
	prev := observeSparseQuorumFacts
	t.Cleanup(func() { observeSparseQuorumFacts = prev })
	observeSparseQuorumFacts = func(context.Context, Config, *enrollmentBundle) (enrollment.ClusterQuorumFacts, error) {
		n := attempts.Add(1)
		if n < 3 {
			return enrollment.ClusterQuorumFacts{}, errors.New("cluster has no leader yet")
		}
		return enrollment.ClusterQuorumFacts{
			ClusterID:          clusterID,
			CAFingerprint:      caPin,
			Protocol:           store.ClusterProtocolVersion,
			Term:               3,
			Index:              18,
			ConfigurationIndex: 9,
			LeaderID:           10,
			Members: []enrollment.ClusterMember{
				{ID: 10, Address: "127.0.0.1:9001", Role: "voter", KeyFingerprint: strings.Repeat("1", 64)},
				{ID: 20, Address: "127.0.0.1:9002", Role: "voter", KeyFingerprint: strings.Repeat("2", 64)},
				{ID: 30, Address: "127.0.0.1:9003", Role: "voter", KeyFingerprint: strings.Repeat("3", 64)},
				{ID: 40, Address: "127.0.0.1:9004", Role: "spare", KeyFingerprint: selfKey},
			},
		}, nil
	}

	a := joinedClassificationApp(t, session)
	a.cfg.DataDir = dataDir
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := a.classifyJoinedStore(ctx); err != nil {
		t.Fatalf("classifyJoinedStore: %v", err)
	}
	if attempts.Load() != 3 || session.leaseCalls.Load() != 3 || session.startCalls.Load() != 1 || session.classifyCalls.Load() != 1 {
		t.Fatalf("attempts=%d lease=%d start=%d classify=%d", attempts.Load(), session.leaseCalls.Load(), session.startCalls.Load(), session.classifyCalls.Load())
	}
	if session.AwaitingMembershipProof() || a.store != st || session.gotProof.LeaderID != 10 || len(session.gotProof.Members) != 4 {
		t.Fatalf("unexpected state: awaiting=%v store=%v proof=%+v", session.AwaitingMembershipProof(), a.store == st, session.gotProof)
	}
}

func TestSparseJoinedClassificationRefusesNonSpareOrRemovedWithoutRetry(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"wiped voter", fmt.Errorf("%w: member 40 is voter", store.ErrSparseNonSpareDirectory)},
		{"removed member", store.ErrClusterAdmissionRejected},
		{"identity conflict", store.ErrClusterIdentityConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			clusterID, caPin, selfKey := writeFakeSparseEnrollmentDir(t, dataDir)
			session := &fakeSparseJoinedSession{startErr: tc.err}
			session.awaiting.Store(true)

			prev := observeSparseQuorumFacts
			t.Cleanup(func() { observeSparseQuorumFacts = prev })
			observeSparseQuorumFacts = func(context.Context, Config, *enrollmentBundle) (enrollment.ClusterQuorumFacts, error) {
				return enrollment.ClusterQuorumFacts{
					ClusterID:          clusterID,
					CAFingerprint:      caPin,
					Protocol:           store.ClusterProtocolVersion,
					Term:               3,
					Index:              18,
					ConfigurationIndex: 9,
					LeaderID:           10,
					Members: []enrollment.ClusterMember{
						{ID: 10, Address: "127.0.0.1:9001", Role: "voter", KeyFingerprint: strings.Repeat("1", 64)},
						{ID: 40, Address: "127.0.0.1:9004", Role: "voter", KeyFingerprint: selfKey},
					},
				}, nil
			}

			a := joinedClassificationApp(t, session)
			a.cfg.DataDir = dataDir
			err := a.classifyJoinedStore(t.Context())
			if !errors.Is(err, tc.err) {
				t.Fatalf("got err=%v, want %v", err, tc.err)
			}
			if session.leaseCalls.Load() != 1 || session.startCalls.Load() != 1 || session.classifyCalls.Load() != 0 {
				t.Fatalf("lease=%d start=%d classify=%d; want 1, 1, 0", session.leaseCalls.Load(), session.startCalls.Load(), session.classifyCalls.Load())
			}
			if !session.AwaitingMembershipProof() || a.store != nil {
				t.Fatal("refused sparse candidate started or opened store")
			}
		})
	}
}

func TestSparsePersistedPeerContactsFiltersSelfAndUnallowedKeys(t *testing.T) {
	dataDir := t.TempDir()
	clusterID := strings.Repeat("a", 32)
	pin := strings.Repeat("b", 64)
	k1, k2, k3 := strings.Repeat("1", 64), strings.Repeat("2", 64), strings.Repeat("3", 64)
	saved, err := enrollment.NormalizePeerOrigins(enrollment.PeerOriginsFile{
		ClusterID:     clusterID,
		CAFingerprint: pin,
		Peers: []enrollment.PeerOrigin{
			{KeyFingerprint: k1, EnrollmentOrigin: "https://127.0.0.1:9001"},
			{KeyFingerprint: k2, EnrollmentOrigin: "https://127.0.0.1:9002"},
			{KeyFingerprint: k3, EnrollmentOrigin: "https://127.0.0.1:9003"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := enrollment.SavePeerOrigins(clusterPeerOriginsPath(dataDir), saved); err != nil {
		t.Fatal(err)
	}
	allowed := []string{k1, k2}
	slices.Sort(allowed)
	got := sparsePersistedPeerContacts(dataDir, clusterID, pin, "https://127.0.0.1:9002", allowed)
	if len(got) != 1 || got["https://127.0.0.1:9001"] != k1 {
		t.Fatalf("sparsePersistedPeerContacts = %+v", got)
	}
}

func TestSparseJoinedClassificationRespectsCancellationDuringProofWait(t *testing.T) {
	dataDir := t.TempDir()
	writeFakeSparseEnrollmentDir(t, dataDir)
	session := &fakeSparseJoinedSession{}
	session.awaiting.Store(true)

	entered := make(chan struct{})
	var closedOnce atomic.Bool
	prev := observeSparseQuorumFacts
	t.Cleanup(func() { observeSparseQuorumFacts = prev })
	observeSparseQuorumFacts = func(ctx context.Context, _ Config, _ *enrollmentBundle) (enrollment.ClusterQuorumFacts, error) {
		if closedOnce.CompareAndSwap(false, true) {
			close(entered)
		}
		return enrollment.ClusterQuorumFacts{}, errors.New("voters offline")
	}

	a := joinedClassificationApp(t, session)
	a.cfg.DataDir = dataDir
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.classifyJoinedStore(ctx) }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("classifyJoinedStore exited before proof attempt: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for proof attempt")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected cancellation error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("classifyJoinedStore did not return after cancellation")
	}
	if session.startCalls.Load() != 0 || session.classifyCalls.Load() != 0 {
		t.Fatalf("start=%d classify=%d, want 0, 0", session.startCalls.Load(), session.classifyCalls.Load())
	}
}
