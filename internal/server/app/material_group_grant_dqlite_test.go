//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// groupGrantPeer is member 0 sending material to member 1 over production
// mTLS, on three real voters. The receiver's requests are counted, and its
// pushes apart: each push is a fresh grant of the sender's admission on the
// receiver, while its reads take none (ADR 0148 decision 1), so the sender's
// own grants are the sequence's advance less the pushes.
type groupGrantPeer struct {
	f        *candidateGrantFixture
	expected store.ClusterIdentity
	target   store.ClusterTransportMember
	client   *http.Client
	requests atomic.Int64
	pushes   atomic.Int64
	// afterRead runs once the receiver has produced a batch read's complete
	// response and before that response is sent.
	afterRead atomic.Pointer[func()]
}

func newGroupGrantPeer(t *testing.T, ctx context.Context) *groupGrantPeer {
	t.Helper()
	p := &groupGrantPeer{}
	p.f = newReplicationInvalidationFixture(t, ctx, func(index int, w http.ResponseWriter, r *http.Request) bool {
		if index != 1 {
			return false
		}
		p.requests.Add(1)
		// A push; a batch read posts to a path below the same prefix.
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, materialReplicaPath+"/") && r.URL.Path != materialBatchPath {
			p.pushes.Add(1)
		}
		hook := p.afterRead.Load()
		if hook == nil || r.URL.Path != materialBatchPath {
			return false
		}
		recorded := httptest.NewRecorder()
		enrollmentMaterialHandlerWithReceiver(p.f.bundles[1], p.f.stores[1], http.NotFoundHandler(), nil, p.f.receivers[1]).ServeHTTP(recorded, r)
		(*hook)()
		for key, values := range recorded.Header() {
			w.Header()[key] = values
		}
		w.WriteHeader(recorded.Code)
		_, _ = w.Write(recorded.Body.Bytes())
		return true
	})
	p.expected = store.ClusterIdentity{ClusterID: p.f.bundles[0].info.ClusterID, CAFingerprint: p.f.bundles[0].info.CAFingerprint, Protocol: store.ClusterProtocolVersion}
	_, grant, err := p.f.stores[0].GrantClusterMembership(ctx, p.expected, p.f.keys[0])
	if err != nil {
		t.Fatal(err)
	}
	members := grant.Authorized()
	for _, member := range members {
		if member.ID == p.f.databases[1].ID {
			p.target = member
		}
	}
	if p.target.ID == 0 {
		t.Fatal("receiver missing from the native membership")
	}
	p.client, err = memberMaterialClient(p.f.bundles[0], p.f.bundles[1].info.PublicURL, p.f.keys[1])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.client.CloseIdleConnections)
	return p
}

func (p *groupGrantPeer) files(t *testing.T, label string, n int) ([]MaterialFile, map[string]string) {
	t.Helper()
	dir := t.TempDir()
	files := make([]MaterialFile, 0, n)
	local := make(map[string]string, n)
	for i := range n {
		body := []byte(fmt.Sprintf("%s group grant material %d", label, i))
		digest := materialTestDigest(body)
		path := filepath.Join(dir, digest)
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
		files = append(files, MaterialFile{Class: MaterialAgentOverride, Path: path, SHA256: digest, Bytes: int64(len(body))})
		local[digest] = path
	}
	return files, local
}

func (p *groupGrantPeer) sequence(t *testing.T, ctx context.Context) int64 {
	t.Helper()
	var row store.ClusterAdmission
	if err := p.f.stores[0].DB().WithContext(ctx).Where("key_fingerprint = ?", p.f.keys[0]).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row.MaterialGrantSequence
}

func (p *groupGrantPeer) receipts(t *testing.T, ctx context.Context) int64 {
	t.Helper()
	var n int64
	if err := p.f.stores[0].DB().WithContext(ctx).Model(&store.MaterialRemoteReceipt{}).Where("member_id = ?", int64(p.target.ID)).Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

// replicate sends files to the receiver after the sender's manifest that
// lists them, as a pass does, and returns the sender's own grants: the
// advance of its grant sequence less the receiver's per-push grants.
func (p *groupGrantPeer) replicate(t *testing.T, ctx context.Context, files []MaterialFile, local map[string]string) (int64, error) {
	t.Helper()
	sequence, pushes := p.sequence(t, ctx), p.pushes.Load()
	items := make([]materialBatchItem, 0, len(files))
	for _, file := range files {
		items = append(items, materialBatchItem{Digest: file.SHA256, Bytes: file.Bytes})
	}
	pushMaterialManifestForTest(t, p.client, p.f.bundles[1].info.PublicURL, p.expected.ClusterID, p.f.databases[0].ID, p.f.keys[0], items, p.target.ID)
	_, err := replicateMaterialInventoryToPeer(ctx, p.f.stores[0], p.client, p.target, p.expected, p.f.keys[0], files, local, nil)
	return p.sequence(t, ctx) - sequence - (p.pushes.Load() - pushes), err
}

// One sender grant per group, in persisted values (ADR 0115): cold and warm
// groups, a warm group with half its receipts, and a representative inventory
// of 344 files, where one grant per file made 344 grants a round and a group
// grant makes 11.
func TestNativeMaterialReceiptsShareOneGrantPerGroup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	p := newGroupGrantPeer(t, ctx)
	db := p.f.stores[0].DB().WithContext(ctx)

	// The sender's own grants are the sequence's advance less the receiver's
	// pushes, each of which grants the sender's admission once; its reads
	// grant nothing (ADR 0148 decision 1). The cold case states that
	// premise: the manifest and 33 uploads, one batch readback of 32 and one
	// single-file readback.
	files, local := p.files(t, "cold", 33)
	requests, pushes := p.requests.Load(), p.pushes.Load()
	if grants, err := p.replicate(t, ctx, files, local); err != nil || grants != 2 || p.receipts(t, ctx) != 33 {
		t.Fatalf("cold 33 files: sender grants=%d receipts=%d err=%v, want 2 groups and 33 receipts", grants, p.receipts(t, ctx), err)
	}
	if delta, pushed := p.requests.Load()-requests, p.pushes.Load()-pushes; delta != 36 || pushed != 34 {
		t.Fatalf("cold 33 files: receiver requests=%d pushes=%d, want the manifest + 33 uploads + 2 readbacks, 34 of them pushes", delta, pushed)
	}

	warm := files[:32]
	if err := db.Exec("CREATE TRIGGER group_grant_no_insert BEFORE INSERT ON material_remote_receipts BEGIN SELECT RAISE(ABORT, 'a warm group writes no receipt'); END").Error; err != nil {
		t.Fatal(err)
	}
	grants, err := p.replicate(t, ctx, warm, local)
	if err := db.Exec("DROP TRIGGER group_grant_no_insert").Error; err != nil {
		t.Fatal(err)
	}
	if err != nil || grants != 1 || p.receipts(t, ctx) != 33 {
		t.Fatalf("warm 32 files: sender grants=%d receipts=%d err=%v, want 1 group and no new receipt", grants, p.receipts(t, ctx), err)
	}

	half := make([]string, 0, 16)
	for _, file := range warm[:16] {
		half = append(half, file.SHA256)
		if replicas, err := p.f.stores[0].CountMaterialReplicas(ctx, file.SHA256, int64(p.target.ID)); err != nil || replicas == 0 {
			t.Fatalf("receiver recorded no replica row for its upload: %d %v", replicas, err)
		}
	}
	if err := db.Where("member_id = ? AND digest IN ?", int64(p.target.ID), half).Delete(&store.MaterialRemoteReceipt{}).Error; err != nil {
		t.Fatal(err)
	}
	if grants, err := p.replicate(t, ctx, warm, local); err != nil || grants != 1 || p.receipts(t, ctx) != 33 {
		t.Fatalf("warm 32 files, 16 receipts missing: sender grants=%d receipts=%d err=%v, want 1 group restoring 16", grants, p.receipts(t, ctx), err)
	}

	inventory, inventoryLocal := p.files(t, "inventory", 344)
	cold, err := p.replicate(t, ctx, inventory, inventoryLocal)
	if err != nil {
		t.Fatal(err)
	}
	warmGrants, err := p.replicate(t, ctx, inventory, inventoryLocal)
	if err != nil {
		t.Fatal(err)
	}
	groups := int64((len(inventory) + materialBatchLegacyCount - 1) / materialBatchLegacyCount)
	t.Logf("344-file inventory: sender grants cold=%d warm=%d (one per file was %d each)", cold, warmGrants, len(inventory))
	if cold != groups || warmGrants != groups {
		t.Fatalf("344-file inventory: sender grants cold=%d warm=%d, want %d groups each", cold, warmGrants, groups)
	}
}

// The peer is revoked after its bytes were read back and before the group's
// grant: the group commits nothing, and the transfer fails as a changed peer.
func TestNativeMaterialGroupGrantPeerRevokedAfterReadback(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	p := newGroupGrantPeer(t, ctx)
	var revoked atomic.Bool
	hook := func() {
		if revoked.CompareAndSwap(false, true) {
			if _, err := p.f.stores[2].RevokeClusterAdmission(ctx, p.expected.ClusterID, p.f.keys[1]); err != nil {
				t.Error(err)
			}
		}
	}
	p.afterRead.Store(&hook)
	files, local := p.files(t, "revoked-peer", 4)
	grants, err := p.replicate(t, ctx, files, local)
	if err == nil || !strings.Contains(err.Error(), "changed during transfer") || !revoked.Load() {
		t.Fatalf("group granted for a revoked peer: revoked=%v err=%v", revoked.Load(), err)
	}
	if grants != 0 || p.receipts(t, ctx) != 0 {
		t.Fatalf("refused group committed: sender grants=%d receipts=%d", grants, p.receipts(t, ctx))
	}
}

// The sender is revoked after the receiver answered its batch read. Its group
// grant meets the writer guard, as every write of a revoked member does: the
// guard's refusal is returned, its refused callback runs, and the group
// commits nothing. That the refusal is one attempt and not redone is proven
// without timing in the store's "sender revoked" case, which counts the
// attempt's observations.
func TestNativeMaterialGroupGrantRevokedSenderMeetsTheWriterGuard(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	p := newGroupGrantPeer(t, ctx)
	var refused atomic.Int32
	called := make(chan struct{}, 1)
	p.f.stores[0].OnWriterRefused(func() {
		refused.Add(1)
		select {
		case called <- struct{}{}:
		default:
		}
	})
	var revoked atomic.Bool
	hook := func() {
		if revoked.CompareAndSwap(false, true) {
			if _, err := p.f.stores[2].RevokeClusterAdmission(ctx, p.expected.ClusterID, p.f.keys[0]); err != nil {
				t.Error(err)
			}
		}
	}
	p.afterRead.Store(&hook)
	files, local := p.files(t, "revoked-sender", 4)
	grants, err := p.replicate(t, ctx, files, local)
	if !errors.Is(err, store.ErrBusinessWritesClosed) || !errors.Is(err, store.ErrClusterAdmissionRejected) || !revoked.Load() {
		t.Fatalf("revoked sender's group grant: revoked=%v err=%v, want the writer guard's refusal", revoked.Load(), err)
	}
	if grants != 0 || p.receipts(t, ctx) != 0 {
		t.Fatalf("refused group committed: sender grants=%d receipts=%d", grants, p.receipts(t, ctx))
	}
	// The guard starts the callback on its own goroutine before the write
	// returns; wait for it on the test's context.
	select {
	case <-called:
	case <-ctx.Done():
		t.Fatal("the writer guard's refused callback never ran")
	}
	if got := refused.Load(); got != 1 {
		t.Fatalf("refused callback ran %d times, want once", got)
	}
}

// While one source has published its manifest and the others have not, the
// progress read answers through the real remote read-only snapshot with the
// published sources and every receipt; the bootstrap reader refuses the same
// cluster. A requester that is not admitted is refused by both.
func TestNativeRemoteMaterialProgressWithOnePublishedSource(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	expected := store.ClusterIdentity{ClusterID: f.bundles[1].info.ClusterID, CAFingerprint: f.bundles[1].info.CAFingerprint, Protocol: store.ClusterProtocolVersion}
	bundle := f.bundles[0]
	if err := replicateRequiredMaterials(ctx, bundle.dataDir, f.stores[0], bundle, "", true, enrollmentNativeLog()); err != nil {
		t.Fatalf("source 0 replication and publication: %v", err)
	}
	// As the bootstrap reader does, the leader is observed once the cluster
	// has served real writes.
	leader, leaderKey, pinned := bootstrapNativeLeaderDial(t, ctx, f, 1)
	progress := func(requesterKey string) (int, int64, error) {
		return store.ReadRemoteMaterialProgress(ctx, expected, leader, leaderKey, requesterKey, "gpuworks.db", pinned)
	}
	var recorded int64
	if err := f.stores[0].DB().WithContext(ctx).Model(&store.MaterialRemoteReceipt{}).Count(&recorded).Error; err != nil {
		t.Fatal(err)
	}
	sources, receipts, err := progress(f.keys[1])
	if err != nil || sources != 1 || receipts != recorded || receipts == 0 {
		t.Fatalf("progress with one published source: sources=%d receipts=%d (recorded %d) err=%v", sources, receipts, recorded, err)
	}
	if _, _, _, err := store.ReadRemoteClusterMaterials(ctx, expected, leader, leaderKey, f.keys[1], "gpuworks.db", pinned); err == nil {
		t.Fatal("the bootstrap reader accepted one published source of three")
	}
	stranger := strings.Repeat("7", 64)
	if _, _, err := progress(stranger); !errors.Is(err, store.ErrClusterAdmissionRejected) {
		t.Fatalf("progress for a requester that is not admitted: %v", err)
	}
	if _, _, _, err := store.ReadRemoteClusterMaterials(ctx, expected, leader, leaderKey, stranger, "gpuworks.db", pinned); !errors.Is(err, store.ErrClusterAdmissionRejected) {
		t.Fatalf("bootstrap read for a requester that is not admitted: %v", err)
	}
}
