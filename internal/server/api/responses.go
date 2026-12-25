package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func writeJSON(w http.ResponseWriter, code int, v any) {
	if resp, ok := v.(*dto.EvaluateResponse); ok {
		prepareEvaluateResponse(w, resp)
	}
	// Encoding can fail for persisted RawMessage values, before any bytes
	// reach the writer. Do not commit a successful status until it succeeds.
	body, err := json.Marshal(v)
	if err != nil {
		code = http.StatusInternalServerError
		body = []byte(`{"code":"` + ErrorResponseEncodingFailed + `","error":"response data could not be encoded as JSON"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(append(body, '\n'))
}

// WriteError answers err as the API does: a product error with its stable
// code and params, any other error with its text and its status's generic
// code (messages.GenericErrorCode). It is for a handler in
// front of the router (the experience environment's guard), so a refusal
// there reads like one from the API. Nothing behind the router ran yet, so it
// answers as before the handler (ADR 0147 decision 3 B).
func WriteError(w http.ResponseWriter, status int, err error) {
	if requestScopeOf(w) == nil {
		w = &requestScope{ResponseWriter: w}
	}
	writeErr(w, status, err)
}

func writeErr(w http.ResponseWriter, code int, err error) { writeErrWith(w, code, err, nil) }

// writeErrWith is writeErr with extra top-level fields beside the code,
// text and params, for a refusal that carries what the client needs to
// show (the impact of an unconfirmed plugin uninstall).
func writeErrWith(w http.ResponseWriter, code int, err error, extra map[string]any) {
	writeErrAnswer(w, code, err, extra, false)
}

// writeDeclaredErr passes on a plugin's own product error with the status
// the plugin answered, 503 included: the plugin's 503 is its own statement
// that nothing ran, so it is not rewritten to an unknown outcome, whatever
// the request's ledger holds (ADR 0147 decision 2).
func writeDeclaredErr(w http.ResponseWriter, code int, err *messages.ProductError) {
	writeErrAnswer(w, code, err, nil, true)
}

func writeErrAnswer(w http.ResponseWriter, code int, err error, extra map[string]any, declared bool) {
	scope := requestScopeOf(w)
	scope.noteOutcome(err, declared)
	if scope.clientLeft() {
		// The client went away: no code, no refusal, no body. The access
		// log records client_closed (ADR 0147 decision 3 B).
		return
	}
	// A refusal decides its own answer whatever status the handler passed:
	// the request did not run here (ADR 0147 decision 2), unless it may
	// have changed something before the refusal, and then its outcome is
	// unknown (decision 3 B).
	var refusal *messages.Refusal
	if errors.As(err, &refusal) {
		if scope.refusalStands(refusal.Code()) {
			w.Header().Set(usageErrorHeader, refusal.Code())
			noteProductError(w, refusal.Code(), notedWithCause(refusal.Params(), err))
			messages.WriteRefusal(w, refusal)
			return
		}
		err, code = outcomeUnknownAfter(refusal), http.StatusInternalServerError
	}
	if code == http.StatusServiceUnavailable && !declared {
		// Only a refusal, or a plugin's own declared 503, is a 503: the
		// entry and the client send a 503 again, and nothing else says this
		// request did not run (ADR 0147 decision 2). A Retry-After or
		// refusal header a handler set for it goes too.
		code = http.StatusInternalServerError
		w.Header().Del("Retry-After")
		w.Header().Del(proto.RefusalHeader)
	}
	var productErr *messages.ProductError
	if !errors.As(err, &productErr) && store.IsStorageFull(err) {
		// Which write it was matters less than where the room ran out: the
		// server's own disk, which no retry or input fixes.
		err = messages.WrapProductError(ErrorServerStorageFull, "the server's disk is full; free space on the server host and retry: "+err.Error(), serverStorageParams(w), err)
		code = http.StatusInsufficientStorage
	}
	if outcomeUnknown(err) {
		// The write may have taken effect: never a 503 the entry or a
		// client would send again, whatever the handler passed (ADR 0147
		// decision 1). The client reads back before doing it again.
		code = http.StatusInternalServerError
		w.Header().Del("Retry-After")
		w.Header().Del(proto.RefusalHeader)
	}
	response := map[string]any{"error": err.Error()}
	report := boundedDiagnosticReport(diagnosticsFromError(err))
	if report != nil {
		response["diagnostics"] = report
	}
	// An error without a code of its own gets its status's generic code, so
	// every error response has one; its text keeps the detail.
	errorCode, errorParams := messages.HTTPErrorCode(code, err)
	response["code"] = errorCode
	w.Header().Set(usageErrorHeader, errorCode)
	if len(errorParams) > 0 {
		response["params"] = errorParams
	}
	noted := errorParams
	if summary := diagnosticLogSummary(report); summary != nil {
		noted = make(map[string]any, len(errorParams)+1)
		for key, value := range errorParams {
			noted[key] = value
		}
		noted["diagnostics"] = summary
	}
	if outcomeUnknown(err) {
		noted = notedWithCause(noted, err)
	}
	for key, value := range extra {
		response[key] = value
	}
	noteProductError(w, errorCode, noted)
	writeJSON(w, code, response)
}

// notedWithCause is params with the text of the cause behind a cluster
// answer under "cause", for the server's access log only: the wire carries
// the code and its fixed text, never what the database or the network said
// (messages.Cause).
func notedWithCause(params map[string]any, err error) map[string]any {
	cause := messages.Cause(err)
	if cause == nil {
		return params
	}
	noted := make(map[string]any, len(params)+1)
	for key, value := range params {
		noted[key] = value
	}
	noted["cause"] = cause.Error()
	return noted
}

// serverStorageParams are SERVER_STORAGE_FULL's params: the data directory
// and its filesystem's size and room, read with statfs, which writes nothing
// and so still answers on a full disk. Nil when no writer in w's chain knows
// the directory.
func serverStorageParams(w http.ResponseWriter) map[string]any {
	dir := ""
	for w != nil && dir == "" {
		if d, ok := w.(serverDataDirWriter); ok {
			dir = d.ServerDataDir()
			break
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		w = unwrapper.Unwrap()
	}
	if dir == "" {
		return nil
	}
	params := map[string]any{"path": dir}
	if total, avail, err := diagnostics.FilesystemUsage(dir); err == nil {
		params["total_bytes"], params["available_bytes"] = total, avail
	}
	return params
}

// serverDataDirWriter is a response writer that knows the answering server's
// data directory (the server's access log).
type serverDataDirWriter interface {
	ServerDataDir() string
}

// productErrorNoter is a response writer that records the product error a
// response carries: the server's access log, which writes the code and its
// parameters on the request's line, so a refusal's reason outlives the
// response the client may have dismissed.
type productErrorNoter interface {
	NoteProductError(code string, params map[string]any)
}

// credentialNoter is a response writer that records the credential a
// request used: the server's access log, which writes it on the request's
// line next to the client address. signIn marks a request that opened the
// session it names, whose line carries the address whatever the method.
type credentialNoter interface {
	NoteCredential(ref string, signIn bool)
}

// noteCredential hands ref to the first writer in w's wrapping chain that
// records it.
func noteCredential(w http.ResponseWriter, ref string, signIn bool) {
	for w != nil {
		if noter, ok := w.(credentialNoter); ok {
			noter.NoteCredential(ref, signIn)
			return
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = unwrapper.Unwrap()
	}
}

// noteProductError hands code and params to the first writer in w's wrapping
// chain that records them.
func noteProductError(w http.ResponseWriter, code string, params map[string]any) {
	for w != nil {
		if noter, ok := w.(productErrorNoter); ok {
			noter.NoteProductError(code, params)
			return
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = unwrapper.Unwrap()
	}
}

// errStreamingUnsupported answers a streaming route whose response writer
// cannot flush.
var errStreamingUnsupported = errors.New("streaming unsupported")

// outcomeUnknown is CLUSTER_WRITE_OUTCOME_UNKNOWN: a write that may have
// committed.
func outcomeUnknown(err error) bool {
	var product *messages.ProductError
	return errors.As(err, &product) && product.Code() == messages.ErrorClusterWriteOutcomeUnknown
}
