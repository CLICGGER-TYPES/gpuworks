//go:build linux && dqlite

package materials

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// A member that stops, or withdraws its material requests, while it takes a
// push answers that it reached no verdict, with a code, instead of a 422, an
// empty 200 or an unlabelled 503 the sender would take as a verdict (ADR 0148
// decision 9, GWKS-1094).

// withdrawn answers whether this member stopped taking r: its material
// requests were withdrawn, or r's context ended, which a withdrawal also
// does.
func (t *RequestTracker) withdrawn(r *http.Request) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed || r.Context().Err() != nil
}

// RefuseMaterialTransferInterrupted answers a push of digest this member
// stopped taking: 503 labelled as reaching no verdict, with
// MATERIAL_TRANSFER_INTERRUPTED in its header and, with its digest, in the
// body.
func RefuseMaterialTransferInterrupted(w http.ResponseWriter, digest string) {
	w.Header().Set(MaterialRefusalHeader, MaterialRefusalInterrupted)
	w.Header().Set(ManifestRefusalHeader, messages.ErrorMaterialTransferInterrupted)
	messages.WriteHTTPError(w, http.StatusServiceUnavailable, messages.NewProductError(messages.ErrorMaterialTransferInterrupted,
		"material transfer interrupted", map[string]any{"digest": digest}))
}

// refuseMaterialRequestWithdrawn answers a request a withdrawn tracker did
// not run: 503 labelled as reaching no verdict.
func refuseMaterialRequestWithdrawn(w http.ResponseWriter) {
	w.Header().Set(MaterialRefusalHeader, MaterialRefusalInterrupted)
	http.Error(w, "material requests are closed", http.StatusServiceUnavailable)
}
