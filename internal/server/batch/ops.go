package batch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Upload saves and validates an input file (purpose "batch", the only one).
// A refused file leaves nothing behind. On a member of a control-plane
// cluster the file is committed only once a majority of the members hold its
// bytes; ctx ending stops the copy and commits nothing.
func (s *Service) Upload(ctx context.Context, owner Owner, filename string, src io.Reader) (File, error) {
	f, _, err := s.upload(ctx, owner, filename, src)
	return f, err
}

// upload is Upload that also tells what validating the file found.
func (s *Service) upload(ctx context.Context, owner Owner, filename string, src io.Reader) (File, inputStats, error) {
	if !strings.EqualFold(filepath.Ext(cleanFilename(filename)), ".jsonl") {
		return File{}, inputStats{}, invalid(CodeInvalidFileExtension, "file", "a batch input file must be JSON Lines with the .jsonl extension")
	}
	if err := os.MkdirAll(s.cfg.Dir, 0o750); err != nil {
		return File{}, inputStats{}, err
	}
	tmp, err := os.CreateTemp(s.cfg.Dir, "upload-*.tmp")
	if err != nil {
		return File{}, inputStats{}, err
	}
	defer os.Remove(tmp.Name())
	hash := sha256.New()
	stats, verr := scanInput(src, io.MultiWriter(tmp, hash))
	if cerr := tmp.Close(); verr == nil && cerr != nil {
		return File{}, inputStats{}, cerr
	}
	if verr != nil {
		return File{}, inputStats{}, verr
	}
	f := File{
		ID: randomID("file-"), TenantID: owner.TenantID, UserID: owner.UserID, APIKeyID: owner.APIKeyID, Purpose: PurposeBatch,
		Filename: cleanFilename(filename), Bytes: stats.Bytes, Lines: stats.Lines, Endpoint: stats.Endpoint,
		SHA256: hex.EncodeToString(hash.Sum(nil)), CreatedAt: s.cfg.Clock.Now().UTC(),
	}
	dst, _ := s.filePath(f.ID)
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return File{}, inputStats{}, err
	}
	// Bytes that do not reach a majority are referenced by no row; they are
	// left for the members' cleanup of unreferenced bytes.
	if err := s.holdOnMajority(ctx, f.SHA256, dst, f.Bytes); err != nil {
		_ = os.Remove(dst)
		if ctx.Err() != nil {
			return File{}, inputStats{}, ctx.Err()
		}
		s.cfg.Log.Warn("batch: an upload did not reach a majority of the control-plane members", "file", f.ID, "bytes", f.Bytes, "err", err)
		return File{}, inputStats{}, notReplicated(err)
	}
	if err := s.apiRepo.CreateFile(f); err != nil {
		_ = os.Remove(dst)
		return File{}, inputStats{}, err
	}
	return f, stats, nil
}

// cleanFilename keeps the base name of an uploaded file, within the column.
func cleanFilename(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, `\`, "/"))
	if name == "." || name == "/" || name == "" {
		name = "batch.jsonl"
	}
	for len(name) > 255 {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return name
}

// File reads a file's metadata; a file of another user is not found.
func (s *Service) File(owner Owner, id string) (File, error) {
	f, err := s.apiRepo.GetFile(owner.TenantID, id)
	if errors.Is(err, ErrNotFound) || (err == nil && !owner.Sees(f.UserID, f.APIKeyID)) {
		return File{}, notFound(CodeFileNotFound, "No such File object: "+id)
	}
	return f, err
}

// OpenFile opens a file's bytes. A file whose bytes are gone (removed with
// the retention) is not found. On a member of a control-plane cluster that
// does not have them, they are fetched from a member that does (ADR 0120
// decision 1.3): a file no member is known to hold is BATCH_FILE_LOST, one
// whose holders do not answer BATCH_FILE_MEMBER_UNAVAILABLE.
func (s *Service) OpenFile(ctx context.Context, owner Owner, id string) (File, *os.File, error) {
	f, err := s.File(owner, id)
	if err != nil {
		return File{}, nil, err
	}
	path, err := s.filePath(f.ID)
	if err != nil {
		return File{}, nil, notFound(CodeFileNotFound, "No such File object: "+id)
	}
	if s.cfg.Materials.Replicated() {
		here, tried, err := s.ensureLocal(ctx, f)
		switch {
		case err != nil:
			return File{}, nil, err
		case !here && f.SHA256 == "":
			return File{}, nil, fileLost(id)
		case !here:
			return File{}, nil, memberUnavailable(id, tried)
		}
	}
	fh, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return File{}, nil, notFound(CodeFileNotFound, "The file's content is no longer available: "+id)
		}
		return File{}, nil, err
	}
	return f, fh, nil
}

// ListFiles lists the owner's files newest first; more is true when further
// files follow the returned ones.
func (s *Service) ListFiles(owner Owner, purpose, after string, limit int) (files []File, more bool, err error) {
	files, err = s.apiRepo.ListFiles(owner, purpose, after, limit+1)
	if err != nil {
		return nil, false, err
	}
	if len(files) > limit {
		files, more = files[:limit], true
	}
	return files, more, nil
}

// DeleteFile removes a file, refused while a batch that has not finished
// reads it.
func (s *Service) DeleteFile(owner Owner, id string) error {
	f, err := s.File(owner, id)
	if err != nil {
		return err
	}
	switch err := s.apiRepo.DeleteFile(owner.TenantID, f.ID); {
	case errors.Is(err, ErrFileInUse):
		return &Error{Status: 409, Type: "invalid_request_error", Code: "file_in_use", Message: "A batch that has not finished uses this file: " + id}
	case errors.Is(err, ErrNotFound):
		return notFound(CodeFileNotFound, "No such File object: "+id)
	case err != nil:
		return err
	}
	if path, err := s.filePath(f.ID); err == nil {
		_ = os.Remove(path)
	}
	return nil
}

// CreateRequest is a batch to create.
type CreateRequest struct {
	InputFileID      string
	Endpoint         string
	CompletionWindow string
	Metadata         map[string]string
	// Model, when set, is the served name of an active deployment that every
	// request of the batch is sent to, whatever its line says (a gpuworks
	// extension of the OpenAI batch request).
	Model string
	// PriorityClass, when set, is the request priority class the batch's
	// requests run at instead of the batch class (the console's choice).
	PriorityClass string
}

// CreateBatch validates the request against the input file and starts the
// batch.
func (s *Service) CreateBatch(owner Owner, req CreateRequest) (Batch, error) {
	if req.InputFileID == "" {
		return Batch{}, invalid("missing_required_parameter", "input_file_id", "input_file_id is required")
	}
	if !slices.Contains(Endpoints, req.Endpoint) {
		return Batch{}, invalid("invalid_endpoint", "endpoint", "endpoint must be one of "+strings.Join(Endpoints, ", "))
	}
	window, ok := ParseWindow(req.CompletionWindow)
	if !ok {
		return Batch{}, invalid("invalid_completion_window", "completion_window",
			fmt.Sprintf("completion_window must be a whole number of hours from %dh to %dh, such as %q", MinWindowHours, MaxWindowHours, CompletionWindow))
	}
	if err := checkMetadata(req.Metadata); err != nil {
		return Batch{}, err
	}
	class, err := s.checkPriorityClass(req.PriorityClass)
	if err != nil {
		return Batch{}, err
	}
	in, err := s.apiRepo.GetFile(owner.TenantID, req.InputFileID)
	if errors.Is(err, ErrNotFound) || (err == nil && !owner.Sees(in.UserID, in.APIKeyID)) {
		return Batch{}, invalid(CodeFileNotFound, ParamInputFileID, "No such File object: "+req.InputFileID)
	}
	if err != nil {
		return Batch{}, err
	}
	if in.Purpose != PurposeBatch {
		return Batch{}, invalid("invalid_purpose", "input_file_id", `the input file's purpose must be "batch"`)
	}
	if in.Endpoint != req.Endpoint {
		message := "the input file's requests do not all ask for " + req.Endpoint
		if in.Endpoint != "" {
			message = "the input file's requests ask for " + in.Endpoint + ", not " + req.Endpoint
		}
		return Batch{}, invalid("endpoint_mismatch", "endpoint", message)
	}
	// An override replaces the model of every line, so the file's own models
	// matter only without one.
	var warnings []Warning
	if req.Model != "" {
		warnings, err = s.checkModel(owner.TenantID, req.Model, req.Endpoint)
	} else {
		warnings, err = s.checkFileModels(owner.TenantID, in, req.Endpoint)
	}
	if err != nil {
		return Batch{}, err
	}
	now := s.cfg.Clock.Now().UTC()
	b := Batch{
		ID: randomID("batch_"), TenantID: owner.TenantID, UserID: owner.UserID, APIKeyID: owner.APIKeyID, Endpoint: req.Endpoint,
		InputFileID: in.ID, CompletionWindow: req.CompletionWindow, Status: StatusValidating, Total: in.Lines,
		Metadata: req.Metadata, Model: req.Model, PriorityClass: class, CreatedAt: now, ExpiresAt: now.Add(window),
	}
	if err := s.apiRepo.CreateBatch(b); err != nil {
		if errors.Is(err, ErrPriorityClassGone) {
			return Batch{}, invalid(CodePriorityClass, "priority_class", "no request priority class is named "+class)
		}
		if errors.Is(err, ErrTenantDisabled) {
			return Batch{}, tenantDisabled
		}
		return Batch{}, err
	}
	s.launch(b)
	b.Warnings = warnings
	return b, nil
}

// priorityClassRefused refuses a priority class to an upload whose owner
// may not choose one (Owner.ChoosesPriorityClass), whatever the name: the
// answer does not tell which classes exist.
var priorityClassRefused = &Error{Status: http.StatusForbidden, Type: "permission_error", Code: messages.ErrorActionNotAllowed,
	Message: "this account may not choose a request priority class", Params: map[string]any{"action": auth.ActionPriorityClassesAssign.Name()}}

// checkPriorityClass refuses a priority class that does not exist and
// returns the name as stored; none is always fine.
func (s *Service) checkPriorityClass(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" || s.cfg.PriorityClasses == nil {
		return name, nil
	}
	ok, err := s.cfg.PriorityClasses(name)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", invalid(CodePriorityClass, "priority_class", "no request priority class is named "+name)
	}
	return name, nil
}

// checkModel refuses a model no deployment serves, or one whose deployments
// do not expose endpoint, and warns about one whose requests wait for someone
// to act. No model is always fine.
func (s *Service) checkModel(tenant uint, model, endpoint string) ([]Warning, error) {
	if model == "" || s.cfg.Models == nil {
		return nil, nil
	}
	c, err := s.classify(tenant, []string{model}, endpoint)
	if err != nil {
		return nil, err
	}
	if len(c.unknown) > 0 {
		e := invalid(CodeModelNotFound, ParamModel, "No deployment serves the model "+model)
		e.Model = model
		return nil, e
	}
	if len(c.unserved) > 0 {
		e := invalid(CodeModelEndpoint, ParamModel, "The deployments serving the model "+model+" do not serve "+endpoint)
		e.Model, e.Endpoint = model, endpoint
		return nil, e
	}
	return c.warnings(ParamModel), nil
}

func checkMetadata(m map[string]string) error {
	if len(m) > MaxMetadataPairs {
		return invalid("invalid_metadata", "metadata", "metadata has more than 16 keys")
	}
	for k, v := range m {
		if k == "" || utf8.RuneCountInString(k) > MaxMetadataKey {
			return invalid("invalid_metadata", "metadata", "a metadata key must be 1 to 64 characters")
		}
		if utf8.RuneCountInString(v) > MaxMetadataValue {
			return invalid("invalid_metadata", "metadata", "a metadata value must be at most 512 characters")
		}
	}
	return nil
}

// Batch reads a batch; a batch of another user is not found.
func (s *Service) Batch(owner Owner, id string) (Batch, error) {
	b, err := s.apiRepo.GetBatch(owner.TenantID, id)
	if errors.Is(err, ErrNotFound) || (err == nil && !owner.Sees(b.UserID, b.APIKeyID)) {
		return Batch{}, notFound(CodeBatchNotFound, "No such Batch object: "+id)
	}
	return b, err
}

// ListBatches lists the owner's batches newest first after the batch named by
// after; more is true when further batches follow.
func (s *Service) ListBatches(owner Owner, after string, limit int) (batches []Batch, more bool, err error) {
	batches, err = s.apiRepo.ListBatchesAfter(owner, after, limit+1)
	if err != nil {
		return nil, false, err
	}
	if len(batches) > limit {
		batches, more = batches[:limit], true
	}
	return batches, more, nil
}

// ListBatchesPage lists one page of the owner's batches, those in one of
// statuses when any is given, with the number of batches that match.
func (s *Service) ListBatchesPage(owner Owner, statuses []string, offset, limit int) ([]Batch, int, error) {
	return s.apiRepo.ListBatchesPage(owner, statuses, offset, limit)
}

// CountByStatus counts the owner's batches in each of the statuses without
// reading them.
func (s *Service) CountByStatus(owner Owner, statuses []string) (map[string]int, error) {
	return s.apiRepo.CountByStatus(owner, statuses)
}

// Cancel stops a batch that has not finished: it goes to cancelling, lets the
// requests in flight finish for a while and ends as cancelled with the results
// so far. A batch already cancelling is returned as it is.
func (s *Service) Cancel(owner Owner, id string) (Batch, error) {
	if _, err := s.Batch(owner, id); err != nil {
		return Batch{}, err
	}
	b, err := s.apiRepo.RequestCancel(owner.TenantID, id, s.cfg.Clock.Now())
	if err != nil && !errors.Is(err, ErrTerminal) {
		return Batch{}, err
	}
	if b.Status != StatusCancelling {
		// Finished, or finalizing: the results are being assembled and the
		// batch ends as it is (Cancellable says which statuses move).
		return Batch{}, &Error{Status: 409, Type: "invalid_request_error", Code: CodeBatchNotCancellable, Message: "The batch is " + b.Status + " and cannot be cancelled: " + id}
	}
	s.signalCancel(b)
	return b, nil
}
