//go:build linux && dqlite

package materials

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// ErrSourceUnpublished is the restart check's answer for a source that
// has published no manifest yet, as a member that has just joined. There is
// nothing to compare, so the cycle replicates in full; it is not a finding
// about material and must not close a proof made since.
var ErrSourceUnpublished = errors.New("material source has published no manifest")

// ErrRestartAlone is the restart check's answer for a member that is
// the only member of its configuration, as a seed restored from a backup
// before anyone joins it (GWKS-1076). No peer can confirm what it installed,
// so there is nothing to compare: the cycle replicates in full, and it is
// not a finding about material. With two or more members the check still
// needs the source and its peers.
var ErrRestartAlone = errors.New("material restart has no peer to compare with")

// JudgeOwnMaterialAgainstPublication compares this member's current scan of
// its trust roots with the manifest it publishes (raw is that manifest's
// bytes, replicaRoot its canonical copies). A published path it lost, bytes
// the publication does not list, or any other difference is a verdict (ADR
// 0095 decisions 1 and 3, ADR 0148 decision 3).
//
// A difference is a finding only about stable bytes: when every file that
// differs changed since the previous self-check saw it, the files are being
// written and the answer is ErrOwnRewritten, pending (ADR 0148
// decision 3, GWKS-884). A nil stability takes every difference as stable.
func JudgeOwnMaterialAgainstPublication(dataDir string, inventory MaterialInventory, manifest Manifest, raw []byte, replicaRoot string, expected materialmodel.ClusterIdentity, memberID uint64, sourceKey string, stability *ScanStability) error {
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
		return ErrMaterialSSHHostKeysTOFUAppend
	}
	if stability != nil {
		if len(differing) > 0 {
			stable, _ := stability.judge(differing)
			if len(stable) == 0 {
				return ErrOwnRewritten
			}
		} else {
			stability.judge(nil)
		}
	}
	if sshHostKeysMalformed {
		return ErrSSHHostKeysMalformed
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
			return fmt.Errorf("%w: unpublished %s material", ErrMaterialRestartUnpublishedBytes, file.Class)
		}
		paths[file.SHA256] = filepath.Join(replicaRoot, file.SHA256[:2], file.SHA256)
	}
	current, err := BuildManifest(dataDir, inventory, paths, expected, memberID, sourceKey)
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
func materialFilesDifferingFromPublication(dataDir string, inventory MaterialInventory, manifest Manifest) (map[string]MaterialScanFacts, error) {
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
	differing := map[string]MaterialScanFacts{}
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
		differing[rel] = MaterialScanFacts{digest: file.SHA256, size: file.ScanSize, modTime: file.ScanModTime}
	}
	for path := range published {
		if !seen[path] {
			differing[path] = MaterialScanFacts{absent: true}
		}
	}
	return differing, nil
}

// materialManifestAsRegistered answers manifest without the entries whose
// path the current registry no longer counts as material, and its canonical
// bytes. A manifest with no such entry is answered as it is, raw included.
func materialManifestAsRegistered(manifest Manifest, raw []byte) (Manifest, []byte, error) {
	kept := make([]ManifestFile, 0, len(manifest.Files))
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
		return Manifest{}, nil, err
	}
	return manifest, current, nil
}

// ErrMaterialInventoryUnpublished is the self-check's answer when this
// member's publication is a manifest of an earlier version, which lists other
// classes (ADR 0148 decision 2): there is nothing to compare, and the full
// pass that follows republishes. It is pending work, not a finding about
// material.
var ErrMaterialInventoryUnpublished = errors.New("material inventory changed since its publication")

// ErrMaterialRestartUnpublishedBytes is the restart check's verdict when this
// member holds bytes its own publication does not list, as after an offline
// edit of its own files (GWKS-766). It closes the member like any difference
// from the publication; the full pass that follows republishes.
var ErrMaterialRestartUnpublishedBytes = errors.New("material restart inventory differs from published bytes")

// ErrMaterialRestartPointerChanged is the restart check's verdict when this
// member's own published manifest pointer changed or disappeared between the
// check's opening and closing reads (ADR 0095 decision 16). Only this member
// publishes its own pointer and the restart check never publishes, so a change
// under the check is a verdict rather than pending work.
var ErrMaterialRestartPointerChanged = errors.New("material restart published pointer changed")

// CheckReplicationRestart restores scheduling observations only. It
// never publishes material, installs consumers, or grants business readiness.
// Public authorization/phase revisions and the full pointer detect intervening
// public transitions. Like a normal replication cycle, this does not promise
// detection of native configuration ABA or restoration by arbitrary raw SQL.
func CheckReplicationRestart(ctx context.Context, dataDir string, st materialmodel.Repo, bundle *Bundle, sourceID uint64, sourceKey string, expected materialmodel.ClusterIdentity, grant materialmodel.ClusterMembershipGrant, stability *ScanStability) (materialmodel.MaterialManifestRecord, error) {
	return CheckReplicationRestartWithGrant(ctx, dataDir, st, bundle, sourceID, sourceKey, expected, grant, stability, func(ctx context.Context) (uint64, materialmodel.ClusterMembershipGrant, error) {
		return st.GrantClusterMembership(ctx, expected, sourceKey)
	})
}

func CheckReplicationRestartWithGrant(ctx context.Context, dataDir string, st materialmodel.Repo, bundle *Bundle, sourceID uint64, sourceKey string, expected materialmodel.ClusterIdentity, initial materialmodel.ClusterMembershipGrant, stability *ScanStability, grantFn func(context.Context) (uint64, materialmodel.ClusterMembershipGrant, error)) (result materialmodel.MaterialManifestRecord, err error) {
	if err := ctx.Err(); err != nil {
		return result, err
	}
	isSource := func(m materialmodel.ClusterTransportMember) bool {
		return m.ID == sourceID && m.KeyFingerprint == sourceKey && bundle != nil && m.EnrollmentOrigin == bundle.PublicURL
	}
	members := initial.Authorized()
	counted := initial.Counted()
	if st != nil && sourceID != 0 && grantFn != nil && len(counted) == 1 && len(members) == 1 && isSource(members[0]) {
		return result, ErrRestartAlone
	}
	if st != nil && sourceID != 0 && grantFn != nil && len(counted) >= 2 && len(members) < 2 && slices.ContainsFunc(members, isSource) {
		return result, &materialmodel.MaterialPeersUnboundError{Configured: len(counted), Bound: len(members)}
	}
	if st == nil || sourceID == 0 || len(members) < 2 || grantFn == nil || !slices.ContainsFunc(members, isSource) {
		return result, errors.New("material restart requires the current source and peers")
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return result, err
	}
	defer func() {
		rootErr, closeErr, canceled := CheckDataRoot(dataDir, root), root.Close(), ctx.Err()
		if rootErr != nil || closeErr != nil || canceled != nil {
			err = errors.Join(err, rootErr, closeErr, canceled)
		}
		if err != nil {
			result = materialmodel.MaterialManifestRecord{}
		}
	}()
	if err := CheckDataRoot(dataDir, root); err != nil {
		return result, err
	}
	revision, current, err := grantFn(ctx)
	if err != nil {
		return result, err
	}
	if revision == 0 {
		return result, errors.New("material restart membership differs from observation")
	}
	if !SameMembersAsideFromRoles(current.Authorized(), initial.Authorized()) || !SameCountedAsideFromRoles(current.Counted(), initial.Counted()) {
		return result, materialMembershipChangedDuring("restart check", sourceID, bundle.PublicURL, current.Authorized())
	}
	phase, err := st.ReadMaintenancePhase(ctx)
	if err != nil {
		return result, err
	}
	if phase.Phase != materialmodel.MaintenanceServing {
		return result, materialmodel.ErrMaintenanceNotServing
	}
	pointer, err := st.MaterialManifestBySource(ctx, int64(sourceID))
	if errors.Is(err, materialmodel.ErrNotFound) {
		return result, ErrSourceUnpublished
	}
	if err != nil {
		return result, err
	}
	if pointer.ClusterID != expected.ClusterID || pointer.SourceKey != sourceKey || !ValidDigest(pointer.Digest) || pointer.Bytes <= 0 || pointer.Bytes > MaxManifestBytes || pointer.RecordedAt.IsZero() {
		return result, errors.New("material restart pointer differs from current source")
	}
	canonical, err := filepath.Abs(dataDir)
	if err != nil {
		return result, err
	}
	receiver, err := NewReceiver(filepath.Join(canonical, "material-replicas"), sourceID)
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
	if err := confirmMaterialMembers(ctx, pointer, sourceID, members, MaterialActionInstalled, func(member materialmodel.ClusterTransportMember) error {
		client, err := MemberMaterialClient(bundle, member.EnrollmentOrigin, member.KeyFingerprint)
		if err != nil {
			return err
		}
		defer client.CloseIdleConnections()
		return CheckRemoteInstalledManifest(ctx, client, member.EnrollmentOrigin, pointer.Digest, sourceID, member.ID)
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
	if errors.Is(err, materialmodel.ErrNotFound) {
		return result, ErrMaterialRestartPointerChanged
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
	membershipChanged := finalRevision != revision || !SameMembersAsideFromRoles(finalGrant.Authorized(), initial.Authorized()) || !SameCountedAsideFromRoles(finalGrant.Counted(), initial.Counted())
	if membershipChanged && localMaterialMemberAbsent(sourceID, bundle.PublicURL, finalGrant.Authorized()) {
		return result, materialMembershipChangedDuring("restart check", sourceID, bundle.PublicURL, finalGrant.Authorized())
	}
	if !SameBootstrapMaterialPointers([]materialmodel.MaterialManifestRecord{pointer}, []materialmodel.MaterialManifestRecord{latest}) {
		return result, ErrMaterialRestartPointerChanged
	}
	if membershipChanged {
		return result, materialMembershipChangedDuring("restart check", sourceID, bundle.PublicURL, finalGrant.Authorized())
	}
	if finalPhase.Phase != materialmodel.MaintenanceServing {
		return result, materialmodel.ErrMaintenanceNotServing
	}
	if finalPhase != phase {
		return result, materialmodel.ErrMaintenancePhaseChanged
	}
	return pointer, nil
}

func checkLocalRestartMaterial(ctx context.Context, dataDir string, st materialmodel.Repo, receiver *Receiver, expected materialmodel.ClusterIdentity, pointer materialmodel.MaterialManifestRecord, stability *ScanStability) error {
	manifestPath := filepath.Join(receiver.root, pointer.Digest[:2], pointer.Digest)
	if err := CheckReceivedMaterialRow(ctx, st, receiver, pointer.Digest, manifestPath); err != nil {
		return err
	}
	raw, err := ReadReceived(ctx, manifestPath, pointer.Digest, pointer.Bytes)
	if err != nil {
		if ctx.Err() == nil {
			ObserveOwnCanonicalReplica(ctx, &OwnCanonicalReplicaIssue{
				Digest:        pointer.Digest,
				Class:         "manifest",
				Path:          "manifest",
				Reason:        classifyCanonicalCopyFailure(manifestPath, pointer.Digest, pointer.Bytes),
				ExpectedBytes: pointer.Bytes,
			})
		}
		return err
	}
	manifest, err := ParseManifest(raw, expected, receiver.memberID, pointer.SourceKey)
	if errors.Is(err, ErrManifestVersion) {
		// Published by an earlier version: nothing to compare until the next
		// full pass publishes again (ADR 0148 decision 2).
		return ErrMaterialInventoryUnpublished
	}
	if err != nil {
		return err
	}
	inventory, err := InspectTrustRootMaterials(ctx, dataDir, st)
	if err != nil {
		return err
	}
	if err := JudgeOwnMaterialAgainstPublication(dataDir, inventory, manifest, raw, receiver.root, expected, receiver.memberID, pointer.SourceKey, stability); err != nil {
		return err
	}
	// The master key and the member identity have no canonical copy (ADR
	// 0148 decision 1); the judge above compared them at their paths.
	copied := CopiedFiles(manifest)
	digests := []string{pointer.Digest}
	for _, file := range copied {
		if file.SHA256 != pointer.Digest {
			digests = append(digests, file.SHA256)
		}
	}
	if err := CheckReceivedMaterialRows(ctx, st, receiver, digests); err != nil {
		return err
	}
	if issue, err := verifyOwnCanonicalReplicaFiles(ctx, receiver.root, manifest); err != nil {
		if issue != nil {
			ObserveOwnCanonicalReplica(ctx, issue)
		}
		return err
	}
	if err := CheckInstalledManifest(ctx, receiver, manifest); err != nil {
		return err
	}
	if err := CheckReceivedMaterialRows(ctx, st, receiver, digests); err != nil {
		return err
	}
	ObserveOwnCanonicalReplica(ctx, nil)
	return nil
}

// CheckOwnPublishedMaterial judges a full pass's scan against the manifest
// this member publishes, as the periodic check does (ADR 0095 decisions 1 to
// 3). The cycle runs it on the passes the periodic check skips (a forced
// installation, a changed membership), so that a difference in this member's
// own material is a verdict there too instead of being republished
// unnoticed. Without a publication of this member, or with one of an
// earlier manifest version, there is nothing to compare.
func CheckOwnPublishedMaterial(ctx context.Context, dataDir string, st materialmodel.Repo, sourceID uint64, sourceKey string, expected materialmodel.ClusterIdentity, inventory MaterialInventory, stability *ScanStability) error {
	pointer, err := st.MaterialManifestBySource(ctx, int64(sourceID))
	if errors.Is(err, materialmodel.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if pointer.ClusterID != expected.ClusterID || pointer.SourceKey != sourceKey || !ValidDigest(pointer.Digest) || pointer.Bytes <= 0 || pointer.Bytes > MaxManifestBytes {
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
	raw, err := ReadReceived(ctx, manifestPath, pointer.Digest, pointer.Bytes)
	if err != nil {
		if ctx.Err() == nil {
			ObserveOwnCanonicalReplica(ctx, &OwnCanonicalReplicaIssue{
				Digest:        pointer.Digest,
				Class:         "manifest",
				Path:          "manifest",
				Reason:        classifyCanonicalCopyFailure(manifestPath, pointer.Digest, pointer.Bytes),
				ExpectedBytes: pointer.Bytes,
			})
		}
		return fmt.Errorf("read own published material manifest: %w", err)
	}
	manifest, err := ParseManifest(raw, expected, sourceID, sourceKey)
	if errors.Is(err, ErrManifestVersion) {
		// Published by an earlier version: nothing to compare; this pass
		// publishes again (ADR 0148 decision 2).
		return nil
	}
	if err != nil {
		return err
	}
	if err := JudgeOwnMaterialAgainstPublication(dataDir, inventory, manifest, raw, replicas, expected, sourceID, sourceKey, stability); err != nil {
		return err
	}
	if issue, err := verifyOwnCanonicalReplicaFiles(ctx, replicas, manifest); err != nil {
		if issue != nil {
			ObserveOwnCanonicalReplica(ctx, issue)
		}
		return err
	}
	ObserveOwnCanonicalReplica(ctx, nil)
	return nil
}
