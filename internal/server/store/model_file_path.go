package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	sqlite "github.com/glebarez/go-sqlite"
	"gorm.io/gorm"
	sqlite3 "modernc.org/sqlite/lib"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
)

// EnsureModelAcquisition creates the initial automatic acquisition only when
// absent. A concurrent API request may already own a transfer by the time a
// deployment's earlier source snapshot reaches this transaction.
func (s *Store) EnsureModelAcquisition(ref FileRef, path string, deploymentID uint) (*ModelFile, error) {
	ref = s.resolveRef(ref)
	release, guardErr := s.modelFiles.acquire(ref, false)
	if guardErr != nil {
		return nil, guardErr
	}
	defer release()
	var row ModelFile
	created := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		err := refQuery(tx, ref).First(&row).Error
		if err == nil {
			if row.State == proto.MFDeleting {
				return ErrCacheDeletionPending
			}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		path, err = localModelTransferPath(tx, ref, path)
		if err != nil {
			return err
		}
		if err := sharedModelPathConflict(tx, ref, path); err != nil {
			return err
		}
		if err := checkNodeRowAllowed(tx, ref); err != nil {
			return err
		}
		if ref.NodeID != 0 && path != "" {
			if err := checkNodeDirectoryOverlap(tx, ref, path, 0); err != nil {
				return err
			}
		}
		row = ModelFile{ModelID: ref.ModelID, StorageID: ref.StorageID, NodeID: ref.NodeID,
			Path: path, State: proto.MFPending, Acquisition: proto.ModelAcquireAuto, DownloadDeploymentID: deploymentID}
		if err := tx.Create(&row).Error; err != nil {
			return modelFilePathWriteError(tx, ref, path, err)
		}
		created = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if created {
		s.publishModelFile(row.ID, "created")
	}
	return &row, nil
}

// localModelTransferPath keeps automatically written copies of different
// model identities apart without moving existing default directories. Agent
// reports turn relative paths into absolute ones, so compare their relative
// suffix too; another storage or node remains a different location.
func localModelTransferPath(db *gorm.DB, ref FileRef, requested string) (string, error) {
	if ref.NodeID == 0 || requested == "" {
		return requested, nil
	}
	var rows []ModelFile
	if err := db.Select("model_id", "path").Where("storage_id = ? AND node_id = ?", ref.StorageID, ref.NodeID).Find(&rows).Error; err != nil {
		return "", err
	}
	suffix := fmt.Sprintf("-model-%d", ref.ModelID)
	fallback := requested
	if !strings.HasSuffix(requested, suffix) {
		fallback += suffix
	}
	chosen := requested
	for _, row := range rows {
		if row.ModelID == ref.ModelID && sameLocalModelPath(row.Path, fallback) {
			chosen = fallback // Keep the allocated directory even after its old neighbour is deleted.
		}
	}
	owner := func(target string) *ModelFile {
		for i := range rows {
			if rows[i].ModelID != ref.ModelID && sameLocalModelPath(rows[i].Path, target) {
				return &rows[i]
			}
		}
		return nil
	}
	if chosen == requested && owner(requested) == nil {
		return requested, nil
	}
	if occupied := owner(fallback); occupied != nil {
		return "", &ModelFilePathOccupiedError{StorageID: ref.StorageID, Path: fallback, ModelID: occupied.ModelID}
	}
	return fallback, nil
}

func sameLocalModelPath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if a == b {
		return true
	}
	if filepath.IsAbs(a) && !filepath.IsAbs(b) {
		return strings.HasSuffix(a, string(filepath.Separator)+b)
	}
	if filepath.IsAbs(b) && !filepath.IsAbs(a) {
		return strings.HasSuffix(b, string(filepath.Separator)+a)
	}
	return false
}

type ModelFilePathOccupiedError struct {
	StorageID uint
	Path      string
	ModelID   uint
}

func (e *ModelFilePathOccupiedError) Error() string {
	return fmt.Sprintf("storage %d path %q is occupied by model %d", e.StorageID, e.Path, e.ModelID)
}

func sharedModelPathConflict(db *gorm.DB, ref FileRef, path string) error {
	if ref.NodeID != 0 {
		// A lost shared-removal acknowledgement also outlives the in-memory
		// reservation. Do not repopulate this model's caches on a retry.
		return checkNoCacheDeletion(db.Where("storage_id = ? AND model_id = ? AND node_id = 0", ref.StorageID, ref.ModelID))
	}
	var owner ModelFile
	err := db.Select("model_id").Where("storage_id = ? AND node_id = 0 AND path = ? AND model_id <> ?", ref.StorageID, path, ref.ModelID).First(&owner).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return &ModelFilePathOccupiedError{StorageID: ref.StorageID, Path: path, ModelID: owner.ModelID}
}

func modelFilePathWriteError(db *gorm.DB, ref FileRef, path string, err error) error {
	var constraint *sqlite.Error
	if errors.As(err, &constraint) && constraint.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE {
		var occupied *ModelFilePathOccupiedError
		if conflict := sharedModelPathConflict(db, ref, path); errors.As(conflict, &occupied) {
			return occupied
		}
	}
	return err
}

// PrepareModelDownload resets a row to a pending public download. Every
// preparation is a new transfer: its TransferID travels in the task and comes
// back on each status the agent reports, so UpdateModelFileStatus can drop the
// reports of a download an earlier preparation left running. An agent that
// predates download IDs reports none; those reports are still accepted.
func (s *Store) PrepareModelDownload(ref FileRef, path string) (*ModelFile, error) {
	return s.prepareModelFile(ref, path, transferReset(path, proto.MFPending, proto.ModelAcquireDownload, map[string]any{
		"revision": "", "transfer_id": auth.NewUUID(), "download_deployment_id": 0,
	}))
}

// PrepareModelPeerSync resets a row to a pending peer transfer.
func (s *Store) PrepareModelPeerSync(ref FileRef, path string) (*ModelFile, error) {
	return s.prepareModelFile(ref, path, transferReset(path, proto.MFPending, proto.ModelAcquireAuto, map[string]any{
		"rate_limit": 0,
	}))
}

// PrepareModelCopy resets a row to a pending same-node copy. A rate limit
// belongs to the copy that asked for it, so a new copy starts unlimited and
// the caller sets its own (SetModelCopyRate); a retry keeps the copy's limit.
func (s *Store) PrepareModelCopy(ref FileRef, path string) (*ModelFile, error) {
	return s.prepareModelFile(ref, path, transferReset(path, proto.MFPending, proto.ModelAcquireCopy, map[string]any{"transfer_id": auth.NewUUID(), "rate_limit": 0}))
}

// RegisterModelFile records files that are already on disk.
func (s *Store) RegisterModelFile(ref FileRef, path string, sizeBytes int64) (*ModelFile, error) {
	mf, err := s.prepareModelFile(ref, path, transferReset(path, proto.MFRegistered, proto.ModelAcquireRegistered, map[string]any{
		"size_bytes": sizeBytes, "downloaded": sizeBytes,
	}))
	return mf, err
}

func (s *Store) prepareModelFile(ref FileRef, path string, updates map[string]any) (*ModelFile, error) {
	ref = s.resolveRef(ref)
	release, guardErr := s.modelFiles.acquire(ref, false)
	if guardErr != nil {
		return nil, guardErr
	}
	defer release()
	var mf *ModelFile
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if updates["acquisition"] != proto.ModelAcquireRegistered {
			var err error
			path, err = localModelTransferPath(tx, ref, path)
			if err != nil {
				return err
			}
			updates["path"] = path
		}
		if err := sharedModelPathConflict(tx, ref, path); err != nil {
			return err
		}
		if err := checkNodeRowAllowed(tx, ref); err != nil {
			return err
		}
		var err error
		mf, err = ensureModelFile(tx, ref, path)
		if err != nil {
			return modelFilePathWriteError(tx, ref, path, err)
		}
		if ref.NodeID != 0 && path != "" {
			if err := checkNodeDirectoryOverlap(tx, ref, path, mf.ID); err != nil {
				return err
			}
		}
		res := tx.Model(&ModelFile{}).Where("id = ? AND state <> ?", mf.ID, proto.MFDeleting).Updates(updates)
		if res.Error != nil {
			return modelFilePathWriteError(tx, ref, path, res.Error)
		}
		if res.RowsAffected == 0 {
			return ErrCacheDeletionPending
		}
		return tx.First(mf, mf.ID).Error
	})
	if err != nil {
		return nil, err
	}
	s.publishModelFile(mf.ID, mf.State)
	return mf, nil
}

func ensureModelFile(db *gorm.DB, ref FileRef, path string) (*ModelFile, error) {
	var mf ModelFile
	err := refQuery(db, ref).First(&mf).Error
	if err == nil {
		return &mf, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	mf = ModelFile{ModelID: ref.ModelID, StorageID: ref.StorageID, NodeID: ref.NodeID, Path: path}
	if err := db.Create(&mf).Error; err != nil {
		return nil, err
	}
	return &mf, nil
}
