//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// copySweepFixture is the holder gate fixture's member with copies of every
// kind in its canonical copies, each indexed as its own.
type copySweepFixture struct {
	*holderGateFixture
	data string
}

func newCopySweepFixture(t *testing.T) *copySweepFixture {
	t.Helper()
	gate := newHolderGateFixture(t)
	return &copySweepFixture{holderGateFixture: gate, data: filepath.Dir(gate.receiver.Root())}
}

// put writes body as a canonical copy of this member and indexes it, as an
// earlier version or a push did, and answers its digest.
func (f *copySweepFixture) put(t *testing.T, body string) string {
	t.Helper()
	digest := materialTestDigest([]byte(body))
	if _, err := f.receiver.Receive(t.Context(), digest, bytes.NewReader([]byte(body))); err != nil {
		t.Fatal(err)
	}
	if err := f.st.RecordLocalMaterialReplicaReference(t.Context(), digest, 1, f.copyPath(digest)); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(f.copyPath(digest), old, old); err != nil {
		t.Fatal(err)
	}
	return digest
}

func (f *copySweepFixture) copyPath(digest string) string {
	return filepath.Join(f.receiver.Root(), digest[:2], digest)
}

func (f *copySweepFixture) has(digest string) (copied, indexed bool) {
	_, err := os.Lstat(f.copyPath(digest))
	var rows int64
	_ = f.st.DB().Model(&store.MaterialReplica{}).Where("digest = ? AND member_id = 1", digest).Count(&rows).Error
	return err == nil, rows == 1
}

// GWKS-1107. The cleanup keeps exactly the wanted keys, the published
// manifests and their non-secret trust-root entries and a transit, and
// removes the rest with this member's index rows of them: at the next
// cleanup the master key and identity copies an earlier version left, an
// agent override no current manifest lists and this member's own copy no
// publication lists yet; after their grace a copy whose key a derivation
// wanted and a copy held for a majority write. A stage and a name that is
// not a digest stay, and while the index rows cannot be forgotten no copy
// is removed (ADR 0148 decisions 1 and 4).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialCleanupRemovesCopiesNothingKeeps ./internal/server/app
func TestMaterialCleanupRemovesCopiesNothingKeeps(t *testing.T) {
	f := newCopySweepFixture(t)
	ctx := t.Context()
	h := f.receiver.Holders()
	// The cleanups below run a minute apart, within one sync interval.
	h.SetInterval(10 * time.Minute)

	// What an earlier version left: the seed's master key and identity, a
	// peer's private key, an agent override no manifest lists any more.
	secrets := []string{f.put(t, "holder gate master.key"), f.put(t, "holder gate "+enrollmentDirectory+"/server.pem"), f.put(t, "a peer's server.key")}
	staleOverride := f.put(t, "an agent override of an earlier manifest")
	// What this member keeps.
	wantedKey := f.put(t, "a wanted image")
	if err := f.st.DB().Create(&store.Image{ImageRef: "sweep:wanted", OfflineBlobPath: "images/" + wantedKey + ".tar", OfflineBlobSHA256: wantedKey, OfflineBlobBytes: int64(len("a wanted image"))}).Error; err != nil {
		t.Fatal(err)
	}
	wanted := materialWanted{Items: []materialsync.Item{{Class: MaterialOfflineImage, Key: wantedKey, Path: "images/" + wantedKey + ".tar"}}}
	held := f.put(t, "a batch file whose write never committed")
	h.RecordHeld(held, time.Now())
	transitManifest, transitEntry := f.put(t, "a manifest in transit"), f.put(t, "its agent override")
	h.RecordTransit(strings.Repeat("9", 64), transitManifest, materialManifest{Files: []materialManifestFile{{Class: MaterialAgentOverride, SHA256: transitEntry}}}, time.Now())
	own := f.put(t, "this member's own new agent override")
	// A copy a derivation wanted that no row names any longer.
	formerly := f.put(t, "an image whose row was deleted")
	racing := f.put(t, "an image whose row was deleted, pushed again for a write")
	var c materialCompletion
	// put dates every copy an hour back, so each is past this grace at
	// every cleanup below whatever the clock does: which cleanup removes a
	// formerly wanted copy is decided by its derivations alone.
	c.SetInterval(30 * time.Second)
	c.Remember(materialWanted{Items: []materialsync.Item{
		{Class: MaterialOfflineImage, Key: formerly, Path: "images/" + formerly + ".tar"},
		{Class: MaterialOfflineImage, Key: racing, Path: "images/" + racing + ".tar"},
	}})
	stage := filepath.Join(f.receiver.Root(), "ab", ".receiving-123")
	other := filepath.Join(f.receiver.Root(), "zz", "not-a-digest")
	for _, path := range []string{stage, other} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	copies := materials.NewCopySweep(h, f.bundle.info.ClusterID, 1)
	kept := []string{f.manifest, f.override, wantedKey, transitManifest, transitEntry}
	removedAtOnce := append(append([]string{}, secrets...), staleOverride, own)

	// While the index rows cannot be forgotten, nothing is removed; the
	// cleanup still notes the formerly wanted copy.
	if err := f.st.DB().Exec("UPDATE maintenance_phase SET phase='freezing',revision=revision+1").Error; err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	if removed, err := c.SweepMaterials(ctx, f.st.MaterialRepo(), f.data, wanted, t0, copies); err == nil || len(removed) != 0 {
		t.Fatalf("a cleanup that could not forget the index rows: removed %v err %v, want nothing and an error", removed, err)
	}
	for _, digest := range append(removedAtOnce, formerly, held) {
		if copied, indexed := f.has(digest); !copied || !indexed {
			t.Fatalf("%s removed while its index row could not be forgotten: copy %v row %v", digest, copied, indexed)
		}
	}
	if err := f.st.DB().Exec("UPDATE maintenance_phase SET phase='serving',revision=revision+1").Error; err != nil {
		t.Fatal(err)
	}
	// A push holds the racing copy for a majority write after the next
	// cleanup began: that writer counts this member as holding it.
	h.RecordHeld(racing, t0.Add(time.Minute+time.Second))
	// Another copy a derivation wanted and another held one, first seen by
	// the next cleanup.
	later := f.put(t, "an image whose row was deleted later")
	c.Remember(materialWanted{Items: []materialsync.Item{{Class: MaterialOfflineImage, Key: later, Path: "images/" + later + ".tar"}}})
	heldLater := f.put(t, "a batch file whose write never committed either")
	h.RecordHeld(heldLater, time.Now())

	// The first cleanup that can removes the secrets, the stale override and
	// this member's unpublished own copy with their rows, and the formerly
	// wanted and the held copy, whose grace began at the cleanup before.
	if _, err := c.SweepMaterials(ctx, f.st.MaterialRepo(), f.data, wanted, t0.Add(time.Minute), copies); err != nil {
		t.Fatal(err)
	}
	for _, digest := range append(removedAtOnce, formerly, held) {
		if copied, indexed := f.has(digest); copied || indexed {
			t.Errorf("%s stayed: copy %v row %v", digest, copied, indexed)
		}
	}
	for _, digest := range append(kept, later, heldLater, racing) {
		if copied, indexed := f.has(digest); !copied || !indexed {
			t.Errorf("%s was removed: copy %v row %v", digest, copied, indexed)
		}
	}
	// The next cleanup removes that one after its grace and keeps the rest.
	if _, err := c.SweepMaterials(ctx, f.st.MaterialRepo(), f.data, wanted, t0.Add(2*time.Minute), copies); err != nil {
		t.Fatal(err)
	}
	for _, digest := range []string{later, heldLater, racing} {
		if copied, indexed := f.has(digest); copied || indexed {
			t.Errorf("%s stayed after its grace: copy %v row %v", digest, copied, indexed)
		}
	}
	for _, digest := range kept {
		if copied, indexed := f.has(digest); !copied || !indexed {
			t.Errorf("%s was removed: copy %v row %v", digest, copied, indexed)
		}
	}
	for _, path := range []string{stage, other} {
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("%s was removed: %v", path, err)
		}
	}
}

// A writer may reuse a content-named file it finds at its consumer path and
// commit its row after the cleanup's fresh read. The cleanup that removes
// that consumer file keeps its canonical copy until the next cleanup, so the
// next completion installs the file from it without asking any member, and
// the row keeps both (ADR 0148 decision 4).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestMaterialCleanupKeepsTheCopyOfAConsumerFileItRemoves ./internal/server/app
func TestMaterialCleanupKeepsTheCopyOfAConsumerFileItRemoves(t *testing.T) {
	f := newCopySweepFixture(t)
	ctx := t.Context()
	body := "an offline image a writer reuses"
	key := f.put(t, body)
	name := "images/" + key + ".tar"
	consumer := filepath.Join(f.data, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(consumer), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(consumer, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(consumer, old, old); err != nil {
		t.Fatal(err)
	}
	var c materialCompletion
	c.SetInterval(30 * time.Second)
	// A derivation wanted it; its row was deleted since.
	c.Remember(materialWanted{Items: []materialsync.Item{{Class: MaterialOfflineImage, Key: key, Path: name}}})
	copies := materials.NewCopySweep(f.receiver.Holders(), f.bundle.info.ClusterID, 1)
	t0 := time.Now()
	for i, now := range []time.Time{t0, t0.Add(time.Minute)} {
		if _, err := c.SweepMaterials(ctx, f.st.MaterialRepo(), f.data, materialWanted{}, now, copies); err != nil {
			t.Fatalf("cleanup %d: %v", i+1, err)
		}
	}
	if _, err := os.Lstat(consumer); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the consumer file no row names stayed after two derivations: %v", err)
	}
	if copied, _ := f.has(key); !copied {
		t.Fatal("the canonical copy went in the cleanup that removed its consumer file")
	}
	// The writer's row commits after that cleanup's fresh read.
	if err := f.st.DB().Create(&store.Image{ImageRef: "sweep:reused", OfflineBlobPath: key + ".tar", OfflineBlobSHA256: key, OfflineBlobBytes: int64(len(body))}).Error; err != nil {
		t.Fatal(err)
	}
	var asked []string
	result, err := c.CompleteMaterials(ctx, materialCompletionIO{DataDir: f.data, St: f.st.MaterialRepo(), Self: 1,
		Fetch: func(_ context.Context, item materialsync.Item) (string, error) {
			asked = append(asked, item.Key)
			return "", materials.NewNotHeldError(1, []string{"2: HTTP 404"})
		}})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(consumer); err != nil || string(got) != body || len(asked) != 0 || len(result.Missing) != 0 {
		t.Fatalf("the reused file after the next completion: %q, %v; asked %v, missing %+v; want it installed from the copy without asking", got, err, asked, result.Missing)
	}
	if _, err := c.SweepMaterials(ctx, f.st.MaterialRepo(), f.data, result.Wanted, t0.Add(2*time.Minute), copies); err != nil {
		t.Fatal(err)
	}
	if copied, indexed := f.has(key); !copied || !indexed {
		t.Fatalf("the copy the row names again: copy %v row %v", copied, indexed)
	}
}

// An unanswered read of the publications keeps every copy: the cleanup
// fails and removes nothing.
func TestMaterialCleanupKeepsEveryCopyWithoutThePublications(t *testing.T) {
	h := new(materialHolders)
	if _, err := h.CopiesKept(t.Context(), failingMaterialReaders{errors.New("database stalled")}, strings.Repeat("a", 32), t.TempDir()); err == nil {
		t.Fatal("the copies to keep were answered without the publications")
	}
}

// GWKS-1107. A digest a published manifest lists as a member identity is
// never a data candidate: a copy of it that a batch row names and a push
// held for a majority write goes at the next cleanup, with this member's
// index row, without a grace (ADR 0148 decision 4).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialCleanupRemovesASecretABatchRowNames ./internal/server/app
func TestMaterialCleanupRemovesASecretABatchRowNames(t *testing.T) {
	f := newCopySweepFixture(t)
	ctx := t.Context()
	h := f.receiver.Holders()
	h.SetInterval(10 * time.Minute)
	body := "holder gate " + enrollmentDirectory + "/server.pem"
	identity := f.put(t, body)
	if identity != f.id {
		t.Fatalf("the copy %s is not the published identity %s", identity, f.id)
	}
	if err := os.Chtimes(f.copyPath(identity), time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	h.RecordPushedHold(f.invitedKey, identity, time.Now())
	if err := f.st.InTenant(store.DefaultTenantID).CreateBatchFile(&store.BatchFile{ID: "file-000000000000000000001107", Purpose: store.BatchFilePurposeInput, Filename: "in.jsonl", Bytes: int64(len(body)), Lines: 1, SHA256: identity}); err != nil {
		t.Fatal(err)
	}
	wanted := materialWanted{Items: []materialsync.Item{{Class: MaterialBatchFile, Key: identity, Path: "batch/file-000000000000000000001107"}}}
	var c materialCompletion
	c.Remember(wanted)
	copies := materials.NewCopySweep(h, f.bundle.info.ClusterID, 1)
	if _, err := c.SweepMaterials(ctx, f.st.MaterialRepo(), f.data, wanted, time.Now(), copies); err != nil {
		t.Fatal(err)
	}
	if copied, indexed := f.has(identity); copied || indexed {
		t.Fatalf("a published identity a batch row names and a push held: copy %v row %v, want both gone", copied, indexed)
	}
	if copied, indexed := f.has(f.override); !copied || !indexed {
		t.Fatalf("the published override: copy %v row %v, want kept", copied, indexed)
	}
}
