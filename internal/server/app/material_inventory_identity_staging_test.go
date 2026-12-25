//go:build linux && dqlite

package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func inventoryIdentityStagingFixture(t *testing.T) (string, *store.Store, string, identity.TransportPolicy) {
	t.Helper()
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := os.WriteFile(filepath.Join(root, "master.key"), []byte("inventory fixture master"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "gpuworks.db.dqlite", ".transport")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	key, err := identity.CreateMemberKey(filepath.Join(dir, "member.key"))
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
	policy := identity.TransportPolicy{ClusterID: strings.Repeat("a", 32), CAFingerprint: strings.Repeat("b", 64), Revision: 1, SourceRevision: 1, AllowedKeys: []string{fingerprint}}
	path := filepath.Join(dir, "policy.json")
	if err := identity.PublishTransportPolicy(path, 0, policy); err != nil {
		t.Fatal(err)
	}
	return root, st, path, policy
}

// The transport policy and its writer's staging files are derived trust
// roots, not material (ADR 0148 decision 3, GWKS-1092): the scan leaves both
// out, and keeps a similarly named file anywhere else.
func TestMaterialInventoryIdentityLeavesOutTheTransportPolicyAndItsStaging(t *testing.T) {
	root, st, policyPath, _ := inventoryIdentityStagingFixture(t)
	// Reproduce the writer's real CreateTemp prefix and partially written bytes.
	staging, err := os.CreateTemp(filepath.Dir(policyPath), ".transport-policy-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(staging.Name()) })
	if _, err := staging.WriteString(`{"revision":`); err != nil {
		_ = staging.Close()
		t.Fatal(err)
	}
	if err := staging.Close(); err != nil {
		t.Fatal(err)
	}
	kept := []string{
		filepath.Join(filepath.Dir(policyPath), "member.key"),
		filepath.Join(root, "cluster-enrollment", ".transport-policy-final"),
		filepath.Join(root, "cluster-enrollment", ".transport", ".transport-policy-final"),
		filepath.Join(root, "dl", ".transport-policy-final"),
	}
	for _, path := range kept[1:] {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("published bytes at "+filepath.Base(filepath.Dir(path))), 0600); err != nil {
			t.Fatal(err)
		}
	}
	inventory, err := InspectRequiredMaterials(t.Context(), root, st)
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]bool{}
	for _, file := range inventory.Files {
		paths[file.Path] = true
	}
	if paths[staging.Name()] {
		t.Error("unpublished transport writer staging bytes entered the inventory")
	}
	if paths[policyPath] {
		t.Error("the transport policy, a derived trust root, entered the inventory")
	}
	for _, path := range kept {
		if !paths[path] {
			t.Errorf("transport key or similarly named material was omitted: %s", path)
		}
	}
}

// republishedCopiedFile scans the fixture's materials, then writes the next
// revision of an agent override over the scanned one, the same size, by
// rename (a new inode), as an operator's replacement does. It returns the
// scan, the file's digest and facts in it, and the path. The file is one of a
// class this member copies into its canonical copies; the master key and the
// member identity are never copied (ADR 0148 decision 1).
func republishedCopiedFile(t *testing.T) (string, *store.Store, string, MaterialInventory, string, os.FileInfo) {
	t.Helper()
	root, st, _, _ := inventoryIdentityStagingFixture(t)
	path := filepath.Join(root, "dl", "override-agent")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("agent override revision 1"), 0600); err != nil {
		t.Fatal(err)
	}
	inventory, err := InspectRequiredMaterials(t.Context(), root, st)
	if err != nil {
		t.Fatal(err)
	}
	var oldDigest string
	for _, file := range inventory.Files {
		if file.Path == path {
			oldDigest = file.SHA256
		}
	}
	if oldDigest == "" {
		t.Fatal("the agent override is absent from the original inventory")
	}
	scanned, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	next := path + ".next"
	if err := os.WriteFile(next, []byte("agent override revision 2"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
	return root, st, path, inventory, oldDigest, scanned
}

func TestMaterialInventoryReplacementStillRejectsStaleSnapshot(t *testing.T) {
	root, st, path, inventory, oldDigest, scanned := republishedCopiedFile(t)
	// The two revisions are the same size, and on a file system with coarse
	// timestamps the republished file can carry the scan's time too. This
	// case makes the time differ on purpose (GWKS-976); the same size and
	// time are the next test's case.
	later := scanned.ModTime().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	local, err := persistLocalMaterialInventory(t.Context(), root, st, 7, inventory)
	if !errors.Is(err, errMaterialTransferDigestMismatch) || local != nil {
		t.Fatalf("stale identity snapshot was accepted: local=%v err=%v", local, err)
	}
	// GWKS-835: the failure says which file changed between the scan and the
	// copy, with the scan's facts beside the file's current ones.
	var mismatch *materialLocalDigestMismatch
	if !errors.As(err, &mismatch) {
		t.Fatalf("the mismatch carries no account of the file: %v", err)
	}
	current, statErr := os.Stat(path)
	if statErr != nil {
		t.Fatal(statErr)
	}
	// The republished file differs in size or time, so it is not hashed
	// again: its current digest stays unknown.
	if mismatch.Class != MaterialAgentOverride || mismatch.Path != path || mismatch.ScanSHA256 != oldDigest ||
		mismatch.ScanSize != scanned.Size() || !mismatch.ScanModTime.Equal(scanned.ModTime()) ||
		mismatch.CurrentSize != current.Size() || !mismatch.CurrentModTime.Equal(current.ModTime()) ||
		(mismatch.CurrentSize == mismatch.ScanSize && mismatch.CurrentModTime.Equal(mismatch.ScanModTime)) || mismatch.CurrentSHA256 != "" {
		t.Fatalf("mismatch account %+v; want class %s, path %s, scan %s/%d/%v, current %d/%v", mismatch, MaterialAgentOverride, path,
			oldDigest, scanned.Size(), scanned.ModTime(), current.Size(), current.ModTime())
	}
	// A file that changed between the scan and its copy is being written:
	// the pass is pending and the next one scans again (ADR 0148 decision 3,
	// GWKS-884). It used to close the member.
	if materialReplicationFailureInvalidates(fmt.Errorf("replicate: %w", err)) || materialPassOutcomeOf(err) != passPendingRewritten {
		t.Fatalf("a file rewritten during the pass is a verdict: %v (%s)", err, materialPassOutcomeOf(err))
	}
	fields := map[string]any{}
	raw := materialLocalDigestMismatchFields(fmt.Errorf("pass: %w", err))
	for i := 0; i+1 < len(raw); i += 2 {
		fields[raw[i].(string)] = raw[i+1]
	}
	want := map[string]any{"failure_stage": "persist_local_digest_mismatch", "material_class": string(MaterialAgentOverride),
		"material_path": path, "scan_sha256": oldDigest, "scan_size": scanned.Size(), "scan_mtime": scanned.ModTime(),
		"current_sha256": "", "current_size": current.Size(), "current_mtime": current.ModTime()}
	if len(fields) != len(want) {
		t.Fatalf("log fields %v, want %v", fields, want)
	}
	for key, value := range want {
		if got, ok := fields[key]; !ok || (key == "scan_mtime" || key == "current_mtime") && !got.(time.Time).Equal(value.(time.Time)) ||
			key != "scan_mtime" && key != "current_mtime" && got != value {
			t.Fatalf("log field %s = %v, want %v", key, fields[key], value)
		}
	}
	if extra := materialLocalDigestMismatchFields(errors.New("other")); extra != nil {
		t.Fatalf("another failure logged mismatch fields: %v", extra)
	}
	for _, model := range []any{&store.MaterialReplica{}, &store.MaterialManifestRecord{}} {
		var count int64
		if err := st.DB().Model(model).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("failed snapshot published indexed state: %T count=%d err=%v", model, count, err)
		}
	}
	fresh, err := InspectRequiredMaterials(t.Context(), root, st)
	if err != nil {
		t.Fatal(err)
	}
	local, err = persistLocalMaterialInventory(t.Context(), root, st, 7, fresh)
	if err != nil {
		t.Fatalf("fresh snapshot failed after a legitimate replacement: %v", err)
	}
	if _, exists := local[oldDigest]; exists {
		t.Fatal("fresh snapshot reused the stale digest")
	}
	for _, file := range fresh.Files {
		if memberdata.Secret(file.Class) {
			if _, copied := local[file.SHA256]; copied {
				t.Fatalf("%s was copied into the canonical copies", file.Class)
			}
			continue
		}
		if digest, err := hashFile(local[file.SHA256]); err != nil || digest != file.SHA256 {
			t.Fatalf("fresh immutable copy differs: digest=%s err=%v", digest, err)
		}
	}
	var oldReferences int64
	if err := st.DB().Model(&store.MaterialReplica{}).Where("digest = ?", oldDigest).Count(&oldReferences).Error; err != nil || oldReferences != 0 {
		t.Fatalf("stale bytes gained a reference: count=%d err=%v", oldReferences, err)
	}
}

// A file rewritten in place with the same size and time is hashed again, so
// its new digest is shown; a file that is gone has no current facts.
func TestLocalDigestMismatchAccountOfAnUnchangedLookingOrMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "member.key")
	if err := os.WriteFile(path, []byte("scanned bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	scanDigest, err := hashMaterialFile(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	file := MaterialFile{Class: MaterialMemberIdentity, Path: path, SHA256: scanDigest, ScanSize: info.Size(), ScanModTime: info.ModTime()}
	if err := os.WriteFile(path, []byte("written bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	nowDigest, err := hashMaterialFile(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	same := newMaterialLocalDigestMismatch(t.Context(), file, errMaterialTransferDigestMismatch)
	if same.CurrentSize != info.Size() || !same.CurrentModTime.Equal(info.ModTime()) || same.CurrentSHA256 != nowDigest || nowDigest == scanDigest {
		t.Fatalf("in-place rewrite: %+v, want current digest %s", same, nowDigest)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	gone := newMaterialLocalDigestMismatch(t.Context(), file, errMaterialTransferDigestMismatch)
	if gone.CurrentSize != -1 || gone.CurrentSHA256 != "" || !gone.CurrentModTime.IsZero() || !errors.Is(gone, errMaterialTransferDigestMismatch) {
		t.Fatalf("missing file: %+v", gone)
	}
}

// A republished file whose size and time both match the scan's (the two
// revisions are the same size; a coarse timestamp or a restored time keeps
// the time) is still refused, and the mismatch hashes it again, so the
// account carries its current digest (GWKS-976).
func TestMaterialInventoryReplacementWithTheScansSizeAndTimeStillRejects(t *testing.T) {
	root, st, path, inventory, oldDigest, _ := republishedCopiedFile(t)
	// The facts the product compares against: the scan's, from the inventory.
	var scanned MaterialFile
	for _, file := range inventory.Files {
		if file.Path == path {
			scanned = file
		}
	}
	if err := os.Chtimes(path, scanned.ScanModTime, scanned.ScanModTime); err != nil {
		t.Fatal(err)
	}
	current, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if current.Size() != scanned.ScanSize || !current.ModTime().Equal(scanned.ScanModTime) {
		t.Fatalf("the republished file is %d bytes at %v, the scan saw %d at %v: not the case this test covers",
			current.Size(), current.ModTime(), scanned.ScanSize, scanned.ScanModTime)
	}
	newDigest, err := hashFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if newDigest == oldDigest {
		t.Fatal("the republished file has the scanned bytes")
	}
	local, err := persistLocalMaterialInventory(t.Context(), root, st, 7, inventory)
	if !errors.Is(err, errMaterialTransferDigestMismatch) || local != nil {
		t.Fatalf("stale identity snapshot was accepted: local=%v err=%v", local, err)
	}
	var mismatch *materialLocalDigestMismatch
	if !errors.As(err, &mismatch) {
		t.Fatalf("the mismatch carries no account of the file: %v", err)
	}
	if mismatch.Class != MaterialAgentOverride || mismatch.Path != path || mismatch.ScanSHA256 != oldDigest ||
		mismatch.ScanSize != scanned.ScanSize || !mismatch.ScanModTime.Equal(scanned.ScanModTime) ||
		mismatch.CurrentSize != scanned.ScanSize || !mismatch.CurrentModTime.Equal(scanned.ScanModTime) || mismatch.CurrentSHA256 != newDigest {
		t.Fatalf("mismatch account %+v; want class %s, path %s, scan %s/%d/%v, current %s with the scan's size and time", mismatch,
			MaterialAgentOverride, path, oldDigest, scanned.ScanSize, scanned.ScanModTime, newDigest)
	}
	if materialReplicationFailureInvalidates(fmt.Errorf("replicate: %w", err)) {
		t.Fatalf("a file rewritten during the pass is a verdict: %v", err)
	}
	for _, model := range []any{&store.MaterialReplica{}, &store.MaterialManifestRecord{}} {
		var count int64
		if err := st.DB().Model(model).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("failed snapshot published indexed state: %T count=%d err=%v", model, count, err)
		}
	}
}
