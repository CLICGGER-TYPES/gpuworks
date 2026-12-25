package store

import (
	"errors"
	"time"

	"gorm.io/gorm"
)

// The tenant handle on batches, their files and their metadata (ADR 0099
// decisions 1 and 6): the Batch API and the console create, list, read,
// delete and cancel in the caller's tenant, so a batch or file of another
// tenant reads as missing by its id. The executor, which runs every
// tenant's batches, finds them across tenants (batches.go).

// tenantBatches is db limited to the batches of tenant.
func tenantBatches(db *gorm.DB, tenant TenantID) *gorm.DB {
	return db.Model(&Batch{}).Where("tenant_id = ?", tenant)
}

// tenantBatchFiles is db limited to the batch files of tenant.
func tenantBatchFiles(db *gorm.DB, tenant TenantID) *gorm.DB {
	return db.Model(&BatchFile{}).Where("tenant_id = ?", tenant)
}

func (t *TenantStore) batches(db *gorm.DB) *gorm.DB    { return tenantBatches(db, t.id) }
func (t *TenantStore) batchFiles(db *gorm.DB) *gorm.DB { return tenantBatchFiles(db, t.id) }

// metadataOf is db on the metadata of the batches ids, for the executor,
// which read them across tenants.
func metadataOf(db *gorm.DB, ids []string) *gorm.DB {
	return db.Model(&BatchMetadata{}).Where("batch_id IN ?", ids)
}

// metadataUnder is db on the metadata of those of the batches ids that are
// the tenant's, by a subquery on the tenant's batches (ADR 0099 decision 2):
// an id of another tenant's batch names no metadata, whether or not the
// dynamic check is built in.
func (t *TenantStore) metadataUnder(db *gorm.DB, ids []string) *gorm.DB {
	return db.Model(&BatchMetadata{}).Where("batch_id IN (?)", t.batches(t.reader()).Select("id").Where("id IN ?", ids))
}

// segmentsOf is db on the replicated result segments of the batches ids, for
// the executor and FinishBatch.
func segmentsOf(db *gorm.DB, ids []string) *gorm.DB {
	return db.Model(&BatchResultSegment{}).Where("batch_id IN ?", ids)
}

// segmentsUnder is db on the replicated result segments of those of the
// batches ids that belong to the tenant (ADR 0099 decision 2).
func (t *TenantStore) segmentsUnder(db *gorm.DB, ids []string) *gorm.DB {
	return db.Model(&BatchResultSegment{}).Where("batch_id IN (?)", t.batches(t.reader()).Select("id").Where("id IN ?", ids))
}

// CreateBatchFile records an uploaded or written file in the tenant.
func (t *TenantStore) CreateBatchFile(f *BatchFile) error {
	if f.CreatedAt.IsZero() {
		f.CreatedAt = time.Now().UTC()
	}
	f.TenantID = t.id
	return t.db().Create(f).Error
}

// GetBatchFile reads one of the tenant's files, ErrNotFound when there is
// none or it is another tenant's.
func (t *TenantStore) GetBatchFile(id string) (*BatchFile, error) {
	var f BatchFile
	err := t.batchFiles(t.reader()).Where("id = ?", id).First(&f).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	return &f, err
}

// ListBatchFiles lists the tenant's files newest first, those of purpose when
// it is set, starting after the file named by after when it is set, by
// idx_batch_files_tenant_created. It returns at most limit rows.
func (t *TenantStore) ListBatchFiles(owner BatchOwnerFilter, purpose, after string, limit int) ([]BatchFile, error) {
	q := owner.apply(t.batchFiles(t.reader()))
	if purpose != "" {
		q = q.Where("purpose = ?", purpose)
	}
	if after != "" {
		var anchor BatchFile
		if err := t.batchFiles(t.reader()).Where("id = ?", after).First(&anchor).Error; err == nil {
			q = q.Where("(created_at < ? OR (created_at = ? AND id < ?))", anchor.CreatedAt, anchor.CreatedAt, anchor.ID)
		}
	}
	var out []BatchFile
	err := q.Order("created_at desc, id desc").Limit(limit).Find(&out).Error
	return out, err
}

// DeleteBatchFile removes one of the tenant's files. A file a batch that has
// not finished reads is kept: ErrBatchFileInUse.
func (t *TenantStore) DeleteBatchFile(id string) error {
	return t.db().Transaction(func(tx *gorm.DB) error {
		var busy int64
		if err := t.batches(t.mark(tx)).
			Where("input_file_id = ? AND status NOT IN ?", id, []string{BatchFailed, BatchCompleted, BatchExpired, BatchCancelled}).
			Count(&busy).Error; err != nil {
			return err
		}
		if busy > 0 {
			return ErrBatchFileInUse
		}
		res := t.batchFiles(t.mark(tx)).Where("id = ?", id).Delete(&BatchFile{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// CreateBatch records a new batch of the tenant and its metadata in one
// transaction and announces it once committed; ErrTenantDisabled while the
// tenant is disabled.
func (t *TenantStore) CreateBatch(b *Batch, metadata map[string]string) error {
	if b.CreatedAt.IsZero() {
		b.CreatedAt = time.Now().UTC()
	}
	b.TenantID = t.id
	err := t.db().Transaction(func(tx *gorm.DB) error {
		// A disabled tenant submits no new batch (ADR 0100 decision 5); the
		// ones it submitted before run on.
		if err := tenantRefusalTx(tx, t.id); err != nil {
			return err
		}
		if err := requirePriorityClass(tx, b.PriorityClass); err != nil {
			return err
		}
		if err := t.mark(tx).Create(b).Error; err != nil {
			return err
		}
		if len(metadata) == 0 {
			return nil
		}
		rows := make([]BatchMetadata, 0, len(metadata))
		for k, v := range metadata {
			rows = append(rows, BatchMetadata{BatchID: b.ID, Key: k, Value: v})
		}
		return t.mark(tx).Create(&rows).Error
	})
	if err != nil {
		return err
	}
	t.s.publishOwned(t.id, "batch", b.ID, b.Status)
	return nil
}

// GetBatch reads one of the tenant's batches, ErrNotFound when there is none
// or it is another tenant's.
func (t *TenantStore) GetBatch(id string) (*Batch, error) {
	var b Batch
	err := t.batches(t.reader()).Where("id = ?", id).First(&b).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	return &b, err
}

// BatchMetadataOf reads the metadata of the tenant's batches ids in one
// query; an id of another tenant's batch has none.
func (t *TenantStore) BatchMetadataOf(ids []string) (map[string]map[string]string, error) {
	if len(ids) == 0 {
		return map[string]map[string]string{}, nil
	}
	return batchMetadata(t.metadataUnder(t.reader(), ids), len(ids))
}

// BatchMetadataAcrossTenants is BatchMetadataOf for batches of any tenant,
// for the executor, which reads every tenant's unfinished batches.
func (s *Store) BatchMetadataAcrossTenants(ids []string) (map[string]map[string]string, error) {
	if len(ids) == 0 {
		return map[string]map[string]string{}, nil
	}
	return batchMetadata(metadataOf(acrossTenants(s.reader()).db, ids), len(ids))
}

// batchMetadata reads the metadata rows q selects, by batch.
func batchMetadata(q *gorm.DB, n int) (map[string]map[string]string, error) {
	out := make(map[string]map[string]string, n)
	var rows []BatchMetadata
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, r := range rows {
		if out[r.BatchID] == nil {
			out[r.BatchID] = map[string]string{}
		}
		out[r.BatchID][r.Key] = r.Value
	}
	return out, nil
}

// BatchResultSegmentsOf reads the replicated partial-result segments of the
// tenant's batches ids in Seq order; an id of another tenant's batch has none.
func (t *TenantStore) BatchResultSegmentsOf(ids []string) (map[string][]BatchResultSegment, error) {
	if len(ids) == 0 {
		return map[string][]BatchResultSegment{}, nil
	}
	return batchResultSegments(t.segmentsUnder(t.reader(), ids), len(ids))
}

// BatchResultSegmentsAcrossTenants is BatchResultSegmentsOf for batches of
// any tenant, for the executor, which reads every tenant's unfinished batches.
func (s *Store) BatchResultSegmentsAcrossTenants(ids []string) (map[string][]BatchResultSegment, error) {
	if len(ids) == 0 {
		return map[string][]BatchResultSegment{}, nil
	}
	return batchResultSegments(segmentsOf(acrossTenants(s.reader()).db, ids), len(ids))
}

func batchResultSegments(q *gorm.DB, n int) (map[string][]BatchResultSegment, error) {
	out := make(map[string][]BatchResultSegment, n)
	var rows []BatchResultSegment
	if err := q.Order("batch_id, seq").Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.BatchID] = append(out[r.BatchID], r)
	}
	return out, nil
}

// ListBatchesAfter lists the tenant's batches newest first, starting after
// the batch named by after when it is set, at most limit rows (the OpenAI
// cursor listing), by idx_batches_tenant_created.
func (t *TenantStore) ListBatchesAfter(owner BatchOwnerFilter, after string, limit int) ([]Batch, error) {
	q := owner.apply(t.batches(t.reader()))
	if after != "" {
		var anchor Batch
		if err := t.batches(t.reader()).Where("id = ?", after).First(&anchor).Error; err == nil {
			q = q.Where("(created_at < ? OR (created_at = ? AND id < ?))", anchor.CreatedAt, anchor.CreatedAt, anchor.ID)
		}
	}
	var out []Batch
	err := q.Order("created_at desc, id desc").Limit(limit).Find(&out).Error
	return out, err
}

// ListBatchesPage lists one page of the tenant's batches newest first with
// the number that match, those in one of statuses when any is given (the
// console's list).
func (t *TenantStore) ListBatchesPage(owner BatchOwnerFilter, statuses []string, offset, limit int) ([]Batch, int, error) {
	q := owner.apply(t.batches(t.reader()))
	if len(statuses) > 0 {
		q = q.Where("status IN ?", statuses)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []Batch
	err := q.Order("created_at desc, id desc").Offset(offset).Limit(limit).Find(&out).Error
	return out, int(total), err
}

// CountBatchesByStatus counts the owner's batches of the tenant in each of
// the statuses, in one grouped count query; a status with none is absent.
func (t *TenantStore) CountBatchesByStatus(owner BatchOwnerFilter, statuses []string) (map[string]int, error) {
	var rows []struct {
		Status string
		N      int
	}
	err := owner.apply(t.batches(t.reader())).Where("status IN ?", statuses).
		Select("status, COUNT(*) AS n").Group("status").Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make(map[string]int, len(rows))
	for _, r := range rows {
		out[r.Status] = r.N
	}
	return out, nil
}

// RequestBatchCancel moves one of the tenant's batches that has not finished
// to cancelling and returns it; a batch already cancelling is returned as it
// is, a finished one is ErrBatchTerminal, and one of another tenant is
// ErrNotFound.
func (t *TenantStore) RequestBatchCancel(id string, at time.Time) (*Batch, error) {
	res := t.batches(t.db()).
		Where("id = ? AND status IN ?", id, []string{BatchValidating, BatchInProgress}).
		Updates(map[string]any{"status": BatchCancelling, "cancelling_at": at.UTC()})
	if res.Error != nil {
		return nil, res.Error
	}
	// Read through the writer connection, to see the write just made.
	var b Batch
	if err := t.batches(t.db()).Where("id = ?", id).First(&b).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if BatchTerminal(b.Status) {
		return &b, ErrBatchTerminal
	}
	if res.RowsAffected > 0 {
		t.s.publishOwned(t.id, "batch", id, BatchCancelling)
	}
	return &b, nil
}
