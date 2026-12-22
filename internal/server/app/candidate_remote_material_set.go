//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"maps"
	"net/http"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// Each invocation proves one peer's bytes for this proof only. All source
// pointers remain required; shared canonical bytes are read once per peer.
func verifyCandidateRemoteMaterialSets(ctx context.Context, client *http.Client, endpoint string, pointers map[uint64]store.MaterialManifestRecord, manifests map[uint64]materials.Manifest, memberID uint64) error {
	return verifyCandidateRemoteMaterialSetsWithProgress(ctx, client, endpoint, pointers, manifests, memberID, nil)
}

func verifyCandidateRemoteMaterialSetsWithProgress(ctx context.Context, client *http.Client, endpoint string, pointers map[uint64]store.MaterialManifestRecord, manifests map[uint64]materials.Manifest, memberID uint64, progress func()) error {
	if len(pointers) == 0 || len(pointers) != len(manifests) {
		return errors.New("remote material sources are incomplete")
	}
	items := make([]materials.BatchItem, 0)
	seen := make(map[string]int64)
	add := func(digest string, size int64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !materials.ValidDigest(digest) || size <= 0 || size > materials.MaxReplicaBytes {
			return errors.New("remote material source has invalid digest or size")
		}
		if prior, exists := seen[digest]; exists {
			if prior != size {
				return errors.New("remote material sources disagree on digest size")
			}
			return nil
		}
		seen[digest] = size
		items = append(items, materials.BatchItem{Digest: digest, Bytes: size})
		return nil
	}
	// Gather before sending so a later source cannot contradict bytes that
	// were already accepted from an earlier batch.
	for _, sourceID := range slices.Sorted(maps.Keys(pointers)) {
		manifest, exists := manifests[sourceID]
		if !exists {
			return errors.New("remote material source manifest is missing")
		}
		pointer := pointers[sourceID]
		if err := add(pointer.Digest, pointer.Bytes); err != nil {
			return err
		}
		// A peer holds no copy of the master key or the member identity
		// (ADR 0148 decision 1).
		for _, file := range materials.CopiedFiles(manifest) {
			if err := add(file.SHA256, file.Bytes); err != nil {
				return err
			}
		}
	}
	return verifyCandidateRemoteMaterialItemsWithProgress(ctx, client, endpoint, items, memberID, progress)
}

func verifyCandidateRemoteMaterialItems(ctx context.Context, client *http.Client, endpoint string, items []materials.BatchItem, memberID uint64) error {
	return verifyCandidateRemoteMaterialItemsWithProgress(ctx, client, endpoint, items, memberID, nil)
}

func verifyCandidateRemoteMaterialItemsWithProgress(ctx context.Context, client *http.Client, endpoint string, items []materials.BatchItem, memberID uint64, progress func()) error {
	batch := make([]materials.BatchItem, 0, materials.MaxBatchCount)
	batchLimit := materials.BatchLegacyCount
	batchBytes := int64(0)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		started := materials.CandidateProofStart(ctx)
		limit, err := materials.VerifyRemoteBatchLimit(ctx, client, endpoint, batch, memberID)
		verified := int64(0)
		if err == nil {
			verified = batchBytes
		}
		materials.CandidateProofObserve(ctx, materials.ProofRemoteBatch, started, verified)
		if err != nil {
			return err
		}
		if progress != nil {
			progress()
		}
		batchLimit = limit
		batch = batch[:0]
		batchBytes = 0
		return nil
	}
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if item.Bytes > materials.MaxBatchBytes {
			if err := flush(); err != nil {
				return err
			}
			if err := materials.VerifyCandidateRemoteReplica(ctx, client, endpoint, item.Digest, item.Bytes, memberID); err != nil {
				return err
			}
			if progress != nil {
				progress()
			}
			continue
		}
		if len(batch) == batchLimit || batchBytes+item.Bytes > materials.MaxBatchBytes {
			if err := flush(); err != nil {
				return err
			}
		}
		batch = append(batch, item)
		batchBytes += item.Bytes
	}
	return flush()
}
