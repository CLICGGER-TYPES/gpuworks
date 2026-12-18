//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// errMaterialSourceUnpublished is the restart check's answer for a source that
// has published no manifest yet, as a member that has just joined. There is
// nothing to compare, so the cycle replicates in full; it is not a finding
// about material and must not close a proof made since.
var errMaterialSourceUnpublished = errors.New("material source has published no manifest")

// errMaterialRestartAlone is the restart check's answer for a member that is
// the only member of its configuration, as a seed restored from a backup
// before anyone joins it (GWKS-1076). No peer can confirm what it installed,
// so there is nothing to compare: the cycle replicates in full, and it is
// not a finding about material. With two or more members the check still
// needs the source and its peers.
var errMaterialRestartAlone = errors.New("material restart has no peer to compare with")

// judgeOwnMaterialAgainstPublication compares this member's current scan of
// its trust roots with the manifest it publishes (raw is that manifest's
// bytes, replicaRoot its canonical copies). A published path it lost, bytes
// the publication does not list, or any other difference is a verdict (ADR
// 0095 decisions 1 and 3, ADR 0148 decision 3).
//
// A difference is a finding only about stable bytes: when every file that
// differs changed since the previous self-check saw it, the files are being
// written and the answer is errMaterialOwnRewritten, pending (ADR 0148
// decision 3, GWKS-884). A nil stability takes every difference as stable.
func judgeOwnMaterialAgainstPublication(dataDir string, inventory MaterialInventory, manifest materialManifest, raw []byte, replicaRoot string, expected store.ClusterIdentity, memberID uint64, sourceKey string, stability *materialScanStability) error {
	// Both sides take only what the current registry counts as material: a
	// publication may still list a file that is now a derived trust root
	// (ADR 0148 decision 3), which the scan no longer reads.
	manifest, raw, err := materialManifestAsRegistered(manifest, raw)
	if err != nil {
		return err
	}
	differing, err := materialFilesDifferingFromPublication(dataDir, inventory, manifest)
	if err != nil {
		return err
	}
	tofuAppend, sshHostKeysMalformed, err := judgeSSHHostKeysTOFU(dataDir, replicaRoot, differing, manifest)
	if err != nil {
		return err
	}
	if tofuAppend {
		if stability != nil {
			stability.judge(nil)
		}
		return errMaterialSSHHostKeysTOFUAppend
	}
	if stability != nil {
		if len(differing) > 0 {
			stable, _ := stability.judge(differing)
			if len(stable) == 0 {
				return errMaterialOwnRewritten
			}
		} else {
			stability.judge(nil)
		}
	}
	if sshHostKeysMalformed {
		return errMaterialSSHHostKeysMalformed
	}
	// Bytes the publication does not name have no canonical copy yet, as
	// after an offline edit of this member's own files; that is the
	// difference from the publication, not a lost copy.
	listed := make(map[string]bool, len(manifest.Files))
	for _, file := range manifest.Files {
		listed[file.SHA256] = true
	}
	paths := make(map[string]string, len(inventory.Files))
	for _, file := range inventory.Files {
		if !listed[file.SHA256] {
			return fmt.Errorf("%w: unpublished %s material", errMaterialRestartUnpublishedBytes, file.Class)
		}
		paths[file.SHA256] = filepath.Join(replicaRoot, file.SHA256[:2], file.SHA256)
	}
	current, err := buildMaterialManifest(dataDir, inventory, paths, expected, memberID, sourceKey)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, raw) {
		return errors.New("material restart inventory differs from published bytes")
	}
	return nil
}

// materialFilesDifferingFromPublication answers the files of this member's
// scan that differ from its publication, by path relative to the data
// directory, with what the scan saw of each: a file whose digest differs, a
// file the publication does not list, and a published file the scan did not
// find (absent).
func materialFilesDifferingFromPublication(dataDir string, inventory MaterialInventory, manifest materialManifest) (map[string]materialScanFacts, error) {
	root, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return nil, err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	published := make(map[string]string, len(manifest.Files))
	for _, file := range manifest.Files {
		published[file.Path] = file.SHA256
	}
	differing := map[string]materialScanFacts{}
	seen := make(map[string]bool, len(inventory.Files))
	for _, file := range inventory.Files {
		rel, err := filepath.Rel(root, file.Path)
		if err != nil {
			return nil, err
		}
		rel = filepath.ToSlash(rel)
		seen[rel] = true
		if digest, ok := published[rel]; ok && digest == file.SHA256 {
			continue
		}
		differing[rel] = materialScanFacts{digest: file.SHA256, size: file.ScanSize, modTime: file.ScanModTime}
	}
	for path := range published {
		if !seen[path] {
			differing[path] = materialScanFacts{absent: true}
		}
	}
	return differing, nil
}

// materialManifestAsRegistered answers manifest without the entries whose
// path the current registry no longer counts as material, and its canonical
// bytes. A manifest with no such entry is answered as it is, raw included.
func materialManifestAsRegistered(manifest materialManifest, raw []byte) (materialManifest, []byte, error) {
	kept := make([]materialManifestFile, 0, len(manifest.Files))
	for _, file := range manifest.Files {
		if p, ok := memberdata.Lookup(file.Path); ok && p.Kind == memberdata.KindMaterial {
			kept = append(kept, file)
		}
	}
	if len(kept) == len(manifest.Files) {
		return manifest, raw, nil
	}
	manifest.Files = kept
	current, err := json.Marshal(manifest)
	if err != nil {
		return materialManifest{}, nil, err
	}
	return manifest, current, nil
}

// errMaterialInventoryUnpublished is the self-check's answer when this
// member's publication is a manifest of an earlier version, which lists other
// classes (ADR 0148 decision 2): there is nothing to compare, and the full
// pass that follows republishes. It is pending work, not a finding about
// material.
var errMaterialInventoryUnpublished = errors.New("material inventory changed since its publication")

// errMaterialRestartUnpublishedBytes is the restart check's verdict when this
// member holds bytes its own publication does not list, as after an offline
// edit of its own files (GWKS-766). It closes the member like any difference
// from the publication; the full pass that follows republishes.
var errMaterialRestartUnpublishedBytes = errors.New("material restart inventory differs from published bytes")

// errMaterialRestartPointerChanged is the restart check's verdict when this
// member's own published manifest pointer changed or disappeared between the
// check's opening and closing reads (ADR 0095 decision 16). Only this member
// publishes its own pointer and the restart check never publishes, so a change
// under the check is a verdict rather than pending work.
var errMaterialRestartPointerChanged = errors.New("material restart published pointer changed")

// checkMaterialReplicationRestart restores scheduling observations only. It
// never publishes material, installs consumers, or grants business readiness.
// Public authorization/phase revisions and the full pointer detect intervening
// public transitions. Like a normal replication cycle, this does not promise
// detection of native configuration ABA or restoration by arbitrary raw SQL.
func checkMaterialReplicationRestart(ctx context.Context, dataDir string, st *store.Store, bundle *enrollmentBundle, sourceID uint64, sourceKey string, expected store.ClusterIdentity, grant store.ClusterMembershipGrant, stability *materialScanStability) (store.MaterialManifestRecord, error) {
	return checkMaterialReplicationRestartWithGrant(ctx, dataDir, st, bundle, sourceID, sourceKey, expected, grant, stability, func(ctx context.Context) (uint64, store.ClusterMembershipGrant, error) {
		return st.GrantClusterMembership(ctx, expected, sourceKey)
	})
}

func checkMaterialReplicationRestartWithGrant(ctx context.Context, dataDir string, st *store.Store, bundle *enrollmentBundle, sourceID uint64, sourceKey string, expected store.ClusterIdentity, initial store.ClusterMembershipGrant, stability *materialScanStability, grantFn func(context.Context) (uint64, store.ClusterMembershipGrant, error)) (result store.MaterialManifestRecord, err error) {
	if err := ctx.Err(); err != nil {
		return result, err
	}
	isSource := func(m store.ClusterTransportMember) bool {
		return m.ID == sourceID && m.KeyFingerprint == sourceKey && bundle != nil && m.EnrollmentOrigin == bundle.info.PublicURL
	}
	members := initial.Authorized()
	counted := initial.Counted()
	if st != nil && sourceID != 0 && grantFn != nil && len(counted) == 1 && len(members) == 1 && isSource(members[0]) {
		return result, errMaterialRestartAlone
	}
	if st != nil && sourceID != 0 && grantFn != nil && len(counted) >= 2 && len(members) < 2 && slices.ContainsFunc(members, isSource) {
		return result, &store.MaterialPeersUnboundError{Configured: len(counted), Bound: len(members)}
	}
	if st == nil || sourceID == 0 || len(members) < 2 || grantFn == nil || !slices.ContainsFunc(members, isSource) {
		return result, errors.New("material restart requires the current source and peers")
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return result, err
	}
	defer func() {
		rootErr, closeErr, canceled := checkMaterialDataRoot(dataDir, root), root.Close(), ctx.Err()
		if rootErr != nil || closeErr != nil || canceled != nil {
			err = errors.Join(err, rootErr, closeErr, canceled)
		}
		if err != nil {
			result = store.MaterialManifestRecord{}
		}
	}()
	if err := checkMaterialDataRoot(dataDir, root); err != nil {
		return result, err
	}
	revision, current, err := grantFn(ctx)
	if err != nil {
		return result, err
	}
	if revision == 0 {
		return result, errors.New("material restart membership differs from observation")
	}
	if !sameMembersAsideFromRoles(current.Authorized(), initial.Authorized()) || !sameCountedAsideFromRoles(current.Counted(), initial.Counted()) {
		return result, materialMembershipChangedDuring("restart check", sourceID, bundle.info.PublicURL, current.Authorized())
	}
	phase, err := st.ReadMaintenancePhase(ctx)
	if err != nil {
		return result, err
	}
	if phase.Phase != store.MaintenanceServing {
		return result, store.ErrMaintenanceNotServing
	}
	pointer, err := st.MaterialManifestBySource(ctx, int64(sourceID))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return result, errMaterialSourceUnpublished
	}
	if err != nil {
		return result, err
	}
	if pointer.ClusterID != expected.ClusterID || pointer.SourceKey != sourceKey || !validMaterialDigest(pointer.Digest) || pointer.Bytes <= 0 || pointer.Bytes > maxMaterialManifestBytes || pointer.RecordedAt.IsZero() {
		return result, errors.New("material restart pointer differs from current source")
	}
	canonical, err := filepath.Abs(dataDir)
	if err != nil {
		return result, err
	}
	receiver, err := newMaterialReceiver(filepath.Join(canonical, "material-replicas"), sourceID)
	if err != nil {
		return result, err
	}
	if err := checkLocalRestartMaterial(ctx, dataDir, st, receiver, expected, pointer, stability); err != nil {
		return result, err
	}
	// No SQL snapshot/transaction is kept open while a peer verifies its own
	// current bytes, index and installed consumer paths over pinned mutual TLS.
	// Every member is asked before anything is decided: a partitioned or
	// pending member is no evidence about these bytes and the repair run that
	// follows handles it, but it must not hide a later member's verdict.
	if err := confirmMaterialMembers(ctx, pointer, sourceID, members, materialActionInstalled, func(member store.ClusterTransportMember) error {
		client, err := memberMaterialClient(bundle, member.EnrollmentOrigin, member.KeyFingerprint)
		if err != nil {
			return err
		}
		defer client.CloseIdleConnections()
		return checkRemoteInstalledMaterialManifest(ctx, client, member.EnrollmentOrigin, pointer.Digest, sourceID, member.ID)
	}); err != nil {
		return result, err
	}
	// Repeat every local validation after HTTP; a successful earlier parse or
	// hash is not evidence that mutable source/consumer files stayed unchanged.
	if err := checkLocalRestartMaterial(ctx, dataDir, st, receiver, expected, pointer, stability); err != nil {
		return result, err
	}
	finalRevision, finalGrant, err := grantFn(ctx)
	if err != nil {
		return result, err
	}
	finalPhase, err := st.ReadMaintenancePhase(ctx)
	if err != nil {
		return result, err
	}
	latest, err := st.MaterialManifestBySource(ctx, int64(sourceID))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return result, errMaterialRestartPointerChanged
	}
	if err != nil {
		return result, err
	}
	// Closing verdicts and member absence take precedence over pending changes
	// so a concurrent membership or maintenance transition never hides them.
	// The authorization revision is the membership snapshot's revision: a
	// member claiming its admission advances it before the list shows the
	// member. A change of database role alone leaves the member set unchanged
	// (ADR 0095 decision 16, GWKS-1137, GWKS-1141).
	membershipChanged := finalRevision != revision || !sameMembersAsideFromRoles(finalGrant.Authorized(), initial.Authorized()) || !sameCountedAsideFromRoles(finalGrant.Counted(), initial.Counted())
	if membershipChanged && localMaterialMemberAbsent(sourceID, bundle.info.PublicURL, finalGrant.Authorized()) {
		return result, materialMembershipChangedDuring("restart check", sourceID, bundle.info.PublicURL, finalGrant.Authorized())
	}
	if !sameBootstrapMaterialPointers([]store.MaterialManifestRecord{pointer}, []store.MaterialManifestRecord{latest}) {
		return result, errMaterialRestartPointerChanged
	}
	if membershipChanged {
		return result, materialMembershipChangedDuring("restart check", sourceID, bundle.info.PublicURL, finalGrant.Authorized())
	}
	if finalPhase.Phase != store.MaintenanceServing {
		return result, store.ErrMaintenanceNotServing
	}
	if finalPhase != phase {
		return result, store.ErrMaintenancePhaseChanged
	}
	return pointer, nil
}

func checkLocalRestartMaterial(ctx context.Context, dataDir string, st *store.Store, receiver *materialReceiver, expected store.ClusterIdentity, pointer store.MaterialManifestRecord, stability *materialScanStability) error {
	manifestPath := filepath.Join(receiver.root, pointer.Digest[:2], pointer.Digest)
	if err := checkReceivedMaterialRow(ctx, st, receiver, pointer.Digest, manifestPath); err != nil {
		return err
	}
	raw, err := readReceivedMaterial(ctx, manifestPath, pointer.Digest, pointer.Bytes)
	if err != nil {
		if ctx.Err() == nil {
			observeOwnCanonicalReplica(ctx, &ownCanonicalReplicaIssue{
				Digest:        pointer.Digest,
				Class:         "manifest",
				Path:          "manifest",
				Reason:        classifyCanonicalCopyFailure(manifestPath, pointer.Digest, pointer.Bytes),
				ExpectedBytes: pointer.Bytes,
			})
		}
		return err
	}
	manifest, err := parseMaterialManifest(raw, expected, receiver.memberID, pointer.SourceKey)
	if errors.Is(err, errMaterialManifestVersion) {
		// Published by an earlier version: nothing to compare until the next
		// full pass publishes again (ADR 0148 decision 2).
		return errMaterialInventoryUnpublished
	}
	if err != nil {
		return err
	}
	inventory, err := inspectTrustRootMaterials(ctx, dataDir, st)
	if err != nil {
		return err
	}
	if err := judgeOwnMaterialAgainstPublication(dataDir, inventory, manifest, raw, receiver.root, expected, receiver.memberID, pointer.SourceKey, stability); err != nil {
		return err
	}
	// The master key and the member identity have no canonical copy (ADR
	// 0148 decision 1); the judge above compared them at their paths.
	copied := copiedMaterialFiles(manifest)
	digests := []string{pointer.Digest}
	for _, file := range copied {
		if file.SHA256 != pointer.Digest {
			digests = append(digests, file.SHA256)
		}
	}
	if err := checkReceivedMaterialRows(ctx, st, receiver, digests); err != nil {
		return err
	}
	if issue, err := verifyOwnCanonicalReplicaFiles(ctx, receiver.root, manifest); err != nil {
		if issue != nil {
			observeOwnCanonicalReplica(ctx, issue)
		}
		return err
	}
	if err := checkInstalledMaterialManifest(ctx, receiver, manifest); err != nil {
		return err
	}
	if err := checkReceivedMaterialRows(ctx, st, receiver, digests); err != nil {
		return err
	}
	observeOwnCanonicalReplica(ctx, nil)
	return nil
}

// checkOwnPublishedMaterial judges a full pass's scan against the manifest
// this member publishes, as the periodic check does (ADR 0095 decisions 1 to
// 3). The cycle runs it on the passes the periodic check skips (a forced
// installation, a changed membership), so that a difference in this member's
// own material is a verdict there too instead of being republished
// unnoticed. Without a publication of this member, or with one of an
// earlier manifest version, there is nothing to compare.
func checkOwnPublishedMaterial(ctx context.Context, dataDir string, st *store.Store, sourceID uint64, sourceKey string, expected store.ClusterIdentity, inventory MaterialInventory, stability *materialScanStability) error {
	pointer, err := st.MaterialManifestBySource(ctx, int64(sourceID))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if pointer.ClusterID != expected.ClusterID || pointer.SourceKey != sourceKey || !validMaterialDigest(pointer.Digest) || pointer.Bytes <= 0 || pointer.Bytes > maxMaterialManifestBytes {
		return errors.New("published material manifest differs from current sender")
	}
	root, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return err
	}
	replicas := filepath.Join(root, "material-replicas")
	manifestPath := filepath.Join(replicas, pointer.Digest[:2], pointer.Digest)
	raw, err := readReceivedMaterial(ctx, manifestPath, pointer.Digest, pointer.Bytes)
	if err != nil {
		if ctx.Err() == nil {
			observeOwnCanonicalReplica(ctx, &ownCanonicalReplicaIssue{
				Digest:        pointer.Digest,
				Class:         "manifest",
				Path:          "manifest",
				Reason:        classifyCanonicalCopyFailure(manifestPath, pointer.Digest, pointer.Bytes),
				ExpectedBytes: pointer.Bytes,
			})
		}
		return fmt.Errorf("read own published material manifest: %w", err)
	}
	manifest, err := parseMaterialManifest(raw, expected, sourceID, sourceKey)
	if errors.Is(err, errMaterialManifestVersion) {
		// Published by an earlier version: nothing to compare; this pass
		// publishes again (ADR 0148 decision 2).
		return nil
	}
	if err != nil {
		return err
	}
	if err := judgeOwnMaterialAgainstPublication(dataDir, inventory, manifest, raw, replicas, expected, sourceID, sourceKey, stability); err != nil {
		return err
	}
	if issue, err := verifyOwnCanonicalReplicaFiles(ctx, replicas, manifest); err != nil {
		if issue != nil {
			observeOwnCanonicalReplica(ctx, issue)
		}
		return err
	}
	observeOwnCanonicalReplica(ctx, nil)
	return nil
}
