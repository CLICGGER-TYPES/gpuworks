package store

import (
	"context"
	"errors"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// BatchFileDigest names the bytes of one batch file by content.
type BatchFileDigest = materialmodel.BatchFileDigest

// BatchFileDigestsAcrossTenants lists every batch file whose digest is
// recorded, for a control-plane member's material pass: the batch files are
// material it lists, or records as pending when it has not received them
// (ADR 0120 decision 1.2). Only the three columns are read, in bounded indexed
// keyset pages.
func (s *Store) BatchFileDigestsAcrossTenants(ctx context.Context) ([]BatchFileDigest, error) {
	paged, _, _, err := s.BatchFileRowsSince(ctx, MaterialBatchWatermark{})
	if err != nil {
		return nil, err
	}
	rows := make([]BatchFileDigest, len(paged))
	for i, r := range paged {
		rows[i] = BatchFileDigest{ID: r.ID, SHA256: r.SHA256, Bytes: r.Bytes}
	}
	return rows, nil
}

// batchFileTakeOverChunk bounds the ids of one lookup of files without a
// digest.
const batchFileTakeOverChunk = 500

// BatchFilesWithoutDigest answers which of ids name a batch file whose
// digest is not recorded yet: a file written before the digest existed,
// which the member holding its bytes takes over (ADR 0120 decision 1, the
// existing rows). The ids are the files on that member's disk, so the read
// is bounded by them, by primary key.
func (s *Store) BatchFilesWithoutDigest(ctx context.Context, ids []string) ([]string, error) {
	var out []string
	for start := 0; start < len(ids); start += batchFileTakeOverChunk {
		chunk := ids[start:min(start+batchFileTakeOverChunk, len(ids))]
		var found []string
		if err := acrossTenants(s.reader().WithContext(ctx)).db.Model(&BatchFile{}).Where("id IN ? AND sha256 = ''", chunk).Order("id").Pluck("id", &found).Error; err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}

// TakeOverBatchFileDigest records digest for the batch file id when none is
// recorded yet, and reports whether this write recorded it. Several members
// may hold the same file's bytes; the condition lets only one of them win,
// and the others leave their copies to the receipts (ADR 0120 decision 1).
func (s *Store) TakeOverBatchFileDigest(ctx context.Context, id, digest string) (bool, error) {
	if id == "" || !materialDigest(digest) {
		return false, errors.New("a batch file digest needs a file and a SHA-256")
	}
	res := acrossTenants(s.db.WithContext(ctx)).db.Model(&BatchFile{}).Where("id = ? AND sha256 = ''", id).Update("sha256", digest)
	return res.RowsAffected == 1, res.Error
}
