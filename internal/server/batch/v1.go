package batch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// Authenticate names the caller of a /v1 request from its API key: the
// owner its files and batches are kept under, and the claims of the key's
// account (its role, tenant and the action restrictions in force), which
// every route's action is checked against (V1RouteActions, ADR 0101
// decision 2). The error is ErrInvalidAPIKey when the key is missing or
// invalid, ErrTenantDisabled when its tenant is disabled, ErrUserDisabled
// when its account is disabled, and any other
// error when the key could not be checked; the response has not been
// written.
type Authenticate func(r *http.Request) (Owner, auth.Claims, error)

// ErrInvalidAPIKey is Authenticate's answer for a missing or invalid key.
var ErrInvalidAPIKey = errors.New("invalid or missing API key")

// ErrUserDisabled is Authenticate's answer for a valid key whose account is
// disabled (ADR 0085 decision 7).
var ErrUserDisabled = errors.New("the API key's account is disabled")

// ErrTenantDisabled is Authenticate's answer for a valid key whose tenant is
// disabled, and the repository's for a batch created in a disabled tenant
// (ADR 0100 decision 5).
var ErrTenantDisabled = errors.New("the tenant is disabled")

// tenantDisabled is CreateBatch's refusal in a disabled tenant: no new batch
// is admitted, and the ones admitted before run on.
var tenantDisabled = &Error{Status: 409, Type: "invalid_request_error", Code: CodeTenantDisabled, Message: "this tenant is disabled; ask a platform administrator to enable it"}

// keyCheckRetryAfter is the Retry-After, in seconds, of a request whose key
// could not be checked, as the gateway answers it.
const keyCheckRetryAfter = "2"

// V1Routes is the route inventory of the OpenAI-compatible handler, for the
// test that pins it.
var V1Routes = []string{
	"DELETE /v1/files/{id}",
	"GET /v1/batches",
	"GET /v1/batches/{id}",
	"GET /v1/files",
	"GET /v1/files/{id}",
	"GET /v1/files/{id}/content",
	"POST /v1/batches",
	"POST /v1/batches/{id}/cancel",
	"POST /v1/files",
}

// V1RouteActions is the action of every route of V1Routes (ADR 0101
// decision 2): the writes submit a batch (a file is only a batch's input),
// the rest read. Both are a member's: anyone holding a key submits, unlike
// the console's batches.create.
var V1RouteActions = map[string]auth.Action{
	"DELETE /v1/files/{id}":        auth.ActionBatchesSubmit,
	"GET /v1/batches":              auth.ActionBatchesRead,
	"GET /v1/batches/{id}":         auth.ActionBatchesRead,
	"GET /v1/files":                auth.ActionBatchesRead,
	"GET /v1/files/{id}":           auth.ActionBatchesRead,
	"GET /v1/files/{id}/content":   auth.ActionBatchesRead,
	"POST /v1/batches":             auth.ActionBatchesSubmit,
	"POST /v1/batches/{id}/cancel": auth.ActionBatchesSubmit,
	"POST /v1/files":               auth.ActionBatchesSubmit,
}

// V1Handler serves /v1/files and /v1/batches. Every route authenticates with
// auth first and answers in OpenAI's error shape.
func (s *Service) V1Handler(auth Authenticate) http.Handler {
	h := &v1{s: s, auth: auth}
	r := chi.NewRouter()
	r.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		writeV1Error(w, notFound("not_found", "Unknown request URL"))
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		writeV1Error(w, &Error{Status: 405, Type: "invalid_request_error", Code: "method_not_allowed", Message: "Method not allowed"})
	})
	r.Use(h.authenticate)
	route := func(method, pattern string, fn http.HandlerFunc) {
		r.Method(method, pattern, mayTake(V1RouteActions[method+" "+pattern], fn))
	}
	route(http.MethodPost, "/v1/files", h.uploadFile)
	route(http.MethodGet, "/v1/files", h.listFiles)
	route(http.MethodGet, "/v1/files/{id}", h.getFile)
	route(http.MethodGet, "/v1/files/{id}/content", h.fileContent)
	route(http.MethodDelete, "/v1/files/{id}", h.deleteFile)
	route(http.MethodPost, "/v1/batches", h.createBatch)
	route(http.MethodGet, "/v1/batches", h.listBatches)
	route(http.MethodGet, "/v1/batches/{id}", h.getBatch)
	route(http.MethodPost, "/v1/batches/{id}/cancel", h.cancelBatch)
	return r
}

// mayTake serves next when the key's account may take act (auth.Claims.May:
// its role ceiling and the action restrictions), and answers 403
// ACTION_NOT_ALLOWED with the action otherwise, so a restricted account
// cannot reach with its API key what it may not do in the console.
// Without restrictions every key's account may: batches.read and
// batches.submit are a member's actions of tenant scope.
func mayTake(act auth.Action, next http.Handler) http.Handler {
	if !act.Valid() {
		panic("batch: a /v1 route without an action in V1RouteActions")
	}
	refusal := &Error{Status: http.StatusForbidden, Type: "permission_error", Code: messages.ErrorActionNotAllowed,
		Message: "this API key's account may not take action " + act.Name(), Params: map[string]any{"action": act.Name()}}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if claims, _ := r.Context().Value(claimsKey{}).(auth.Claims); !claims.May(act) {
			writeV1Error(w, refusal)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type v1 struct {
	s    *Service
	auth Authenticate
}

type (
	ownerKey  struct{}
	claimsKey struct{}
)

func (h *v1) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		owner, claims, err := h.auth(r)
		if errors.Is(err, ErrInvalidAPIKey) {
			writeV1Error(w, &Error{Status: 401, Type: "invalid_request_error", Code: "invalid_api_key", Message: "invalid or missing API key"})
			return
		}
		if errors.Is(err, ErrTenantDisabled) {
			writeV1Error(w, &Error{Status: 403, Type: "permission_error", Code: CodeTenantDisabled, Message: "this tenant is disabled; ask a platform administrator to enable it"})
			return
		}
		if errors.Is(err, ErrUserDisabled) {
			writeV1Error(w, &Error{Status: 403, Type: "permission_error", Code: "user_disabled", Message: "this account is disabled; ask an administrator to enable it"})
			return
		}
		if err != nil {
			// Not a refused key: the store could not check it (the gateway
			// logs why). The request is safe to send again.
			w.Header().Set("Retry-After", keyCheckRetryAfter)
			writeV1Error(w, &Error{Status: 503, Type: "server_error", Code: "service_unavailable", Message: "the API key could not be checked right now; send the request again"})
			return
		}
		ctx := context.WithValue(context.WithValue(r.Context(), ownerKey{}, owner), claimsKey{}, claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (h *v1) owner(r *http.Request) Owner {
	owner, _ := r.Context().Value(ownerKey{}).(Owner)
	return owner
}

// v1Error is OpenAI's error object, plus the line of an input file a
// validation error is about.
type v1Error struct {
	Message string         `json:"message"`
	Type    string         `json:"type"`
	Param   *string        `json:"param"`
	Code    *string        `json:"code"`
	Params  map[string]any `json:"params,omitempty"`
	Line    int            `json:"line,omitempty"`
}

func writeV1Error(w http.ResponseWriter, e *Error) {
	writeJSON(w, e.Status, map[string]v1Error{"error": {
		Message: e.Message, Type: e.Type, Param: nonEmpty(e.Param), Code: nonEmpty(e.Code), Params: e.Params, Line: e.Line,
	}})
}

// fail answers err: a refusal as itself, anything else as a server error,
// logged with the request it failed, since the client sees no detail.
func (h *v1) fail(w http.ResponseWriter, r *http.Request, err error) {
	var e *Error
	if errors.As(err, &e) {
		writeV1Error(w, e)
		return
	}
	h.s.cfg.Log.Error("batch: request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	writeV1Error(w, &Error{Status: 500, Type: "server_error", Code: "internal_error", Message: "internal error"})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// uploadFile serves POST /v1/files: a multipart body with the file and its
// purpose, streamed to disk while it is validated.
func (h *v1) uploadFile(w http.ResponseWriter, r *http.Request) {
	mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/form-data" || params["boundary"] == "" {
		finishRejectedBatchUpload(w, r)
		writeV1Error(w, invalid("invalid_content_type", "", "the request must be multipart/form-data with the fields file and purpose"))
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		finishRejectedBatchUpload(w, r)
		writeV1Error(w, invalid("invalid_multipart", "", "the multipart body cannot be read: "+err.Error()))
		return
	}
	file, err := h.s.UploadMultipart(r.Context(), h.owner(r), mr)
	if err != nil {
		finishRejectedBatchUpload(w, r)
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toWireFile(file))
}

// UploadMultipart reads a multipart upload with a file and a purpose of
// "batch", in either order, and stores the file.
func (s *Service) UploadMultipart(ctx context.Context, owner Owner, mr *multipart.Reader) (File, error) {
	var (
		purpose string
		saved   *File
	)
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			s.discard(owner, saved)
			return File{}, invalid("invalid_multipart", "", "the multipart body cannot be read: "+err.Error())
		}
		switch part.FormName() {
		case "purpose":
			raw, _ := io.ReadAll(io.LimitReader(part, 64))
			purpose = strings.TrimSpace(string(raw))
			if purpose != PurposeBatch {
				s.discard(owner, saved)
				return File{}, invalid("invalid_purpose", "purpose", `purpose must be "batch"`)
			}
		case "file":
			if saved != nil {
				s.discard(owner, saved)
				return File{}, invalid("invalid_multipart", "file", "the request has more than one file")
			}
			rpccontext.MarkOutcomeUnknown(ctx)
			f, err := s.Upload(ctx, owner, part.FileName(), part)
			if err != nil {
				return File{}, err
			}
			saved = &f
		}
	}
	if saved == nil {
		return File{}, invalid("missing_required_parameter", "file", "file is required")
	}
	if purpose != PurposeBatch {
		s.discard(owner, saved)
		return File{}, invalid("missing_required_parameter", "purpose", `purpose is required and must be "batch"`)
	}
	return *saved, nil
}

func (s *Service) discard(owner Owner, f *File) {
	if f != nil {
		_ = s.DeleteFile(owner, f.ID)
	}
}

func queryLimit(r *http.Request, def, max int) (int, *Error) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > max {
		return 0, invalid("invalid_limit", "limit", "limit must be between 1 and "+strconv.Itoa(max))
	}
	return n, nil
}

func queryOrder(r *http.Request) *Error {
	if o := r.URL.Query().Get("order"); o != "" && o != "desc" {
		return invalid("invalid_order", "order", `only order "desc" (newest first) is supported`)
	}
	return nil
}

func (h *v1) listFiles(w http.ResponseWriter, r *http.Request) {
	limit, lerr := queryLimit(r, 10000, 10000)
	if lerr == nil {
		lerr = queryOrder(r)
	}
	purpose := r.URL.Query().Get("purpose")
	if lerr == nil && purpose != "" && purpose != PurposeBatch && purpose != PurposeOutput {
		lerr = invalid("invalid_purpose", "purpose", "purpose must be batch or batch_output")
	}
	if lerr != nil {
		writeV1Error(w, lerr)
		return
	}
	files, more, err := h.s.ListFiles(h.owner(r), purpose, r.URL.Query().Get("after"), limit)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := wireFileList{Object: "list", Data: make([]wireFile, 0, len(files)), HasMore: more}
	for _, f := range files {
		out.Data = append(out.Data, toWireFile(f))
	}
	if len(files) > 0 {
		out.FirstID, out.LastID = &files[0].ID, &files[len(files)-1].ID
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *v1) getFile(w http.ResponseWriter, r *http.Request) {
	f, err := h.s.File(h.owner(r), chi.URLParam(r, "id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toWireFile(f))
}

func (h *v1) fileContent(w http.ResponseWriter, r *http.Request) {
	f, fh, err := h.s.OpenFile(r.Context(), h.owner(r), chi.URLParam(r, "id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	defer fh.Close()
	w.Header().Set("Content-Type", "application/jsonl")
	w.Header().Set("Content-Length", strconv.FormatInt(f.Bytes, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, fh)
}

func (h *v1) deleteFile(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	rpccontext.MarkOutcomeUnknown(r.Context())
	if err := h.s.DeleteFile(h.owner(r), id); err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, wireFileDeleted{ID: id, Object: "file", Deleted: true})
}

type createBatchBody struct {
	InputFileID      string            `json:"input_file_id"`
	Endpoint         string            `json:"endpoint"`
	CompletionWindow string            `json:"completion_window"`
	Metadata         map[string]string `json:"metadata"`
	// Model is a gpuworks extension: the served name every request is sent to.
	Model string `json:"model"`
}

func (h *v1) createBatch(w http.ResponseWriter, r *http.Request) {
	var body createBatchBody
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(&body); err != nil {
		writeV1Error(w, invalid("invalid_json", "", "the body is not valid JSON of the batch request: "+err.Error()))
		return
	}
	// A key's batch runs at the batch class: the key's binding says what its
	// own requests may ask for, and the OpenAI request names no class.
	rpccontext.MarkOutcomeUnknown(r.Context())
	b, err := h.s.CreateBatch(h.owner(r), CreateRequest{
		InputFileID: body.InputFileID, Endpoint: body.Endpoint, CompletionWindow: body.CompletionWindow, Metadata: body.Metadata, Model: body.Model,
	})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toWireBatch(b))
}

func (h *v1) getBatch(w http.ResponseWriter, r *http.Request) {
	b, err := h.s.Batch(h.owner(r), chi.URLParam(r, "id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toWireBatch(b))
}

func (h *v1) listBatches(w http.ResponseWriter, r *http.Request) {
	limit, lerr := queryLimit(r, 20, 100)
	if lerr == nil {
		lerr = queryOrder(r)
	}
	if lerr != nil {
		writeV1Error(w, lerr)
		return
	}
	batches, more, err := h.s.ListBatches(h.owner(r), r.URL.Query().Get("after"), limit)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := wireBatchList{Object: "list", Data: make([]wireBatch, 0, len(batches)), HasMore: more}
	for _, b := range batches {
		out.Data = append(out.Data, toWireBatch(b))
	}
	if len(batches) > 0 {
		out.FirstID, out.LastID = &batches[0].ID, &batches[len(batches)-1].ID
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *v1) cancelBatch(w http.ResponseWriter, r *http.Request) {
	rpccontext.MarkOutcomeUnknown(r.Context())
	b, err := h.s.Cancel(h.owner(r), chi.URLParam(r, "id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toWireBatch(b))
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

// noteServerEndedRead tells the writers in w's chain that record it (the
// access log) that the server ended the request body's read itself, so the
// context net/http canceled with that read is not taken for a client that
// went away. The API's helper of the same name does the same for its
// writers.
func noteServerEndedRead(w http.ResponseWriter) {
	for w != nil {
		if ender, ok := w.(interface{ NoteServerEndedRead() }); ok {
			ender.NoteServerEndedRead()
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = unwrapper.Unwrap()
	}
}
