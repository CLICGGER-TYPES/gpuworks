//go:build linux && dqlite

package materials

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// VerifyOwnPublishedCanonicalReplicas checks this member's own published
// manifest and every non-secret trust-root canonical replica it lists at
// runtime, using the proof's digest cache when ctx carries one. When this
// member has not published a manifest yet (or only an earlier manifest version
// awaiting republication), it returns hasOwn=false, err=nil. When a canonical
// copy is missing, not a regular file, or differs in length or SHA-256, it
// returns a structured OwnCanonicalReplicaIssue and a non-nil error so the
// caller treats it as a negative verdict and surfaces the coded finding in
// health. Unanswered database or digest-cache errors return issue=nil with
// the underlying error so callers keep them unanswered.
func VerifyOwnPublishedCanonicalReplicas(ctx context.Context, st materialmodel.Repo, receiver *Receiver, expected materialmodel.ClusterIdentity, memberID uint64, localKey string) (materialmodel.MaterialManifestRecord, bool, *OwnCanonicalReplicaIssue, error) {
	if st == nil || receiver == nil || memberID == 0 {
		return materialmodel.MaterialManifestRecord{}, false, nil, errors.New("own canonical material verification requires a store and receiver")
	}
	pointerStarted := CandidateProofStart(ctx)
	pointer, err := st.MaterialManifestBySource(ctx, int64(memberID))
	CandidateProofObserve(ctx, ProofPointerCheck, pointerStarted, 0)
	if errors.Is(err, materialmodel.ErrNotFound) {
		return materialmodel.MaterialManifestRecord{}, false, nil, nil
	}
	if err != nil {
		return materialmodel.MaterialManifestRecord{}, false, nil, err
	}
	if pointer.ClusterID != expected.ClusterID || pointer.SourceKey != localKey || !ValidDigest(pointer.Digest) || pointer.Bytes <= 0 || pointer.Bytes > MaxManifestBytes {
		return pointer, true, &OwnCanonicalReplicaIssue{
			Digest:        pointer.Digest,
			Class:         "manifest",
			Path:          "manifest",
			Reason:        materialReplicaReasonPointerInvalid,
			ExpectedBytes: pointer.Bytes,
		}, errors.New("own published material manifest pointer differs from current source")
	}
	manifestPath := filepath.Join(receiver.root, pointer.Digest[:2], pointer.Digest)
	if err := CheckReceivedMaterialRow(ctx, st, receiver, pointer.Digest, manifestPath); err != nil {
		if OwnCanonicalErrorUnanswered(ctx, err) {
			return pointer, true, nil, err
		}
		return pointer, true, &OwnCanonicalReplicaIssue{
			Digest:        pointer.Digest,
			Class:         "manifest",
			Path:          "manifest",
			Reason:        MaterialReplicaReasonIndexMismatch,
			ExpectedBytes: pointer.Bytes,
		}, fmt.Errorf("own published material manifest is not indexed locally: %w", err)
	}
	raw, err := ReadReceived(ctx, manifestPath, pointer.Digest, pointer.Bytes)
	if err != nil {
		if ctx.Err() != nil {
			return pointer, true, nil, err
		}
		return pointer, true, &OwnCanonicalReplicaIssue{
			Digest:        pointer.Digest,
			Class:         "manifest",
			Path:          "manifest",
			Reason:        classifyCanonicalCopyFailure(manifestPath, pointer.Digest, pointer.Bytes),
			ExpectedBytes: pointer.Bytes,
		}, fmt.Errorf("own published material manifest differs locally: %w", err)
	}
	manifest, err := ParseManifest(raw, expected, memberID, pointer.SourceKey)
	if errors.Is(err, ErrManifestVersion) {
		// Published by an earlier version: nothing to compare until this
		// member republishes (ADR 0148 decision 2).
		return pointer, false, nil, nil
	}
	if err != nil {
		return pointer, true, &OwnCanonicalReplicaIssue{
			Digest:        pointer.Digest,
			Class:         "manifest",
			Path:          "manifest",
			Reason:        materialReplicaReasonManifestInvalid,
			ExpectedBytes: pointer.Bytes,
		}, err
	}
	copied := CopiedFiles(manifest)
	digests := make([]string, 0, len(copied))
	for _, file := range copied {
		digests = append(digests, file.SHA256)
	}
	if err := CheckReceivedMaterialRows(ctx, st, receiver, digests); err != nil {
		if OwnCanonicalErrorUnanswered(ctx, err) {
			return pointer, true, nil, err
		}
		issue := ownCanonicalIndexIssue(ctx, st, receiver, pointer, copied)
		return pointer, true, &issue, fmt.Errorf("own published material is not indexed locally: %w", err)
	}
	if issue, err := verifyOwnCanonicalReplicaFiles(ctx, receiver.root, manifest); err != nil {
		return pointer, true, issue, err
	}
	// Recheck the index after verifying all bytes (same bracket as received manifests).
	if err := CheckReceivedMaterialRows(ctx, st, receiver, digests); err != nil {
		if OwnCanonicalErrorUnanswered(ctx, err) {
			return pointer, true, nil, err
		}
		issue := ownCanonicalIndexIssue(ctx, st, receiver, pointer, copied)
		return pointer, true, &issue, fmt.Errorf("own published material index changed during verification: %w", err)
	}
	return pointer, true, nil, nil
}

// verifyOwnCanonicalReplicaFiles verifies every copied trust-root file's
// canonical copy under replicas against manifest, using the digest cache when
// ctx carries one.
func verifyOwnCanonicalReplicaFiles(ctx context.Context, replicas string, manifest Manifest) (*OwnCanonicalReplicaIssue, error) {
	for _, file := range CopiedFiles(manifest) {
		path := filepath.Join(replicas, file.SHA256[:2], file.SHA256)
		if err := VerifyReceivedMaterial(ctx, path, file.SHA256, file.Bytes); err != nil {
			if ctx.Err() != nil || DigestNoVerdict(err) {
				return nil, err
			}
			return &OwnCanonicalReplicaIssue{
				Digest:        file.SHA256,
				Class:         string(file.Class),
				Path:          file.Path,
				Reason:        classifyCanonicalCopyFailure(path, file.SHA256, file.Bytes),
				ExpectedBytes: file.Bytes,
			}, fmt.Errorf("own %s material canonical copy differs locally: %w", file.Class, err)
		}
	}
	return nil, nil
}

func OwnCanonicalErrorUnanswered(ctx context.Context, err error) bool {
	return ctx.Err() != nil || ProofClusterLost(err) || materialmodel.ProofReadUnanswered.Unanswered(err) || ProofDatabaseUnanswered(err) || DigestNoVerdict(err)
}

func ownCanonicalIndexIssue(ctx context.Context, st materialmodel.Repo, receiver *Receiver, pointer materialmodel.MaterialManifestRecord, copied []ManifestFile) OwnCanonicalReplicaIssue {
	for _, file := range copied {
		path := filepath.Join(receiver.root, file.SHA256[:2], file.SHA256)
		if err := CheckReceivedMaterialRow(ctx, st, receiver, file.SHA256, path); err != nil {
			if OwnCanonicalErrorUnanswered(ctx, err) {
				break
			}
			return OwnCanonicalReplicaIssue{
				Digest:        file.SHA256,
				Class:         string(file.Class),
				Path:          file.Path,
				Reason:        MaterialReplicaReasonIndexMismatch,
				ExpectedBytes: file.Bytes,
			}
		}
	}
	if len(copied) > 0 {
		first := copied[0]
		return OwnCanonicalReplicaIssue{
			Digest:        first.SHA256,
			Class:         string(first.Class),
			Path:          first.Path,
			Reason:        MaterialReplicaReasonIndexMismatch,
			ExpectedBytes: first.Bytes,
		}
	}
	return OwnCanonicalReplicaIssue{
		Digest:        pointer.Digest,
		Class:         "manifest",
		Path:          "manifest",
		Reason:        MaterialReplicaReasonIndexMismatch,
		ExpectedBytes: pointer.Bytes,
	}
}
