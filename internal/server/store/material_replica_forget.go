package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"

	"gorm.io/gorm"
)

// materialForgetBatch is the most digests one statement of
// ForgetLocalMaterialCopies names.
const materialForgetBatch = 500

// ForgetLocalMaterialCopies deletes memberID's index rows of its canonical
// copies of digests, before the member removes those copies (ADR 0148
// decision 1): only rows whose path is the copy's place under a
// material-replicas directory, so a row that names the bytes elsewhere stays.
// All the rows go in one serving-phase transaction; a digest without such a
// row is not an error.
func (s *Store) ForgetLocalMaterialCopies(ctx context.Context, memberID uint64, digests []string) error {
	if memberID == 0 {
		return errors.New("forgetting material copies requires a member")
	}
	for _, digest := range digests {
		if !materialDigest(digest) {
			return errors.New("forgetting material copies requires digests")
		}
	}
	if len(digests) == 0 {
		return nil
	}
	digests = slices.Sorted(slices.Values(digests))
	digests = slices.Compact(digests)
	return s.servingClusterWriteTransaction(ctx, func(tx *gorm.DB) error {
		for start := 0; start < len(digests); start += materialForgetBatch {
			chunk := digests[start:min(start+materialForgetBatch, len(digests))]
			var rows []MaterialReplica
			if err := tx.Where("member_id = ? AND digest IN ?", int64(memberID), chunk).Find(&rows).Error; err != nil {
				return err
			}
			var forget []string
			for _, row := range rows {
				if materialCopyPath(row.Path, row.Digest) {
					forget = append(forget, row.Digest)
				}
			}
			if len(forget) == 0 {
				continue
			}
			if err := tx.Where("member_id = ? AND digest IN ?", int64(memberID), forget).Delete(&MaterialReplica{}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// materialCopyPath answers whether path is the canonical copy of digest:
// material-replicas/<first two hex digits>/<digest>.
func materialCopyPath(path, digest string) bool {
	prefix := filepath.Dir(path)
	return filepath.Base(path) == digest && filepath.Base(prefix) == digest[:2] && filepath.Base(filepath.Dir(prefix)) == "material-replicas"
}

// ForgetSecretMaterialReplicas removes every material_replicas index row
// naming any secret digest in secretDigests (across all members, including
// revoked members, since no member may retain a replica index entry for a
// master key or member identity under ADR 0148 decisions 1 and 4) as well as
// any legacy peer-private path rows in legacyRows. All deletions commit in one
// serving-phase transaction.
func (s *Store) ForgetSecretMaterialReplicas(ctx context.Context, secretDigests []string, legacyRows []MaterialReplica) error {
	for _, digest := range secretDigests {
		if !materialDigest(digest) {
			return errors.New("forgetting secret material replicas requires digests")
		}
	}
	if len(secretDigests) == 0 && len(legacyRows) == 0 {
		return nil
	}
	secretDigests = slices.Sorted(slices.Values(secretDigests))
	secretDigests = slices.Compact(secretDigests)
	return s.servingClusterWriteTransaction(ctx, func(tx *gorm.DB) error {
		for start := 0; start < len(secretDigests); start += materialForgetBatch {
			chunk := secretDigests[start:min(start+materialForgetBatch, len(secretDigests))]
			if err := tx.Where("digest IN ?", chunk).Delete(&MaterialReplica{}).Error; err != nil {
				return err
			}
		}
		for _, row := range legacyRows {
			if err := tx.Where("digest = ? AND member_id = ?", row.Digest, row.MemberID).Delete(&MaterialReplica{}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}
