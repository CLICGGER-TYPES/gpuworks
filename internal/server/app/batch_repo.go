package app

import (
	"context"
	"errors"
	"time"

	"gpuworks.ai/gpuworks/internal/server/batch"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// batchRepo gives the batch service its files and batches over the store:
// a row a caller names is read through the handle of the caller's tenant,
// and the executor's platform reads go across tenants (ADR 0099 decision 6).
type batchRepo struct {
	st *store.Store
}

// batchTenant is the store tenant of a batch owner's or row's tenant; 0,
// which the batch package never sets, reads as the default tenant.
func batchTenant(tenant uint) store.TenantID {
	if tenant == 0 {
		return store.DefaultTenantID
	}
	return store.TenantID(tenant)
}

func (r batchRepo) in(tenant uint) *store.TenantStore { return r.st.InTenant(batchTenant(tenant)) }

func (r batchRepo) owner(o batch.Owner) store.BatchOwnerFilter {
	if o.All {
		return store.BatchOwnerFilter{}
	}
	id := o.UserID
	filter := store.BatchOwnerFilter{UserID: &id}
	if id == 0 {
		keyID := o.APIKeyID
		filter.APIKeyID = &keyID
	}
	return filter
}

func batchErr(err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return batch.ErrNotFound
	case errors.Is(err, store.ErrBatchFileInUse):
		return batch.ErrFileInUse
	case errors.Is(err, store.ErrBatchTerminal):
		return batch.ErrTerminal
	case errors.Is(err, store.ErrPriorityClassGone):
		return batch.ErrPriorityClassGone
	case errors.Is(err, store.ErrTenantDisabled):
		return batch.ErrTenantDisabled
	case errors.Is(err, store.ErrBatchSegmentConflict):
		return batch.ErrSegmentConflict
	}
	return err
}

func fileRow(f batch.File) *store.BatchFile {
	return &store.BatchFile{ID: f.ID, TenantID: batchTenant(f.TenantID), UserID: f.UserID, APIKeyID: f.APIKeyID, Purpose: f.Purpose, Filename: f.Filename,
		Bytes: f.Bytes, Lines: f.Lines, Endpoint: f.Endpoint, SHA256: f.SHA256, CreatedAt: f.CreatedAt}
}

func fileOf(f store.BatchFile) batch.File {
	return batch.File{ID: f.ID, TenantID: uint(f.TenantID), UserID: f.UserID, APIKeyID: f.APIKeyID, Purpose: f.Purpose, Filename: f.Filename,
		Bytes: f.Bytes, Lines: f.Lines, Endpoint: f.Endpoint, SHA256: f.SHA256, CreatedAt: f.CreatedAt}
}

func batchOf(b store.Batch, metadata map[string]string, segRows []store.BatchResultSegment) batch.Batch {
	var segments []batch.ResultSegment
	if len(segRows) > 0 {
		segments = make([]batch.ResultSegment, len(segRows))
		for i, seg := range segRows {
			segments[i] = batch.ResultSegment{SHA256: seg.SHA256, Bytes: seg.Bytes}
		}
	}
	return batch.Batch{
		ID: b.ID, TenantID: uint(b.TenantID), UserID: b.UserID, APIKeyID: b.APIKeyID, Endpoint: b.Endpoint, InputFileID: b.InputFileID,
		OutputFileID: b.OutputFileID, ErrorFileID: b.ErrorFileID, CompletionWindow: b.CompletionWindow, Model: b.ModelOverride, PriorityClass: b.PriorityClass, Status: b.Status,
		ErrorCode: b.ErrorCode, ErrorMessage: b.ErrorMessage, Total: b.Total, Completed: b.Completed, Failed: b.Failed,
		CheckpointOffset: b.CheckpointOffset, ResultSegments: segments, Metadata: metadata, CreatedAt: b.CreatedAt, ExpiresAt: b.ExpiresAt,
		InProgressAt: b.InProgressAt, FinalizingAt: b.FinalizingAt, CompletedAt: b.CompletedAt, FailedAt: b.FailedAt,
		ExpiredAt: b.ExpiredAt, CancellingAt: b.CancellingAt, CancelledAt: b.CancelledAt,
	}
}

// batchesOf converts rows, reading their metadata and replicated result
// segments in one query each: through the tenant handle, or across tenants
// for the executor's.
func batchesOf(rows []store.Batch, metadata func([]string) (map[string]map[string]string, error), segments func([]string) (map[string][]store.BatchResultSegment, error)) ([]batch.Batch, error) {
	ids := make([]string, len(rows))
	for i, b := range rows {
		ids[i] = b.ID
	}
	meta, err := metadata(ids)
	if err != nil {
		return nil, err
	}
	segs, err := segments(ids)
	if err != nil {
		return nil, err
	}
	out := make([]batch.Batch, len(rows))
	for i, b := range rows {
		out[i] = batchOf(b, meta[b.ID], segs[b.ID])
	}
	return out, nil
}

func (r batchRepo) CreateFile(f batch.File) error {
	return r.in(f.TenantID).CreateBatchFile(fileRow(f))
}

func (r batchRepo) GetFile(tenant uint, id string) (batch.File, error) {
	f, err := r.in(tenant).GetBatchFile(id)
	if err != nil {
		return batch.File{}, batchErr(err)
	}
	return fileOf(*f), nil
}

func (r batchRepo) ListFiles(o batch.Owner, purpose, after string, limit int) ([]batch.File, error) {
	rows, err := r.in(o.TenantID).ListBatchFiles(r.owner(o), purpose, after, limit)
	out := make([]batch.File, len(rows))
	for i, f := range rows {
		out[i] = fileOf(f)
	}
	return out, err
}

func (r batchRepo) DeleteFile(tenant uint, id string) error {
	return batchErr(r.in(tenant).DeleteBatchFile(id))
}

func (r batchRepo) CreateBatch(b batch.Batch) error {
	return batchErr(r.in(b.TenantID).CreateBatch(&store.Batch{
		ID: b.ID, UserID: b.UserID, APIKeyID: b.APIKeyID, Endpoint: b.Endpoint, InputFileID: b.InputFileID,
		CompletionWindow: b.CompletionWindow, ModelOverride: b.Model, PriorityClass: b.PriorityClass, Status: b.Status, Total: b.Total, CreatedAt: b.CreatedAt, ExpiresAt: b.ExpiresAt,
	}, b.Metadata))
}

func (r batchRepo) GetBatch(tenant uint, id string) (batch.Batch, error) {
	in := r.in(tenant)
	row, err := in.GetBatch(id)
	if err != nil {
		return batch.Batch{}, batchErr(err)
	}
	out, err := batchesOf([]store.Batch{*row}, in.BatchMetadataOf, in.BatchResultSegmentsOf)
	if err != nil {
		return batch.Batch{}, err
	}
	return out[0], nil
}

func (r batchRepo) ListBatchesAfter(o batch.Owner, after string, limit int) ([]batch.Batch, error) {
	in := r.in(o.TenantID)
	rows, err := in.ListBatchesAfter(r.owner(o), after, limit)
	if err != nil {
		return nil, err
	}
	return batchesOf(rows, in.BatchMetadataOf, in.BatchResultSegmentsOf)
}

func (r batchRepo) ListBatchesPage(o batch.Owner, statuses []string, offset, limit int) ([]batch.Batch, int, error) {
	in := r.in(o.TenantID)
	rows, total, err := in.ListBatchesPage(r.owner(o), statuses, offset, limit)
	if err != nil {
		return nil, 0, err
	}
	out, err := batchesOf(rows, in.BatchMetadataOf, in.BatchResultSegmentsOf)
	return out, total, err
}

func (r batchRepo) CountByStatus(o batch.Owner, statuses []string) (map[string]int, error) {
	return r.in(o.TenantID).CountBatchesByStatus(r.owner(o), statuses)
}

func (r batchRepo) Unfinished() ([]batch.Batch, error) {
	rows, err := r.st.UnfinishedBatches()
	if err != nil {
		return nil, err
	}
	return batchesOf(rows, r.st.BatchMetadataAcrossTenants, r.st.BatchResultSegmentsAcrossTenants)
}

func (r batchRepo) Start(id string, at time.Time) (bool, error) { return r.st.StartBatch(id, at) }

func (r batchRepo) SaveProgress(ctx context.Context, id string, p batch.Progress) error {
	return r.st.SaveBatchProgress(ctx, id, store.BatchProgress{Completed: p.Completed, Failed: p.Failed, Offset: p.Offset})
}

func (r batchRepo) AppendResultSegment(ctx context.Context, id string, seg batch.ResultSegment, expectedCount int) error {
	return batchErr(r.st.AppendBatchResultSegment(ctx, id, store.BatchResultSegment{SHA256: seg.SHA256, Bytes: seg.Bytes}, expectedCount))
}

func (r batchRepo) RequestCancel(tenant uint, id string, at time.Time) (batch.Batch, error) {
	in := r.in(tenant)
	row, err := in.RequestBatchCancel(id, at)
	if row == nil {
		return batch.Batch{}, batchErr(err)
	}
	out, merr := batchesOf([]store.Batch{*row}, in.BatchMetadataOf, in.BatchResultSegmentsOf)
	if merr != nil {
		return batch.Batch{}, merr
	}
	return out[0], batchErr(err)
}

func (r batchRepo) BeginFinalize(id string, at time.Time) error {
	return r.st.BeginBatchFinalize(id, at)
}

func (r batchRepo) Hold(id, code, message string) error {
	return batchErr(r.st.HoldBatch(id, code, message))
}

func (r batchRepo) Finish(id string, f batch.Finish) error {
	fin := store.BatchFinish{Status: f.Status, At: f.At, Completed: f.Completed, Failed: f.Failed, ErrorCode: f.ErrorCode, ErrorMessage: f.ErrorMessage}
	if f.Output != nil {
		fin.Output = fileRow(*f.Output)
	}
	if f.Error != nil {
		fin.Error = fileRow(*f.Error)
	}
	return batchErr(r.st.FinishBatch(id, fin))
}

func (r batchRepo) DeleteOutputsBefore(cutoff time.Time) ([]string, error) {
	return r.st.DeleteBatchOutputsBefore(cutoff)
}
