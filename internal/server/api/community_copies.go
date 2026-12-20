package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func validCommunityKey(r *http.Request) bool {
	key := r.Header.Get("Idempotency-Key")
	return len(r.Header.Values("Idempotency-Key")) == 1 && len(key) > 0 && len(key) <= 128 &&
		strings.IndexFunc(key, func(c rune) bool { return c < '!' || c > '~' || c == ',' }) < 0
}

func (a *apiHandlers) changeCommunityCopy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !validCommunityKey(r) {
		writeProductError(w, http.StatusBadRequest, messages.ErrorCommunityKey, "invalid idempotency key", nil)
		return
	}
	match := r.Header.Get("If-Match")
	rev, err := strconv.ParseInt(strings.Trim(match, `"`), 10, 64)
	if len(r.Header.Values("If-Match")) != 1 || err != nil || rev < 1 || match != `"`+strconv.FormatInt(rev, 10)+`"` {
		writeProductError(w, http.StatusPreconditionFailed, messages.ErrorCommunityRevision, "expected a strong revision tag", nil)
		return
	}
	if r.Body != nil && r.Body != http.NoBody {
		var empty struct{}
		if !decodeJSONBodyAs(w, r, &empty, jsonBody{Limit: 1024, Optional: true}) {
			return
		}
	}
	caller := a.deploymentCaller(r)
	op := store.CopyMutation{Account: caller.Account, CopyID: chi.URLParam(r, "id"), Revision: rev, Key: r.Header.Get("Idempotency-Key"), Delete: r.Method == http.MethodDelete}
	tenant := a.inTenant(r)
	var result store.CopyResult
	err = a.updateCatalog(func(change *catalogChange) error {
		cached, rel, err := tenant.PrepareCommunityMutation(r.Context(), op)
		if err != nil {
			return err
		}
		if cached != nil {
			result = *cached
			return nil
		}
		var clone *store.InferenceModel
		if !op.Delete {
			clone, err = a.preparePrivateCopy(change, rel)
			if err != nil {
				return err
			}
		}
		result, err = tenant.CommitCommunityMutation(r.Context(), op, clone)
		return err
	})
	if err != nil {
		a.writeCopyError(w, r, err)
		return
	}
	if op.Delete {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusCreated, dto.CommunityCloneResult{TemplateID: int64(result.TemplateID), SpecName: result.SpecName})
}

func (a *apiHandlers) writeCopyError(w http.ResponseWriter, r *http.Request, err error) {
	var busy *store.CommunityInUse
	switch {
	case errors.As(err, &busy):
		var ids []uint
		if canRequest(r, auth.ActionDeploymentsRead) {
			for _, d := range busy.Deployments {
				if d.TenantID == requestTenant(r) {
					ids = append(ids, d.ID)
				}
			}
		}
		writeProductError(w, http.StatusConflict, messages.ErrorCommunityInUse, "market copy is still in use", map[string]any{"deployment_ids": ids})
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, err)
	case errors.Is(err, store.ErrCopyRevision):
		writeProductError(w, http.StatusPreconditionFailed, messages.ErrorCommunityRevision, "copy revision changed", nil)
	case errors.Is(err, store.ErrCopyIdempotency):
		writeProductError(w, http.StatusConflict, messages.ErrorCommunityIdempotency, "idempotency key mismatch", nil)
	case errors.Is(err, store.ErrCommunityConflict), errors.Is(err, store.ErrInferenceCatalogConflict):
		writeProductError(w, http.StatusConflict, messages.ErrorCommunityChanged, "copy changed", nil)
	default:
		communityError(w, err)
	}
}

// Run under the catalog write lock, after commit. Failed cleanup is safe to
// retry at startup. Neither the weight registry nor its files are involved.
func (a *apiHandlers) pruneCommunityFiles() {
	if a.d.CatalogPackages == nil {
		return
	}
	refs, err := a.d.Store.CommunityReceivedDigests()
	if err == nil {
		err = a.d.CatalogPackages.PruneReceived(refs)
	}
	if err != nil && a.d.Log != nil {
		a.d.Log.Warn("prune received market files", "error", err)
	}
}

func refusalManaged() error {
	return productError(messages.ErrorCommunityManaged, "select a single managed copy", nil)
}
