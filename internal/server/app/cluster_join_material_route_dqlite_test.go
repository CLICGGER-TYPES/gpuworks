//go:build linux && dqlite

package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-455: a member that receives a file over the material route links its
// bytes at the final path and syncs the directory before it writes the
// file's index row. The join's proof runs its fetch step first, and that
// step indexes a linked file it finds without a row itself; so the received
// manifest check meets the bytes without their row only when the fetch ran
// before the link or failed, and the check's error then carries the fetch's
// outcome. The check here models such a proof: its fetch asked before the
// file was linked and the sender answered that it does not hold the file.
// The file is still on its way, and the join checks again instead of
// stopping at received_manifest (ADR 0095 decision 17). The real route is
// held inside that directory sync while the join checks.
//
//	go test -tags dqlite,linux -count=1 -run TestAJoinWaitsForAFileTheMaterialRouteHasNotIndexedYet ./internal/server/app
func TestAJoinWaitsForAFileTheMaterialRouteHasNotIndexedYet(t *testing.T) {
	saved := joinMaterialRetry
	joinMaterialRetry = time.Millisecond
	t.Cleanup(func() { joinMaterialRetry = saved })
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
	authority, err := identity.LoadAuthority(ca, caKey, clusterID, pin, now)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := identity.NewTrust(ca, clusterID, pin, now)
	if err != nil {
		t.Fatal(err)
	}
	issue := func(address string) (tls.Certificate, string) {
		t.Helper()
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
		cert, err := authority.IssueMember(csr, fingerprint, address, now, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		pair, err := tls.X509KeyPair(append(cert, ca...), key)
		if err != nil {
			t.Fatal(err)
		}
		return pair, fingerprint
	}
	joinerPair, joinerKey := issue("127.0.0.1:9910")
	senderPair, senderKey := issue("127.0.0.1:9911")
	joinerTLS, err := enrollmentClientTLS(&tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{joinerPair}}, ca)
	if err != nil {
		t.Fatal(err)
	}
	expected := store.ClusterIdentity{ClusterID: clusterID, CAFingerprint: pin, Protocol: store.ClusterProtocolVersion}
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "materials.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.InitializeClusterIdentity(t.Context(), expected); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InitializeClusterSeedAdmission(t.Context(), clusterID, joinerKey, "127.0.0.1:9910"); err != nil {
		t.Fatal(err)
	}
	admin := store.User{TenantID: store.DefaultTenantID, Username: "admin", Role: "admin"}
	if err := st.DB().Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	_, token, err := st.IssueClusterInvitation(t.Context(), clusterID, admin.ID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClaimClusterInvitation(t.Context(), clusterID, token, senderKey, "127.0.0.1:9911"); err != nil {
		t.Fatal(err)
	}

	// The sender's manifest lists the shared master key, which the joiner
	// checks at its own consumer path, and one agent override, the file
	// whose row the joiner has not written yet.
	senderDir := t.TempDir()
	master := []byte("private master material")
	override := []byte("private agent override")
	masterPath, overridePath := filepath.Join(senderDir, "master.key"), filepath.Join(senderDir, "dl", "override-agent")
	if err := os.MkdirAll(filepath.Dir(overridePath), 0700); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string][]byte{masterPath: master, overridePath: override, filepath.Join(dataDir, "master.key"): master} {
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	overrideDigest := materialTestDigest(override)
	raw, err := buildMaterialManifest(senderDir, MaterialInventory{Classes: slices.Clone(manifestMaterialClasses), Files: []MaterialFile{
		{Class: MaterialAgentOverride, Path: overridePath, SHA256: overrideDigest, Bytes: int64(len(override))},
		{Class: MaterialMasterSecret, Path: masterPath, SHA256: materialTestDigest(master), Bytes: int64(len(master))},
	}}, map[string]string{overrideDigest: overridePath}, expected, 11, senderKey)
	if err != nil {
		t.Fatal(err)
	}
	manifestDigest := materialTestDigest(raw)
	manifestPath := filepath.Join(senderDir, "manifest")
	if err := os.WriteFile(manifestPath, raw, 0600); err != nil {
		t.Fatal(err)
	}

	replicaRoot := filepath.Join(dataDir, "material-replicas")
	if err := os.Mkdir(replicaRoot, 0700); err != nil {
		t.Fatal(err)
	}
	receiver, err := newMaterialReceiver(replicaRoot, 7)
	if err != nil {
		t.Fatal(err)
	}
	// The route holds in the directory sync that follows the override's
	// final link, until the join has checked. That sync runs inside receive
	// with receiver.mu held, which is what keeps the route between the link
	// and the row write; it also blocks every other receive into this
	// receiver. That is only valid because the check below calls the
	// verifier directly and skips the proof's fetch step, which would receive
	// into this receiver and would index the linked file itself.
	final := filepath.Join(replicaRoot, overrideDigest[:2], overrideDigest)
	linked, release := make(chan struct{}), make(chan struct{})
	var held, released sync.Once
	syncDir := receiver.SyncDir()
	receiver.SetSyncDir(func(dir string) error {
		if dir == filepath.Dir(final) {
			if _, err := os.Lstat(final); err == nil {
				held.Do(func() {
					close(linked)
					<-release
				})
			}
		}
		return syncDir(dir)
	})
	letGo := func() { released.Do(func() { close(release) }) }
	openMaterialHoldersForTest(receiver, materialWanted{}, store.ClusterTransportMember{ID: 11, KeyFingerprint: senderKey})
	bundle := &enrollmentBundle{info: EnrollmentInfo{ClusterID: clusterID, CAFingerprint: pin, Protocol: store.ClusterProtocolVersion}, tls: joinerTLS, trust: trust}
	server := httptest.NewUnstartedServer(enrollmentMaterialHandlerWithReceiver(bundle, st, http.NotFoundHandler(), nil, receiver))
	server.TLS = joinerTLS
	server.StartTLS()
	t.Cleanup(server.Close)
	// Runs before server.Close, which waits for the held request.
	t.Cleanup(letGo)
	senderBundle := *bundle
	senderBundle.tls = &tls.Config{Certificates: []tls.Certificate{senderPair}}
	client, err := memberMaterialClient(&senderBundle, server.URL, joinerKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)

	// The sender pushes its manifest before the file it lists.
	if _, err := sendMaterialReplica(t.Context(), client, server.URL, manifestPath, manifestDigest, 7); err != nil {
		t.Fatalf("push the manifest: %v", err)
	}
	type pushed struct {
		receipt materialReceipt
		err     error
	}
	push := make(chan pushed, 1)
	go func() {
		receipt, err := sendMaterialReplica(t.Context(), client, server.URL, overridePath, overrideDigest, 7)
		push <- pushed{receipt, err}
	}()
	select {
	case <-linked:
	case result := <-push:
		t.Fatalf("the override push ended before its bytes were linked: %+v %v", result.receipt, result.err)
	case <-time.After(time.Minute):
		t.Fatal("the override's bytes were not linked within a minute")
	}

	pointer := store.MaterialManifestRecord{SourceMemberID: 11, ClusterID: clusterID, SourceKey: senderKey, Digest: manifestDigest, Bytes: int64(len(raw))}
	// The proof's fetch asked before the link, and the sender answered that
	// it does not hold the file: the outcome its fetch step reports, wrapped
	// as that step wraps it.
	fetchErr := fmt.Errorf("%s material %s: %w", MaterialAgentOverride, overrideDigest,
		materialFetchOutcome([]materialHolderAnswer{answerNotHeld}, []string{"11: " + materialReplicaAbsentBody}))
	calls := 0
	check := func(ctx context.Context) (bool, error) {
		calls++
		if calls == 2 {
			// The route goes on: it writes the row and answers.
			letGo()
			if result := <-push; result.err != nil || result.receipt.MemberID != 7 || result.receipt.Digest != overrideDigest {
				t.Errorf("the override push: %+v %v, want received by member 7", result.receipt, result.err)
			}
		}
		_, err := verifyCandidateReceivedMaterialManifestBytes(ctx, st, receiver, expected, pointer, fetchErr)
		if calls == 1 {
			// The window the join met: the bytes at their final path, no
			// row naming them.
			rows, rowsErr := st.MaterialReplicasByDigests(ctx, 7, []string{overrideDigest})
			if _, statErr := os.Lstat(final); statErr != nil || rowsErr != nil || len(rows) != 0 {
				t.Errorf("first check: file %v, rows %d %v, want the bytes linked and no row", statErr, len(rows), rowsErr)
			}
			// The check's error carries the fetch's outcome and still reads
			// as the index row pending.
			if !errors.Is(err, errMaterialIndexPending) || !errors.Is(err, errMaterialNotHeld) {
				t.Errorf("first check: %v, want the index row still pending, with the fetch's not-held answer", err)
			}
		}
		return err == nil, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if got, err := awaitJoinedMaterialsWith(ctx, check); !got || err != nil || calls != 2 {
		t.Fatalf("ready=%v err=%v after %d checks, want ready after 2", got, err, calls)
	}
}
