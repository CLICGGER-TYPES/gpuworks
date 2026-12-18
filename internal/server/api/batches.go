package api

import (
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// BatchService is the Batch API as the console uses it: the batches of
// every user for an administrator, of the caller's own for anyone else. The
// app implements it over internal/server/batch; the OpenAI-compatible /v1
// routes are served by that package directly, under the gateway.
type BatchService interface {
	List(c BatchCaller, states []string, page, pageSize int) (dto.BatchPage, error)
	Get(c BatchCaller, id string) (dto.Batch, error)
	Cancel(c BatchCaller, id string) (dto.Batch, error)
	// CreateFromUpload reads a multipart form with a "file" (the JSONL input)
	// and optionally an "endpoint" (inferred from the file when absent),
	// validates the file while saving it and starts the batch.
	CreateFromUpload(ctx context.Context, c BatchCaller, form *multipart.Reader) (dto.Batch, error)
	// Dictionary is what a batch can be created with (dto.BatchDictionary).
	Dictionary(c BatchCaller) (dto.BatchDictionary, error)
	// Download opens the input, output or error file of a batch (kind "input",
	// "output" or "error").
	Download(ctx context.Context, c BatchCaller, id, kind string) (BatchDownload, error)
}

// BatchCaller is who a console request acts for: an account of a tenant
// (requestTenant). It sees only that tenant's batches.
type BatchCaller struct {
	Tenant store.TenantID
	UserID uint
	// All: the caller sees every user's batches of its tenant.
	All bool
	// ChoosesPriorityClass: the caller may name a request priority class
	// for a batch it uploads (priority_classes.assign).
	ChoosesPriorityClass bool
}

// BatchDownload is a batch file ready to be sent.
type BatchDownload struct {
	Filename string
	Size     int64
	Body     io.ReadCloser
}

// BatchError is a refused batch request, carried to the client as a product
// error.
type BatchError struct {
	Status   int
	Code     string
	Fallback string
	Params   map[string]any
}

func (e *BatchError) Error() string { return e.Fallback }

var errBatchesUnavailable = errors.New("the batch service is not available")

var batchStates = []string{"validating", "in_progress", "finalizing", "completed", "failed", "expired", "cancelling", "cancelled"}

func (a *apiHandlers) batchCaller(r *http.Request) BatchCaller {
	claims, _ := a.claimsFromRequest(r)
	return BatchCaller{Tenant: requestTenant(r), UserID: claims.UserID, All: claims.May(auth.ActionBatchesReadAll), ChoosesPriorityClass: claims.May(auth.ActionPriorityClassesAssign)}
}

func (a *apiHandlers) writeBatchError(w http.ResponseWriter, err error) {
	var be *BatchError
	if errors.As(err, &be) {
		writeProductError(w, be.Status, be.Code, be.Fallback, be.Params)
		return
	}
	writeErr(w, http.StatusInternalServerError, err)
}

// batchFileMemberRetry is when to ask again for a file whose holders do not
// answer: as soon as a member that went away may be back.
const batchFileMemberRetry = proto.ConnectRetryAfterSeconds * time.Second

// batchRefusal is the refusal a batch error from the members stands for, or
// nil. An upload no majority of the members holds was refused after this
// member wrote the file and sent its bytes to the others: not "nothing ran",
// so it is answered as an unknown outcome with the refused code, whatever
// the ledger holds (ADR 0120, amendment of 2026-12-11; ADR 0147 decision
// 2). A file whose holders do not answer was only read before: a retryable
// refusal.
func batchRefusal(err error) (status int, answer error) {
	var be *BatchError
	if !errors.As(err, &be) {
		return 0, nil
	}
	switch be.Code {
	case messages.ErrorBatchFileNotReplicated:
		return http.StatusInternalServerError, outcomeUnknownAfter(messages.Retryable(be.Code, batchFileMemberRetry, be.Params, be.Fallback))
	case messages.ErrorBatchFileMemberUnavailable:
		return http.StatusServiceUnavailable, messages.Retryable(be.Code, batchFileMemberRetry, be.Params, be.Fallback)
	}
	return 0, nil
}

// listBatches serves GET /api/v1/batches?page=&page_size=&state=, newest first.
func (a *apiHandlers) listBatches(w http.ResponseWriter, r *http.Request) {
	if a.d.Batches == nil {
		writeErr(w, http.StatusNotFound, errBatchesUnavailable)
		return
	}
	q, err := parseListQuery(r, batchStates)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if q.search != "" {
		writeErr(w, http.StatusBadRequest, listFilterError("q", q.search))
		return
	}
	var states []string
	for _, s := range batchStates {
		if q.states[s] {
			states = append(states, s)
		}
	}
	page, err := a.d.Batches.List(a.batchCaller(r), states, q.page, q.pageSize)
	if err != nil {
		a.writeBatchError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// batchDictionary serves GET /api/v1/batches/dictionary: the endpoints,
// windows, limits, statuses, retention and models a batch is offered with.
func (a *apiHandlers) batchDictionary(w http.ResponseWriter, r *http.Request) {
	if a.d.Batches == nil {
		writeErr(w, http.StatusNotFound, errBatchesUnavailable)
		return
	}
	d, err := a.d.Batches.Dictionary(a.batchCaller(r))
	if err != nil {
		a.writeBatchError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// getBatch serves GET /api/v1/batches/{id}.
func (a *apiHandlers) getBatch(w http.ResponseWriter, r *http.Request) {
	if a.d.Batches == nil {
		writeErr(w, http.StatusNotFound, errBatchesUnavailable)
		return
	}
	b, err := a.d.Batches.Get(a.batchCaller(r), chi.URLParam(r, "id"))
	if err != nil {
		a.writeBatchError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, b)
}

// cancelBatch serves POST /api/v1/batches/{id}/cancel.
func (a *apiHandlers) cancelBatch(w http.ResponseWriter, r *http.Request) {
	if a.d.Batches == nil {
		writeErr(w, http.StatusNotFound, errBatchesUnavailable)
		return
	}
	b, err := a.d.Batches.Cancel(a.batchCaller(r), chi.URLParam(r, "id"))
	if err != nil {
		a.writeBatchError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, b)
}

// createBatch serves POST /api/v1/batches: a multipart form with the input
// file and, optionally, its endpoint (the url its requests ask for when absent).
func (a *apiHandlers) createBatch(w http.ResponseWriter, r *http.Request) {
	if a.d.Batches == nil {
		writeErr(w, http.StatusNotFound, errBatchesUnavailable)
		return
	}
	if mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "multipart/form-data" || params["boundary"] == "" {
		finishRejectedBatchUpload(w, r)
		writeProductError(w, http.StatusBadRequest, ErrorBatchRequestInvalid, "the request must be multipart/form-data with a file field", map[string]any{"field": "file"})
		return
	}
	form, err := r.MultipartReader()
	if err != nil {
		finishRejectedBatchUpload(w, r)
		writeProductError(w, http.StatusBadRequest, ErrorBatchRequestInvalid, "the multipart body cannot be read: "+err.Error(), map[string]any{"field": "file"})
		return
	}
	b, err := a.d.Batches.CreateFromUpload(r.Context(), a.batchCaller(r), form)
	if err != nil {
		finishRejectedBatchUpload(w, r)
		if status, answer := batchRefusal(err); answer != nil {
			writeErr(w, status, answer)
			return
		}
		a.writeBatchError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, b)
}

// downloadBatchFile serves GET /api/v1/batches/{id}/files/{kind}: the
// batch's input, output or error file as JSON Lines.
func (a *apiHandlers) downloadBatchFile(w http.ResponseWriter, r *http.Request) {
	if a.d.Batches == nil {
		writeErr(w, http.StatusNotFound, errBatchesUnavailable)
		return
	}
	kind := chi.URLParam(r, "kind")
	if kind != "input" && kind != "output" && kind != "error" {
		writeProductError(w, http.StatusBadRequest, ErrorBatchRequestInvalid, "kind must be input, output or error", map[string]any{"field": "kind"})
		return
	}
	file, err := a.d.Batches.Download(r.Context(), a.batchCaller(r), chi.URLParam(r, "id"), kind)
	if err != nil {
		if status, answer := batchRefusal(err); answer != nil {
			writeErr(w, status, answer)
			return
		}
		a.writeBatchError(w, err)
		return
	}
	defer file.Body.Close()
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": file.Filename}))
	w.Header().Set("Content-Length", strconv.FormatInt(file.Size, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, file.Body)
}

// finishRejectedBatchUpload keeps an ordinary invalid upload readable to clients
// still sending its body. This is a bounded best effort: oversized or stalled
// uploads are closed rather than allowed to consume unlimited bytes or time.
// Keep the policy aligned with the other Batch HTTP adapter's same helper.
func finishRejectedBatchUpload(w http.ResponseWriter, r *http.Request) {
	if r.Body == nil {
		return
	}
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(time.Now().UTC().Add(5 * time.Second)); err != nil {
		w.Header().Set("Connection", "close")
		return
	}
	_, err := io.CopyN(io.Discard, r.Body, 200<<20)
	if err == io.EOF {
		_ = controller.SetReadDeadline(time.Time{})
		return
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		// The deadline above ended the read and net/http canceled the
		// request's context with it; the client is still there to read
		// the refusal.
		noteServerEndedRead(w)
	}
	w.Header().Set("Connection", "close")
	// net/http closes (and may read) the body after the handler returns.
	// Preserve the bound for that final read as well.
	_ = controller.SetReadDeadline(time.Now().UTC())
}
