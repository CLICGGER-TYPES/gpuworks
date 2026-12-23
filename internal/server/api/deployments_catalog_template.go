package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// CatalogTemplates writes a running deployment as an inference template. The
// implementation (internal/server/app) reads the deployment, sends the
// smallest request each cheap operation takes and builds the template with
// package templateexport; see docs/how-to/save-deployment-as-template.md.
type CatalogTemplates interface {
	// Export answers store.ErrNotFound for an unknown deployment and a
	// messages.ErrorTemplateExportUnavailable or deploy.ErrorLaunchNotExportable
	// product error for one a spec cannot describe. redactSecrets redacts
	// the secrets of the launch arguments, for a caller who may not read
	// them, and readsTemplates says whether the caller may read the template
	// catalog: only then does a redacted export keep a value it shows.
	Export(ctx context.Context, deploymentID uint, includeEnv []string, redactSecrets, readsTemplates bool) (dto.CatalogTemplateExport, error)
}

// exportCatalogTemplate answers POST /deployments/{id}/catalog-template. Anyone
// who can see the deployment may export it; saving the result into the
// catalog is the import, which stays an administrator's. Naming env keys to
// keep asks for their values, which only a caller who may edit the deployment
// reads (requireLaunchSecrets).
func (a *apiHandlers) exportCatalogTemplate(w http.ResponseWriter, r *http.Request) {
	if a.d.CatalogTemplates == nil {
		http.NotFound(w, r)
		return
	}
	var body dto.CatalogTemplateExportRequest
	if !decodeJSONBodyAs(w, r, &body, jsonBody{Limit: 64 << 10, Optional: true}) {
		return
	}
	if len(body.IncludeEnv) > 0 && !a.requireLaunchSecrets(w, r) {
		return
	}
	// The export reads the deployment by id across tenants, so it is read in
	// the caller's tenant first: another tenant's answers as a missing one
	// does (ADR 0099 decision 6).
	id := parseUint(chi.URLParam(r, "id"))
	dep, err := a.inTenant(r).Deployment(id)
	if err != nil {
		writeCatalogTemplateError(w, err)
		return
	}
	// The deployment was just read, so what is missing here is its template:
	// deleted from the catalog, which the export refuses with its own reason,
	// or another account's, whose copy the caller may read but not save.
	origin, err := a.inTenant(r).DeploymentProvenance(a.deploymentCaller(r).Account, id)
	readOnly := errors.Is(err, store.ErrNotFound)
	if err != nil && !readOnly {
		writeCatalogTemplateError(w, err)
		return
	}
	// Reject a packaged export before probing the running deployment. The
	// pinned selection, not the current catalog, owns its attachments.
	if !canRequest(r, auth.ActionTemplatesManage) {
		selection, err := deploy.DecodeCatalogSelection([]byte(dep.CatalogSelectionSnapshot))
		if err != nil {
			writeCatalogTemplateError(w, err)
			return
		}
		if len(selection.RuntimeAssets) > 0 && !a.requireAction(w, r, auth.ActionTemplatesManage) {
			return
		}
	}
	// Not canRequest: the assistant reads the template catalog as well.
	claims, ok := a.claimsFromRequest(r)
	readsTemplates := ok && claims.Offers(auth.ActionTemplatesRead)
	out, err := a.d.CatalogTemplates.Export(r.Context(), id, body.IncludeEnv, !a.readsLaunchSecrets(r), readsTemplates)
	if err != nil {
		writeCatalogTemplateError(w, err)
		return
	}
	// The exporter loads its own snapshot. Guard against a change between reads.
	if len(out.Package) > 0 && !a.requireAction(w, r, auth.ActionTemplatesManage) {
		return
	}
	if readOnly {
		out.Managed, out.Saveable = true, false
	}
	if origin != nil {
		out.Managed = true
		if out.Saveable {
			if out.SaveDigest == "" || a.d.AuthSigner == nil {
				writeCatalogTemplateError(w, store.ErrCommunityConflict)
				return
			}
			out.SaveToken = a.d.AuthSigner.CatalogSaveToken(a.deploymentCaller(r).Account, store.DeploymentSaveKey(dep, origin), out.SaveDigest)
		}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, out)
}

func writeCatalogTemplateError(w http.ResponseWriter, err error) {
	var refusal *messages.Refusal
	var product *messages.ProductError
	switch {
	case errors.As(err, &refusal):
		writeErr(w, http.StatusServiceUnavailable, err)
	case errors.Is(err, store.ErrCommunityConflict):
		writeErr(w, http.StatusConflict, refusalManaged())
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, err)
	case errors.As(err, &product) && (product.Code() == messages.ErrorTemplateExportUnavailable || product.Code() == deploy.ErrorLaunchNotExportable):
		writeErr(w, http.StatusConflict, err)
	case inferencecatalog.KindOf(err) == inferencecatalog.KindInvalid:
		writeTemplateLibraryErr(w, err)
	default:
		writeErr(w, http.StatusInternalServerError, err)
	}
}
