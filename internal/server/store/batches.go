package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"
)

// Errors of the batch tables.
var (
	// ErrBatchFileInUse: a batch that has not finished still reads the file.
	ErrBatchFileInUse = errors.New("a batch that has not finished uses the file")
	// ErrBatchTerminal: the batch has finished, so the change is refused.
	ErrBatchTerminal = errors.New("the batch has finished")
	// ErrBatchSegmentConflict: another leader already recorded a different
	// partial-result segment at the same index.
	ErrBatchSegmentConflict = errors.New("a different batch result segment was already recorded at this index")
)

// BatchOwnerFilter narrows a tenant's listing to a user, and to its original
// API key for historical rows of user zero. An empty filter lists every row
// of the tenant (the console's administrators).
type BatchOwnerFilter struct {
	UserID   *uint
	APIKeyID *uint
}

func (f BatchOwnerFilter) apply(db *gorm.DB) *gorm.DB {
	if f.UserID != nil {
		db = db.Where("user_id = ?", *f.UserID)
	}
	if f.APIKeyID != nil {
		db = db.Where("api_key_id = ?", *f.APIKeyID)
	}
	return db
}

// createBatchTables is migration 187. It builds the tables from the shapes
// they had before migration 271 gave them their tenant
// (migration_owned_shapes.go).
func createBatchTables(db *gorm.DB) error {
	return db.AutoMigrate(&batchFileBeforeTenants{}, &batchBeforeTenants{}, &BatchMetadata{})
}

// UnfinishedBatches lists the batches the executor must run or resume: every
// one that is not in a terminal status, of every tenant, oldest first. The
// executor is a platform flow (ADR 0099 decision 6); a batch it runs keeps
// its tenant, which its requests and files take.
func (s *Store) UnfinishedBatches() ([]Batch, error) {
	var out []Batch
	err := acrossTenants(s.reader()).db.Model(&Batch{}).
		Where("status IN ?", []string{BatchValidating, BatchInProgress, BatchFinalizing, BatchCancelling}).
		Find(&out).Error
	// The unfinished set is small and read once at start, so it is sorted
	// here rather than by the database.
	slices.SortFunc(out, func(a, b Batch) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, err
}

// StartBatch moves a validated batch to in_progress; false when it was
// already past validating (a resumed batch, or one cancelled meanwhile).
func (s *Store) StartBatch(id string, at time.Time) (bool, error) {
	tenant, res := updateReturningTenant[Batch](acrossTenants(s.db).db.Model(&Batch{}).Where("id = ? AND status = ?", id, BatchValidating),
		map[string]any{"status": BatchInProgress, "in_progress_at": at.UTC()})
	if res.Error != nil {
		return false, res.Error
	}
	if res.RowsAffected > 0 {
		s.publishOwned(tenant, "batch", id, BatchInProgress)
	}
	return res.RowsAffected > 0, nil
}

// BatchProgress is the executor's checkpoint: how many requests have a result
// and the byte length of the partial result file that holds them.
type BatchProgress struct {
	Completed, Failed int
	Offset            int64
}

// SaveBatchProgress writes a checkpoint. It is one update per checkpoint,
// never one per request, and announces nothing: the console reads progress by
// polling.
func (s *Store) SaveBatchProgress(ctx context.Context, id string, p BatchProgress) error {
	return acrossTenants(s.db.WithContext(ctx)).db.Model(&Batch{}).
		Where("id = ? AND status IN ?", id, []string{BatchInProgress, BatchFinalizing, BatchCancelling}).
		Updates(map[string]any{"completed": p.Completed, "failed": p.Failed, "checkpoint_offset": p.Offset}).Error
}

// AppendBatchResultSegment records seg at expectedCount on an unfinished
// batch once a majority of the control-plane members hold its bytes (ADR 0120
// decision 1.4). Repeating the exact same segment at expectedCount is
// idempotent (safe to retry after an unknown commit outcome); a different
// segment at expectedCount, or an out-of-sequence index, is
// ErrBatchSegmentConflict.
func (s *Store) AppendBatchResultSegment(ctx context.Context, id string, seg BatchResultSegment, expectedCount int) error {
	if !materialDigest(seg.SHA256) || seg.Bytes <= 0 || expectedCount < 0 {
		return errors.New("a batch result segment needs a SHA-256, a positive length and a non-negative index")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var b Batch
		if err := acrossTenants(tx).db.Model(&Batch{}).Where("id = ?", id).First(&b).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if BatchTerminal(b.Status) {
			return ErrBatchTerminal
		}
		var cur []BatchResultSegment
		if err := segmentsOf(markTenant(tx, b.TenantID), []string{id}).Order("batch_id, seq").Find(&cur).Error; err != nil {
			return err
		}
		if len(cur) > expectedCount {
			if cur[expectedCount].SHA256 == seg.SHA256 && cur[expectedCount].Bytes == seg.Bytes {
				return nil
			}
			return ErrBatchSegmentConflict
		}
		if len(cur) < expectedCount {
			return ErrBatchSegmentConflict
		}
		row := BatchResultSegment{BatchID: id, Seq: expectedCount, SHA256: seg.SHA256, Bytes: seg.Bytes}
		return markTenant(tx, b.TenantID).Create(&row).Error
	})
}

// BeginBatchFinalize moves an in_progress batch to finalizing, when the
// executor starts assembling its files; a cancelling batch keeps its status.
func (s *Store) BeginBatchFinalize(id string, at time.Time) error {
	tenant, res := updateReturningTenant[Batch](acrossTenants(s.db).db.Model(&Batch{}).Where("id = ? AND status = ?", id, BatchInProgress),
		map[string]any{"status": BatchFinalizing, "finalizing_at": at.UTC()})
	if res.Error == nil && res.RowsAffected > 0 {
		s.publishOwned(tenant, "batch", id, BatchFinalizing)
	}
	return res.Error
}

// HoldBatch sets why an unfinished batch is not being executed (its error
// code and message), or clears it with empty ones. A finished batch keeps
// the error it finished with; HoldBatch leaves it as it is.
func (s *Store) HoldBatch(id, code, message string) error {
	tenant, res := updateReturningTenant[Batch](acrossTenants(s.db).db.Model(&Batch{}).
		Where("id = ? AND status NOT IN ?", id, []string{BatchFailed, BatchCompleted, BatchExpired, BatchCancelled}),
		map[string]any{"error_code": code, "error_message": message})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		s.publishOwned(tenant, "batch", id, "held")
	}
	return nil
}

// BatchFinish is how a batch ends: its terminal status, the final counts and
// the output and error files written for it (nil for none).
type BatchFinish struct {
	Status       string
	At           time.Time
	Completed    int
	Failed       int
	ErrorCode    string
	ErrorMessage string
	Output       *BatchFile
	Error        *BatchFile
}

// FinishBatch ends a batch that has not finished: the files' rows and the
// batch's terminal status are written in one transaction, announced once
// committed. A batch that finished already is ErrBatchTerminal. The executor
// finds the batch by id across tenants; its files are the batch's tenant's
// and are written through that tenant's handle (ADR 0099 decision 6).
func (s *Store) FinishBatch(id string, f BatchFinish) error {
	at := f.At.UTC()
	column := map[string]string{
		BatchCompleted: "completed_at", BatchFailed: "failed_at",
		BatchExpired: "expired_at", BatchCancelled: "cancelled_at",
	}[f.Status]
	if column == "" {
		return errors.New("not a terminal batch status: " + f.Status)
	}
	var tenant TenantID
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var b Batch
		if err := acrossTenants(tx).db.Model(&Batch{}).Where("id = ?", id).First(&b).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if BatchTerminal(b.Status) {
			return ErrBatchTerminal
		}
		tenant = b.TenantID
		update := map[string]any{
			"status": f.Status, column: at, "completed": f.Completed, "failed": f.Failed,
			"error_code": f.ErrorCode, "error_message": f.ErrorMessage,
		}
		for _, file := range []*BatchFile{f.Output, f.Error} {
			if file == nil {
				continue
			}
			if file.CreatedAt.IsZero() {
				file.CreatedAt = at
			}
			file.TenantID = b.TenantID
			if err := markTenant(tx, b.TenantID).Create(file).Error; err != nil {
				return err
			}
		}
		if f.Output != nil {
			update["output_file_id"] = f.Output.ID
		}
		if f.Error != nil {
			update["error_file_id"] = f.Error.ID
		}
		if err := tenantBatches(markTenant(tx, b.TenantID), b.TenantID).Where("id = ?", id).Updates(update).Error; err != nil {
			return err
		}
		// ADR 0120 decision 1.6: output and error files replace the
		// partial-result segments once the batch ends.
		return segmentsOf(markTenant(tx, b.TenantID), []string{id}).Delete(&BatchResultSegment{}).Error
	})
	if err != nil {
		return err
	}
	s.publishOwned(tenant, "batch", id, f.Status)
	return nil
}

// DeleteBatchOutputsBefore removes the rows of the output and error files
// written before cutoff, in every tenant (retention, ADR 0099 decision 6),
// and returns their ids, for the caller to remove the bytes. The batch keeps
// naming the file; a read of it answers not found.
func (s *Store) DeleteBatchOutputsBefore(cutoff time.Time) ([]string, error) {
	var ids []string
	if err := acrossTenants(s.db).db.Model(&BatchFile{}).
		Where("purpose = ? AND created_at < ?", BatchFilePurposeOutput, cutoff.UTC()).
		Pluck("id", &ids).Error; err != nil || len(ids) == 0 {
		return nil, err
	}
	if err := acrossTenants(s.db).db.Where("id IN ?", ids).Delete(&BatchFile{}).Error; err != nil {
		return nil, err
	}
	return ids, nil
}
