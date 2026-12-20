package api

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func (a *apiHandlers) confirmCommunityImport(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || (kind != "application/json" && kind != "multipart/form-data") {
		writeProductError(w, http.StatusUnsupportedMediaType, messages.ErrorCommunityUpload, "expected multipart/form-data or application/json", nil)
		return
	}
	market := a.d.Outside.Marketplace
	if kind == "application/json" && (market == nil || !market.OnlineEnabled()) {
		writeProductError(w, http.StatusForbidden, messages.ErrorCommunityOffline, "online marketplace access disabled", nil)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if !validCommunityKey(r) {
		writeProductError(w, http.StatusBadRequest, messages.ErrorCommunityKey, "invalid idempotency key", nil)
		return
	}
	if len(r.Header.Values("If-Match")) > 1 || (len(r.Header.Values("If-Match")) == 1 && r.Header.Get("If-Match") == "") {
		writeProductError(w, http.StatusPreconditionFailed, messages.ErrorCommunityRevision, "invalid copy precondition", nil)
		return
	}
	if a.d.Outside.Marketplace == nil {
		writeProductError(w, http.StatusInternalServerError, messages.ErrorCommunityUnavailable, "template marketplace unavailable", nil)
		return
	}
	var result dto.CommunityImportResult
	if kind == "application/json" {
		if r.URL.RawQuery != "" {
			writeProductError(w, http.StatusBadRequest, messages.ErrorCommunityRequest, "expected import metadata in the body", nil)
			return
		}
		noteRequestType(r, &dto.CommunityImport{})
		// Preserve the original field names and explicit null for the same
		// strict metadata parser used by multipart confirmations.
		var metadata json.RawMessage
		if !decodeJSONBodyAs(w, r, &metadata, jsonBody{Limit: maxCommunityMetadata}) {
			return
		}
		caller := a.deploymentCaller(r)
		result, err = market.ConfirmOnline(r.Context(), caller.Account, uint(caller.Tenant), communityAccess(r), key, r.Header.Get("If-Match"), metadata, &a.catalogWrite)
	} else {
		upload, ok := readCommunityUpload(w, r, true)
		if !ok {
			return
		}
		result, err = a.commitCommunityFile(r, key, upload)
	}
	if err != nil {
		communityError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// Serialize offline confirmation with other catalog writers and native
// package GC. Neither the upload nor the response holds this lock.
func (a *apiHandlers) commitCommunityFile(r *http.Request, key string, upload communityUpload) (dto.CommunityImportResult, error) {
	caller := a.deploymentCaller(r)
	a.catalogWrite.Lock()
	defer a.catalogWrite.Unlock()
	return a.d.Outside.Marketplace.ConfirmFile(r.Context(), caller.Account, uint(caller.Tenant),
		canRequest(r, auth.ActionDeploymentsCreate), key, r.Header.Get("If-Match"), upload.metadata, upload.file)
}

const maxCommunityMetadata = 64 << 10

type communityUpload struct{ file, metadata []byte }

func readCommunityUpload(w http.ResponseWriter, r *http.Request, confirm bool) (communityUpload, bool) {
	upload, err := communityParts(w, r, confirm)
	if err == nil {
		return upload, true
	}
	var limit *http.MaxBytesError
	if errors.As(err, &limit) {
		writeProductError(w, http.StatusRequestEntityTooLarge, messages.ErrorCommunityTooLarge, "signed upload too large", nil)
	} else if confirm {
		writeProductError(w, http.StatusBadRequest, messages.ErrorCommunityRequest, "expected file and metadata", nil)
	} else {
		writeProductError(w, http.StatusBadRequest, messages.ErrorCommunityUpload, "expected exactly one signed file", nil)
	}
	return communityUpload{}, false
}

// One bounded file and, only on confirmation, one bounded JSON part in
// either order. Do not decode transfer encodings or spool unverified files.
func communityParts(w http.ResponseWriter, r *http.Request, confirm bool) (communityUpload, error) {
	const maxMeta = maxCommunityMetadata
	const maxFile = dto.CommunityMaxArtifactBytes
	var out communityUpload
	r.Body = http.MaxBytesReader(w, r.Body, maxFile+maxMeta+(64<<10))
	reader, err := r.MultipartReader()
	if err != nil {
		return out, err
	}
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return out, err
		}
		if len(part.Header.Values("Content-Transfer-Encoding")) != 0 || len(part.Header.Values("Content-Disposition")) != 1 {
			return out, http.ErrMissingFile
		}
		var target *[]byte
		var limit int64
		switch part.FormName() {
		case "file":
			if part.FileName() == "" {
				return out, http.ErrMissingFile
			}
			target, limit = &out.file, maxFile
		case "metadata":
			if !confirm {
				return out, http.ErrMissingFile
			}
			target, limit = &out.metadata, maxMeta
		default:
			return out, http.ErrMissingFile
		}
		if *target != nil {
			return out, http.ErrMissingFile
		}
		data, err := io.ReadAll(io.LimitReader(part, limit+1))
		if err != nil {
			return out, err
		}
		if int64(len(data)) > limit {
			return out, &http.MaxBytesError{Limit: limit}
		}
		if len(data) == 0 {
			return out, http.ErrMissingFile
		}
		*target = data
	}
	if out.file == nil || (confirm && out.metadata == nil) {
		return out, http.ErrMissingFile
	}
	return out, nil
}
