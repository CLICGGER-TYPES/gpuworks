package api

import (
	"errors"
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// errBusinessNotReady is all a probe learns from a server that is not ready.
var errBusinessNotReady = errors.New("business service is not ready")

// ready is anonymous but remains inside the App's ordinary business gates.
// A fixed response exposes no settings, identities, counts, or storage errors.
func (a *apiHandlers) ready(w http.ResponseWriter, r *http.Request) {
	WriteReadiness(w, a.d.Store != nil && a.d.AuthSigner != nil && a.d.Store.CheckBusinessReads(r.Context()) == nil)
}

// WriteReadiness writes readyz's answer: ready, or the fixed 503 a probe
// learns nothing more from. A control-plane member that made its business
// read in the background answers with it.
// Nothing ran for a probe, so not ready is a non-persistent refusal carrying
// X-Gpuworks-Refusal: business_reads_unavailable and Retry-After (ADR 0153
// decision 6); in front of the router it answers as before a handler, as
// WriteError does.
func WriteReadiness(w http.ResponseWriter, ready bool) {
	w.Header().Set("Cache-Control", "no-store")
	if !ready {
		WriteError(w, http.StatusServiceUnavailable,
			messages.Retryable(messages.ErrorServiceUnavailable, proto.ConnectRetryAfterSeconds*time.Second, nil, errBusinessNotReady.Error()).
				Because(proto.RefusalBusinessReadsUnavailable))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}
