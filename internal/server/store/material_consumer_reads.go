package store

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// The readers below list the rows whose files a cluster member must hold.
// They select only the columns that name those files.

// OfflineImageBlobRows returns images that carry an offline blob, read in
// bounded indexed keyset pages.
func (s *Store) OfflineImageBlobRows(ctx context.Context) ([]Image, error) {
	paged, _, err := s.OfflineImageBlobRowsSince(ctx, MaterialTableWatermark{})
	if err != nil {
		return nil, err
	}
	rows := make([]Image, len(paged))
	for i, r := range paged {
		rows[i] = Image{ID: r.ID, OfflineBlobPath: r.OfflineBlobPath, OfflineBlobSHA256: r.OfflineBlobSHA256, OfflineBlobBytes: r.OfflineBlobBytes}
	}
	return rows, nil
}

// BenchmarkTokenizerRows returns benchmark runs of every tenant that name a
// tokenizer, with where their load comes from: whether the reference is a
// file the server keeps is for the caller to decide. A member holds every
// tenant's files.
func (s *Store) BenchmarkTokenizerRows(ctx context.Context) ([]BenchmarkRun, error) {
	paged, _, err := s.BenchmarkTokenizerRowsSince(ctx, MaterialTableWatermark{})
	if err != nil {
		return nil, err
	}
	rows := make([]BenchmarkRun, len(paged))
	for i, r := range paged {
		rows[i] = BenchmarkRun{ID: r.ID, LoadOrigin: r.LoadOrigin, TokenizerRef: r.TokenizerRef}
	}
	return rows, nil
}

// BenchmarkDetailRows returns benchmark points of every tenant that name a
// detail file, with the run and sequence number the reference binds to.
func (s *Store) BenchmarkDetailRows(ctx context.Context) ([]BenchmarkPoint, error) {
	paged, _, err := s.BenchmarkDetailRowsSince(ctx, MaterialTableWatermark{})
	if err != nil {
		return nil, err
	}
	rows := make([]BenchmarkPoint, len(paged))
	for i, r := range paged {
		rows[i] = BenchmarkPoint{ID: r.ID, RunID: r.RunID, Seq: r.Seq, DetailPath: r.DetailPath}
	}
	return rows, nil
}

// ModelLogoRows returns models that name a logo file.
func (s *Store) ModelLogoRows(ctx context.Context) ([]Model, error) {
	paged, _, err := s.ModelLogoRowsSince(ctx, MaterialTableWatermark{})
	if err != nil {
		return nil, err
	}
	rows := make([]Model, len(paged))
	for i, r := range paged {
		rows[i] = Model{ID: r.ID, LogoPath: r.LogoPath}
	}
	return rows, nil
}

// BatchResultSegmentRows returns all replicated partial-result segments of
// running batches across every tenant (ADR 0120 decision 1.4), read in bounded
// keyset pages by primary key (batch_id, seq). FinishBatch deletes a batch's
// segments when it ends.
func (s *Store) BatchResultSegmentRows(ctx context.Context) ([]BatchResultSegment, error) {
	paged, _, _, err := s.BatchResultSegmentRowsSince(ctx, MaterialBatchWatermark{})
	if err != nil {
		return nil, err
	}
	rows := make([]BatchResultSegment, len(paged))
	for i, r := range paged {
		rows[i] = BatchResultSegment{BatchID: r.BatchID, Seq: r.Seq, SHA256: r.SHA256, Bytes: r.Bytes}
	}
	return rows, nil
}

// CountMaterialReplicas counts the receipts one member holds for a digest.
func (s *Store) CountMaterialReplicas(ctx context.Context, digest string, memberID int64) (int64, error) {
	var n int64
	err := s.db.WithContext(ctx).Model(&MaterialReplica{}).Where("digest = ? AND member_id = ?", digest, memberID).Count(&n).Error
	return n, err
}

// MaterialReplicaByDigest returns one member's receipt for a digest.
// A missing row is gorm.ErrRecordNotFound.
func (s *Store) MaterialReplicaByDigest(ctx context.Context, digest string, memberID int64) (MaterialReplica, error) {
	var row MaterialReplica
	err := s.db.WithContext(ctx).Where("digest = ? AND member_id = ?", digest, memberID).First(&row).Error
	return row, err
}

// MaterialReplicasByDigests returns one member's receipts among digests.
func (s *Store) MaterialReplicasByDigests(ctx context.Context, memberID int64, digests []string) ([]MaterialReplica, error) {
	var rows []MaterialReplica
	err := s.db.WithContext(ctx).Where("member_id = ? AND digest IN ?", memberID, digests).Find(&rows).Error
	return rows, err
}

// AdmittedMaterialManifests returns the pointers published by members whose
// admission to the cluster has not been revoked.
func (s *Store) AdmittedMaterialManifests(ctx context.Context, clusterID string) ([]MaterialManifestRecord, error) {
	var rows []MaterialManifestRecord
	err := s.db.WithContext(ctx).
		Joins("JOIN cluster_admissions ON cluster_admissions.key_fingerprint = material_manifest_records.source_key AND cluster_admissions.revoked_at IS NULL").
		Where("material_manifest_records.cluster_id = ?", clusterID).
		Find(&rows).Error
	return rows, err
}

// ClusterMaterialManifests returns every published manifest pointer of
// clusterID, including sources whose admission was revoked. Holders use it
// only to discover secret digests that must never be kept or served; revoked
// sources' manifests and entries are never served (ADR 0148 decisions 1 and 4).
func (s *Store) ClusterMaterialManifests(ctx context.Context, clusterID string) ([]MaterialManifestRecord, error) {
	var rows []MaterialManifestRecord
	err := s.db.WithContext(ctx).
		Where("cluster_id = ?", clusterID).
		Find(&rows).Error
	return rows, err
}

// LegacyNonCanonicalMaterialReplicas lists material_replicas rows whose path
// does not lie under a material-replicas/ canonical copy directory. Startup
// cleanup inspects these rows to identify and purge legacy peer-private index
// entries even when no parseable manifest labels them (ADR 0148 decision 4).
func (s *Store) LegacyNonCanonicalMaterialReplicas(ctx context.Context) ([]MaterialReplica, error) {
	var rows []MaterialReplica
	err := s.db.WithContext(ctx).
		Where("path NOT LIKE ?", "%/material-replicas/%").
		Find(&rows).Error
	return rows, err
}

// AnyMaterialReplicasForDigests reports whether any member holds a
// material_replicas row for any digest in digests.
func (s *Store) AnyMaterialReplicasForDigests(ctx context.Context, digests []string) (bool, error) {
	if len(digests) == 0 {
		return false, nil
	}
	for start := 0; start < len(digests); start += materialForgetBatch {
		chunk := digests[start:min(start+materialForgetBatch, len(digests))]
		var n int64
		if err := s.db.WithContext(ctx).Model(&MaterialReplica{}).Where("digest IN ?", chunk).Limit(1).Count(&n).Error; err != nil {
			return false, err
		}
		if n > 0 {
			return true, nil
		}
	}
	return false, nil
}

// MaterialHolder is one member that may hold the bytes of one digest.
type MaterialHolder = materialmodel.MaterialHolder

// MaterialHoldersWithPrefix lists, for every digest that starts with
// prefix, the members that may hold its bytes: those with a receipt for it
// (another member sent it to them) and those that indexed it as a local
// replica (they received or wrote it themselves). The list is ordered by
// digest, then member, without repeats. Either row is only a hint: receipts
// are never deleted and a member may have removed the bytes since, so a
// reader asks the member and checks the bytes before it counts on them (ADR
// 0120 decision 1.3). prefix is lowercase hex, which a digest is; both
// reads are ranges on the tables' digest-leading primary keys.
func (s *Store) MaterialHoldersWithPrefix(ctx context.Context, prefix string) ([]MaterialHolder, error) {
	if prefix == "" || len(prefix) > 64 || strings.Trim(prefix, "0123456789abcdef") != "" {
		return nil, errors.New("material holder lookup requires a lowercase hex digest prefix")
	}
	// Every digest with the prefix sorts in [prefix, prefix+"g"): "g" is
	// above every hex digit.
	upper := prefix + "g"
	// Member IDs are stored as the signed bit pattern of the uint64.
	type row struct {
		Digest   string
		MemberID int64
	}
	var receipts, replicas []row
	if err := s.db.WithContext(ctx).Model(&MaterialRemoteReceipt{}).Select("digest", "member_id").Where("digest >= ? AND digest < ?", prefix, upper).Scan(&receipts).Error; err != nil {
		return nil, err
	}
	if err := s.db.WithContext(ctx).Model(&MaterialReplica{}).Select("digest", "member_id").Where("digest >= ? AND digest < ?", prefix, upper).Scan(&replicas).Error; err != nil {
		return nil, err
	}
	holders := make([]MaterialHolder, 0, len(receipts)+len(replicas))
	for _, r := range append(receipts, replicas...) {
		holders = append(holders, MaterialHolder{Digest: r.Digest, MemberID: uint64(r.MemberID)})
	}
	slices.SortFunc(holders, func(a, b MaterialHolder) int {
		if c := strings.Compare(a.Digest, b.Digest); c != 0 {
			return c
		}
		return cmp.Compare(a.MemberID, b.MemberID)
	})
	return slices.Compact(holders), nil
}
