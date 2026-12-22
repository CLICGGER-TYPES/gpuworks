//go:build linux && dqlite

package materials

import (
	"context"
	"path/filepath"
	"time"

	"gpuworks.ai/gpuworks/internal/server/batch"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// TakeOverBatchFiles gives the batch files on this member's disk whose rows
// have no digest yet (written before the cluster recorded digests) their
// digest, once a majority of the members holds their bytes (ADR 0120
// decision 1, existing rows).
func (s *Service) TakeOverBatchFiles(ctx context.Context, bundle *Bundle) {
	if s.BatchTakenOver.Load() {
		return
	}
	dir := filepath.Join(s.Host.DataDir, BatchFileDirectory)
	ids, err := batch.LocalFileIDs(dir)
	repo := s.repo()
	if err == nil && len(ids) > 0 {
		if repo == nil {
			err = errNoRepo
		} else {
			ids, err = repo.BatchFilesWithoutDigest(ctx, ids)
		}
	}
	if err != nil {
		if ctx.Err() == nil && s.Host.Log != nil {
			s.Host.Log.WarnContext(ctx, "batch files written before digests were recorded could not be listed", "err", err)
		}
		return
	}
	left := 0
	until := time.Now().Add(batchTakeOverSlice)
	for i, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if time.Now().After(until) {
			left += len(ids) - i
			break
		}
		if !s.takeOverBatchFile(ctx, repo, bundle, dir, id) {
			left++
		}
	}
	if left == 0 {
		s.BatchTakenOver.Store(true)
		return
	}
	if s.Host.Log != nil {
		s.Host.Log.WarnContext(ctx, "batch files written before digests were recorded are not all taken over; trying again", "left", left, "of", len(ids))
	}
}

const batchTakeOverSlice = 20 * time.Second

func (s *Service) takeOverBatchFile(ctx context.Context, repo materialmodel.Repo, bundle *Bundle, dir, id string) bool {
	digest, size, err := batch.LocalFileDigest(dir, id)
	if err != nil {
		if s.Host.Log != nil {
			s.Host.Log.WarnContext(ctx, "batch file could not be read for its digest", "file", id, "err", err)
		}
		return false
	}
	if size == 0 {
		return true
	}
	hold, cancel := context.WithTimeout(ctx, batch.HoldBudget(size))
	defer cancel()
	mats := memberdata.NewMaterials(ClusterMaterialHolder{S: s, Bundle: bundle})
	if _, err := mats.Put(hold, memberdata.ClassBatchFile, memberdata.Content{Path: filepath.Join(dir, id), SHA256: digest, Size: size}); err != nil {
		if ctx.Err() == nil && s.Host.Log != nil {
			s.Host.Log.WarnContext(ctx, "batch file did not reach a majority of the members", "file", id, "err", err)
		}
		return false
	}
	won, err := repo.TakeOverBatchFileDigest(ctx, id, digest)
	if err != nil {
		if s.Host.Log != nil {
			s.Host.Log.WarnContext(ctx, "batch file digest could not be recorded", "file", id, "err", err)
		}
		return false
	}
	if won && s.Host.Log != nil {
		s.Host.Log.InfoContext(ctx, "batch file written before digests were recorded is taken over", "file", id, "digest", digest, "bytes", size)
	}
	return true
}
