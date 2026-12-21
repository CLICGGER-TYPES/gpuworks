package store

import (
	"context"
	"errors"
	"time"

	"gpuworks.ai/gpuworks/internal/server/batch"
)

var errNilBatchStore = errors.New("batch store is nil")

// BatchRepo gives the batch service its files and batches over *Store:
// a row a caller names is read through the handle of the caller's tenant,
// and the executor's platform reads go across tenants (ADR 0099 decision 6).
type BatchRepo struct {
	st *Store
}

// BatchRepo returns the store-backed repository for the batch service.
func (s *Store) BatchRepo() *BatchRepo {
	if s == nil {
		return nil
	}
	return &BatchRepo{st: s}
}

// batchTenant is the store tenant of a batch owner's or row's tenant; 0,
// which the batch package never sets, reads as the default tenant.
func batchTenant(tenant uint) TenantID {
	if tenant == 0 {
		return DefaultTenantID
	}
	return TenantID(tenant)
}

func (r *BatchRepo) in(tenant uint) *TenantStore { return r.st.InTenant(batchTenant(tenant)) }

func batchOwnerFilter(o batch.Owner) BatchOwnerFilter {
	if o.All {
		return BatchOwnerFilter{}
	}
	id := o.UserID
	filter := BatchOwnerFilter{UserID: &id}
	if id == 0 {
		keyID := o.APIKeyID
		filter.APIKeyID = &keyID
	}
	return filter
}

func batchErr(err error) error {
	switch {
	case errors.Is(err, ErrNotFound):
		return batch.ErrNotFound
	case errors.Is(err, ErrBatchFileInUse):
		return batch.ErrFileInUse
	case errors.Is(err, ErrBatchTerminal):
		return batch.ErrTerminal
	case errors.Is(err, ErrPriorityClassGone):
		return batch.ErrPriorityClassGone
	case errors.Is(err, ErrTenantDisabled):
		return batch.ErrTenantDisabled
	case errors.Is(err, ErrBatchSegmentConflict):
		return batch.ErrSegmentConflict
	}
	return err
}

// ClassifyBatchAuthError maps store-level API key / account refusal sentinels
// returned by the gateway's key identification onto batch package sentinels.
func ClassifyBatchAuthError(err error) error {
	switch {
	case errors.Is(err, ErrTenantDisabled):
		return batch.ErrTenantDisabled
	case errors.Is(err, ErrUserDisabled):
		return batch.ErrUserDisabled
	case errors.Is(err, ErrInvalidAPIKey):
		return batch.ErrInvalidAPIKey
	}
	return err
}

func batchFileRow(f batch.File) *BatchFile {
	return &BatchFile{
		ID: f.ID, TenantID: batchTenant(f.TenantID), UserID: f.UserID, APIKeyID: f.APIKeyID,
		Purpose: f.Purpose, Filename: f.Filename, Bytes: f.Bytes, Lines: f.Lines,
		Endpoint: f.Endpoint, SHA256: f.SHA256, CreatedAt: f.CreatedAt,
	}
}

func batchFileOf(f BatchFile) batch.File {
	return batch.File{
		ID: f.ID, TenantID: uint(f.TenantID), UserID: f.UserID, APIKeyID: f.APIKeyID,
		Purpose: f.Purpose, Filename: f.Filename, Bytes: f.Bytes, Lines: f.Lines,
		Endpoint: f.Endpoint, SHA256: f.SHA256, CreatedAt: f.CreatedAt,
	}
}

func batchOf(b Batch, metadata map[string]string, segRows []BatchResultSegment) batch.Batch {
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
func batchesOf(rows []Batch, metadata func([]string) (map[string]map[string]string, error), segments func([]string) (map[string][]BatchResultSegment, error)) ([]batch.Batch, error) {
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

func (r *BatchRepo) CreateFile(f batch.File) error {
	if r == nil || r.st == nil {
		return errNilBatchStore
	}
	return r.in(f.TenantID).CreateBatchFile(batchFileRow(f))
}

func (r *BatchRepo) GetFile(tenant uint, id string) (batch.File, error) {
	if r == nil || r.st == nil {
		return batch.File{}, errNilBatchStore
	}
	f, err := r.in(tenant).GetBatchFile(id)
	if err != nil {
		return batch.File{}, batchErr(err)
	}
	return batchFileOf(*f), nil
}

func (r *BatchRepo) ListFiles(o batch.Owner, purpose, after string, limit int) ([]batch.File, error) {
	if r == nil || r.st == nil {
		return nil, errNilBatchStore
	}
	rows, err := r.in(o.TenantID).ListBatchFiles(batchOwnerFilter(o), purpose, after, limit)
	out := make([]batch.File, len(rows))
	for i, f := range rows {
		out[i] = batchFileOf(f)
	}
	return out, err
}

func (r *BatchRepo) DeleteFile(tenant uint, id string) error {
	if r == nil || r.st == nil {
		return errNilBatchStore
	}
	return batchErr(r.in(tenant).DeleteBatchFile(id))
}

func (r *BatchRepo) CreateBatch(b batch.Batch) error {
	if r == nil || r.st == nil {
		return errNilBatchStore
	}
	return batchErr(r.in(b.TenantID).CreateBatch(&Batch{
		ID: b.ID, UserID: b.UserID, APIKeyID: b.APIKeyID, Endpoint: b.Endpoint, InputFileID: b.InputFileID,
		CompletionWindow: b.CompletionWindow, ModelOverride: b.Model, PriorityClass: b.PriorityClass, Status: b.Status, Total: b.Total, CreatedAt: b.CreatedAt, ExpiresAt: b.ExpiresAt,
	}, b.Metadata))
}

func (r *BatchRepo) GetBatch(tenant uint, id string) (batch.Batch, error) {
	if r == nil || r.st == nil {
		return batch.Batch{}, errNilBatchStore
	}
	in := r.in(tenant)
	row, err := in.GetBatch(id)
	if err != nil {
		return batch.Batch{}, batchErr(err)
	}
	out, err := batchesOf([]Batch{*row}, in.BatchMetadataOf, in.BatchResultSegmentsOf)
	if err != nil {
		return batch.Batch{}, err
	}
	return out[0], nil
}

func (r *BatchRepo) ListBatchesAfter(o batch.Owner, after string, limit int) ([]batch.Batch, error) {
	if r == nil || r.st == nil {
		return nil, errNilBatchStore
	}
	in := r.in(o.TenantID)
	rows, err := in.ListBatchesAfter(batchOwnerFilter(o), after, limit)
	if err != nil {
		return nil, err
	}
	return batchesOf(rows, in.BatchMetadataOf, in.BatchResultSegmentsOf)
}

func (r *BatchRepo) ListBatchesPage(o batch.Owner, statuses []string, offset, limit int) ([]batch.Batch, int, error) {
	if r == nil || r.st == nil {
		return nil, 0, errNilBatchStore
	}
	in := r.in(o.TenantID)
	rows, total, err := in.ListBatchesPage(batchOwnerFilter(o), statuses, offset, limit)
	if err != nil {
		return nil, 0, err
	}
	out, err := batchesOf(rows, in.BatchMetadataOf, in.BatchResultSegmentsOf)
	return out, total, err
}

func (r *BatchRepo) CountByStatus(o batch.Owner, statuses []string) (map[string]int, error) {
	if r == nil || r.st == nil {
		return nil, errNilBatchStore
	}
	return r.in(o.TenantID).CountBatchesByStatus(batchOwnerFilter(o), statuses)
}

func (r *BatchRepo) Unfinished() ([]batch.Batch, error) {
	if r == nil || r.st == nil {
		return nil, errNilBatchStore
	}
	rows, err := r.st.UnfinishedBatches()
	if err != nil {
		return nil, err
	}
	return batchesOf(rows, r.st.BatchMetadataAcrossTenants, r.st.BatchResultSegmentsAcrossTenants)
}

func (r *BatchRepo) Start(id string, at time.Time) (bool, error) {
	if r == nil || r.st == nil {
		return false, errNilBatchStore
	}
	return r.st.StartBatch(id, at)
}

func (r *BatchRepo) SaveProgress(ctx context.Context, id string, p batch.Progress) error {
	if r == nil || r.st == nil {
		return errNilBatchStore
	}
	return r.st.SaveBatchProgress(ctx, id, BatchProgress{Completed: p.Completed, Failed: p.Failed, Offset: p.Offset})
}

func (r *BatchRepo) AppendResultSegment(ctx context.Context, id string, seg batch.ResultSegment, expectedCount int) error {
	if r == nil || r.st == nil {
		return errNilBatchStore
	}
	return batchErr(r.st.AppendBatchResultSegment(ctx, id, BatchResultSegment{SHA256: seg.SHA256, Bytes: seg.Bytes}, expectedCount))
}

func (r *BatchRepo) RequestCancel(tenant uint, id string, at time.Time) (batch.Batch, error) {
	if r == nil || r.st == nil {
		return batch.Batch{}, errNilBatchStore
	}
	in := r.in(tenant)
	row, err := in.RequestBatchCancel(id, at)
	if row == nil {
		return batch.Batch{}, batchErr(err)
	}
	out, merr := batchesOf([]Batch{*row}, in.BatchMetadataOf, in.BatchResultSegmentsOf)
	if merr != nil {
		return batch.Batch{}, merr
	}
	return out[0], batchErr(err)
}

func (r *BatchRepo) BeginFinalize(id string, at time.Time) error {
	if r == nil || r.st == nil {
		return errNilBatchStore
	}
	return r.st.BeginBatchFinalize(id, at)
}

func (r *BatchRepo) Hold(id, code, message string) error {
	if r == nil || r.st == nil {
		return errNilBatchStore
	}
	return batchErr(r.st.HoldBatch(id, code, message))
}

func (r *BatchRepo) Finish(id string, f batch.Finish) error {
	if r == nil || r.st == nil {
		return errNilBatchStore
	}
	fin := BatchFinish{Status: f.Status, At: f.At, Completed: f.Completed, Failed: f.Failed, ErrorCode: f.ErrorCode, ErrorMessage: f.ErrorMessage}
	if f.Output != nil {
		fin.Output = batchFileRow(*f.Output)
	}
	if f.Error != nil {
		fin.Error = batchFileRow(*f.Error)
	}
	return batchErr(r.st.FinishBatch(id, fin))
}

func (r *BatchRepo) DeleteOutputsBefore(cutoff time.Time) ([]string, error) {
	if r == nil || r.st == nil {
		return nil, errNilBatchStore
	}
	return r.st.DeleteBatchOutputsBefore(cutoff)
}

// PriorityClassExists says whether a request priority class of the name
// exists, for a batch created with one.
func (r *BatchRepo) PriorityClassExists(name string) (bool, error) {
	if r == nil || r.st == nil {
		return false, errNilBatchStore
	}
	table, err := r.st.PriorityClassTable()
	if err != nil {
		return false, err
	}
	_, ok := table.ByName(name)
	return ok, nil
}
