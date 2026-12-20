//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// verifyOwnPublishedCanonicalReplicas checks this member's own published
// manifest and every non-secret trust-root canonical replica it lists at
// runtime, using the proof's digest cache when ctx carries one. When this
// member has not published a manifest yet (or only an earlier manifest version
// awaiting republication), it returns hasOwn=false, err=nil. When a canonical
// copy is missing, not a regular file, or differs in length or SHA-256, it
// returns a structured ownCanonicalReplicaIssue and a non-nil error so the
// caller treats it as a negative verdict and surfaces the coded finding in
// health. Unanswered database or digest-cache errors return issue=nil with
// the underlying error so callers keep them unanswered.
func verifyOwnPublishedCanonicalReplicas(ctx context.Context, st *store.Store, receiver *materialReceiver, expected store.ClusterIdentity, memberID uint64, localKey string) (store.MaterialManifestRecord, bool, *ownCanonicalReplicaIssue, error) {
	if st == nil || receiver == nil || memberID == 0 {
		return store.MaterialManifestRecord{}, false, nil, errors.New("own canonical material verification requires a store and receiver")
	}
	pointerStarted := candidateProofStart(ctx)
	pointer, err := st.MaterialManifestBySource(ctx, int64(memberID))
	candidateProofObserve(ctx, proofPointerCheck, pointerStarted, 0)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return store.MaterialManifestRecord{}, false, nil, nil
	}
	if err != nil {
		return store.MaterialManifestRecord{}, false, nil, err
	}
	if pointer.ClusterID != expected.ClusterID || pointer.SourceKey != localKey || !validMaterialDigest(pointer.Digest) || pointer.Bytes <= 0 || pointer.Bytes > maxMaterialManifestBytes {
		return pointer, true, &ownCanonicalReplicaIssue{
			Digest:        pointer.Digest,
			Class:         "manifest",
			Path:          "manifest",
			Reason:        materialReplicaReasonPointerInvalid,
			ExpectedBytes: pointer.Bytes,
		}, errors.New("own published material manifest pointer differs from current source")
	}
	manifestPath := filepath.Join(receiver.root, pointer.Digest[:2], pointer.Digest)
	if err := checkReceivedMaterialRow(ctx, st, receiver, pointer.Digest, manifestPath); err != nil {
		if ownCanonicalErrorUnanswered(ctx, err) {
			return pointer, true, nil, err
		}
		return pointer, true, &ownCanonicalReplicaIssue{
			Digest:        pointer.Digest,
			Class:         "manifest",
			Path:          "manifest",
			Reason:        materialReplicaReasonIndexMismatch,
			ExpectedBytes: pointer.Bytes,
		}, fmt.Errorf("own published material manifest is not indexed locally: %w", err)
	}
	raw, err := readReceivedMaterial(ctx, manifestPath, pointer.Digest, pointer.Bytes)
	if err != nil {
		if ctx.Err() != nil {
			return pointer, true, nil, err
		}
		return pointer, true, &ownCanonicalReplicaIssue{
			Digest:        pointer.Digest,
			Class:         "manifest",
			Path:          "manifest",
			Reason:        classifyCanonicalCopyFailure(manifestPath, pointer.Digest, pointer.Bytes),
			ExpectedBytes: pointer.Bytes,
		}, fmt.Errorf("own published material manifest differs locally: %w", err)
	}
	manifest, err := parseMaterialManifest(raw, expected, memberID, pointer.SourceKey)
	if errors.Is(err, errMaterialManifestVersion) {
		// Published by an earlier version: nothing to compare until this
		// member republishes (ADR 0148 decision 2).
		return pointer, false, nil, nil
	}
	if err != nil {
		return pointer, true, &ownCanonicalReplicaIssue{
			Digest:        pointer.Digest,
			Class:         "manifest",
			Path:          "manifest",
			Reason:        materialReplicaReasonManifestInvalid,
			ExpectedBytes: pointer.Bytes,
		}, err
	}
	copied := copiedMaterialFiles(manifest)
	digests := make([]string, 0, len(copied))
	for _, file := range copied {
		digests = append(digests, file.SHA256)
	}
	if err := checkReceivedMaterialRows(ctx, st, receiver, digests); err != nil {
		if ownCanonicalErrorUnanswered(ctx, err) {
			return pointer, true, nil, err
		}
		issue := ownCanonicalIndexIssue(ctx, st, receiver, pointer, copied)
		return pointer, true, &issue, fmt.Errorf("own published material is not indexed locally: %w", err)
	}
	if issue, err := verifyOwnCanonicalReplicaFiles(ctx, receiver.root, manifest); err != nil {
		return pointer, true, issue, err
	}
	// Recheck the index after verifying all bytes (same bracket as received manifests).
	if err := checkReceivedMaterialRows(ctx, st, receiver, digests); err != nil {
		if ownCanonicalErrorUnanswered(ctx, err) {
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
func verifyOwnCanonicalReplicaFiles(ctx context.Context, replicas string, manifest materialManifest) (*ownCanonicalReplicaIssue, error) {
	for _, file := range copiedMaterialFiles(manifest) {
		path := filepath.Join(replicas, file.SHA256[:2], file.SHA256)
		if err := verifyReceivedMaterial(ctx, path, file.SHA256, file.Bytes); err != nil {
			if ctx.Err() != nil || materialDigestNoVerdict(err) {
				return nil, err
			}
			return &ownCanonicalReplicaIssue{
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

func ownCanonicalErrorUnanswered(ctx context.Context, err error) bool {
	return ctx.Err() != nil || proofClusterLost(err) || store.ProofReadUnanswered.Unanswered(err) || proofDatabaseUnanswered(err) || materialDigestNoVerdict(err)
}

func ownCanonicalIndexIssue(ctx context.Context, st *store.Store, receiver *materialReceiver, pointer store.MaterialManifestRecord, copied []materialManifestFile) ownCanonicalReplicaIssue {
	for _, file := range copied {
		path := filepath.Join(receiver.root, file.SHA256[:2], file.SHA256)
		if err := checkReceivedMaterialRow(ctx, st, receiver, file.SHA256, path); err != nil {
			if ownCanonicalErrorUnanswered(ctx, err) {
				break
			}
			return ownCanonicalReplicaIssue{
				Digest:        file.SHA256,
				Class:         string(file.Class),
				Path:          file.Path,
				Reason:        materialReplicaReasonIndexMismatch,
				ExpectedBytes: file.Bytes,
			}
		}
	}
	if len(copied) > 0 {
		first := copied[0]
		return ownCanonicalReplicaIssue{
			Digest:        first.SHA256,
			Class:         string(first.Class),
			Path:          first.Path,
			Reason:        materialReplicaReasonIndexMismatch,
			ExpectedBytes: first.Bytes,
		}
	}
	return ownCanonicalReplicaIssue{
		Digest:        pointer.Digest,
		Class:         "manifest",
		Path:          "manifest",
		Reason:        materialReplicaReasonIndexMismatch,
		ExpectedBytes: pointer.Bytes,
	}
}
