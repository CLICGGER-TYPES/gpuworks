//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-764: an invited member's archive restored at another data directory.
// The restored member takes the previous seed's member ID, and the image
// indexed that ID's copies under the previous seed's data directory. A member
// that rejoins finds that row, only probes the bytes, never sends them, and
// the restored member refused every manifest that lists the digest as not
// held at its canonical path. The restore must index the copies the archive
// gave this member, where this member serves them, and keep no other
// member's index rows, receipts or manifest pointers.
func TestClusterRestoreIndexesTheArchivedCopiesAsTheRestoredMembers(t *testing.T) {
	member := newInvitedClusterMember(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	running := member.running

	held := []byte("bytes this member holds as a content-addressed copy")
	digest := materialTestDigest(held)
	copyPath := filepath.Join(member.cfg.DataDir, "material-replicas", digest[:2], digest)
	if err := os.MkdirAll(filepath.Dir(copyPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copyPath, held, 0600); err != nil {
		t.Fatal(err)
	}
	// A transfer the backup caught half written is not a copy: the receiver's
	// temporary name, as material_transport.go writes it.
	if err := os.WriteFile(filepath.Join(filepath.Dir(copyPath), ".receiving-1"), held[:4], 0600); err != nil {
		t.Fatal(err)
	}
	// A copy the disk corrupted after it was received: named by a digest its
	// bytes no longer have.
	corrupted := []byte("bytes that were a copy of another digest")
	corruptDigest := materialTestDigest([]byte("the digest the corrupted copy had"))
	corruptPath := filepath.Join(member.cfg.DataDir, "material-replicas", corruptDigest[:2], corruptDigest)
	if err := os.MkdirAll(filepath.Dir(corruptPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(corruptPath, corrupted, 0600); err != nil {
		t.Fatal(err)
	}
	// What the image says about that digest: this member's own row, the
	// previous seed's row under the member ID a restore takes, and the other
	// members' receipts and pointers.
	// A restore opens the image in a new single-member database, whose ID is
	// the one every cluster's first member had: this member's here.
	restoredAs := member.id
	const thisID, otherID = 0x1111, 0x2222
	previousSeedCopy := filepath.Join("/previous-seed/data", "material-replicas", digest[:2], digest)
	for _, row := range []any{
		&store.MaterialReplica{Digest: digest, MemberID: thisID, Path: copyPath, RecordedAt: time.Now()},
		&store.MaterialReplica{Digest: digest, MemberID: int64(restoredAs), Path: previousSeedCopy, RecordedAt: time.Now()},
		&store.MaterialReplica{Digest: digest, MemberID: otherID, Path: "/other/data/material-replicas/" + digest[:2] + "/" + digest, RecordedAt: time.Now()},
		&store.MaterialRemoteReceipt{Digest: digest, MemberID: int64(restoredAs), Bytes: int64(len(held)), RecordedAt: time.Now()},
		&store.MaterialRemoteReceipt{Digest: digest, MemberID: otherID, Bytes: int64(len(held)), RecordedAt: time.Now()},
		&store.MaterialManifestRecord{SourceMemberID: int64(restoredAs), ClusterID: member.clusterID, SourceKey: member.seedKey, Digest: digest, Bytes: int64(len(held)), RecordedAt: time.Now()},
		&store.MaterialManifestRecord{SourceMemberID: thisID, ClusterID: member.clusterID, SourceKey: member.memberKey, Digest: digest, Bytes: int64(len(held)), RecordedAt: time.Now()},
	} {
		if err := running.DB().Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}

	backup, err := BackupCluster(ctx, member.cfg, ClusterBackupOptions{Dir: t.TempDir(), Timeout: 60 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	member.stop(t)

	// Another absolute data directory than the previous seed's.
	restored := filepath.Join(t.TempDir(), "data")
	result, err := RestoreClusterMember(ctx, Config{DataDir: restored}, backup.Path, ClusterRestoreOptions{Timeout: 120 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Notices) != 1 || result.Notices[0].Code() != messages.ErrorClusterRestoreReplicaCopyDiscarded ||
		result.Notices[0].Params()["count"] != 1 || result.Notices[0].Params()["paths"] != "material-replicas/"+corruptDigest[:2]+"/"+corruptDigest {
		t.Fatalf("restore notices = %+v, want one %s naming the corrupted copy", result.Notices, messages.ErrorClusterRestoreReplicaCopyDiscarded)
	}
	if result.Member.ID != restoredAs {
		t.Fatalf("restored member ID = %#x, want the previous seed's %#x", result.Member.ID, restoredAs)
	}
	reopened, err := store.OpenRuntime(ctx, filepath.Join(restored, "gpuworks.db"), bus.New(), store.ReplicatedBackend())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	}()

	root, err := filepath.EvalSymlinks(restored)
	if err != nil {
		t.Fatal(err)
	}
	// The receiver a running member builds over its own data directory.
	receiver, err := newMaterialReceiver(filepath.Join(root, "material-replicas"), result.Member.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkReceivedMaterialRows(ctx, reopened, receiver, []string{digest}); err != nil {
		t.Fatalf("a manifest that lists the archived copy is refused on the restored member: %v", err)
	}
	if err := checkReceivedMaterialRow(ctx, reopened, receiver, digest, filepath.Join(receiver.Root(), digest[:2], digest)); err != nil {
		t.Fatalf("the restored member's index row: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(receiver.Root(), digest[:2], digest)); err != nil || !bytes.Equal(got, held) {
		t.Fatalf("restored copy = %q, %v", got, err)
	}

	var replicas []store.MaterialReplica
	if err := reopened.DB().Order("member_id").Find(&replicas).Error; err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(receiver.Root(), digest[:2], digest)
	if len(replicas) != 1 || replicas[0].MemberID != int64(restoredAs) || replicas[0].Path != want {
		t.Fatalf("restored index = %+v, want only %s for member %#x", replicas, want, restoredAs)
	}
	var receipts, pointers int64
	if err := reopened.DB().Model(&store.MaterialRemoteReceipt{}).Count(&receipts).Error; err != nil {
		t.Fatal(err)
	}
	if err := reopened.DB().Model(&store.MaterialManifestRecord{}).Count(&pointers).Error; err != nil {
		t.Fatal(err)
	}
	if receipts != 0 || pointers != 0 {
		t.Fatalf("restored image keeps %d receipts and %d manifest pointers of the members it was taken among", receipts, pointers)
	}
	if _, err := os.Lstat(filepath.Join(receiver.Root(), corruptDigest[:2], corruptDigest)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the corrupted copy is restored under its digest: %v", err)
	}
}

func TestRestoredMaterialReplicas(t *testing.T) {
	good := materialTestDigest([]byte("good"))
	other := materialTestDigest([]byte("other"))
	files := []ClusterBackupFile{
		{Name: "data/material-replicas/" + good[:2] + "/" + good, Size: 4, SHA256: good},
		{Name: "data/material-replicas/" + other[:2] + "/" + other, Size: 4, SHA256: good},         // bytes of another digest
		{Name: "data/material-replicas/zz/" + other, Size: 5, SHA256: other},                       // wrong fan-out directory
		{Name: "data/material-replicas/" + good[:2] + "/.receiving-7", Size: 2, SHA256: good},      // a transfer in progress
		{Name: "data/material-replicas/" + good[:2] + "/" + good[:63], Size: 4, SHA256: good[:63]}, // not a digest
		{Name: "data/images/" + good[:2] + "/" + good, Size: 4, SHA256: good},                      // another directory
		{Name: "data/material-replicas/" + good, Size: 4, SHA256: good},                            // no fan-out directory
	}
	paths, corrupt := restoredMaterialReplicas(files, "/srv/data")
	want := map[string]string{good: filepath.Join("/srv/data", "material-replicas", good[:2], good)}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("copies = %v, want %v", paths, want)
	}
	if wantCorrupt := []string{files[1].Name}; !reflect.DeepEqual(corrupt, wantCorrupt) {
		t.Fatalf("corrupt = %v, want %v", corrupt, wantCorrupt)
	}
}

func TestDiscardedReplicaCopiesNotice(t *testing.T) {
	if notice := discardedReplicaCopies(nil); notice != nil {
		t.Fatalf("no discarded copy gave %+v", notice)
	}
	var names []string
	for i := range 23 {
		digest := materialTestDigest([]byte{byte(i)})
		names = append(names, "data/material-replicas/"+digest[:2]+"/"+digest)
	}
	notice := discardedReplicaCopies(names)
	if notice == nil || notice.Code() != messages.ErrorClusterRestoreReplicaCopyDiscarded || notice.Params()["count"] != 23 {
		t.Fatalf("notice = %+v", notice)
	}
	paths, _ := notice.Params()["paths"].(string)
	if !strings.HasSuffix(paths, " (+3)") || strings.Count(paths, ", ") != 19 || strings.Contains(paths, "data/") {
		t.Fatalf("paths = %q, want the first 20 data-directory-relative paths and (+3)", paths)
	}
}
