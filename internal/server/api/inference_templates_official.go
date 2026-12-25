package api

import (
	"context"
	"errors"
	"io"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
)

// The official inference template catalog (ADR 0040): "check for updates"
// reads it from the distribution channel, an administrator can upload it, and
// both replace the upstream specs the way the embedded catalog does.

// syncInferenceTemplates is the inference template catalog's "check for
// updates": it applies the official catalog package the distribution channel
// publishes (ADR 0040). Any request body is ignored.
func (a *apiHandlers) syncInferenceTemplates(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), updatesTimeout)
	defer cancel()
	fetched, ok := a.channelIndex(ctx, w)
	if !ok {
		return
	}
	catalog := fetched.Index.TemplateCatalog
	if catalog == nil {
		writeNotPublished(w, "template_catalog")
		return
	}
	if catalog.SchemaVersion > inferencecatalog.PackageSchemaVersion {
		writeProductError(w, http.StatusConflict, ErrorUpdateCatalogIncompatible, "the published inference template catalog needs a newer server",
			map[string]any{"schema_version": catalog.SchemaVersion, "supported": inferencecatalog.PackageSchemaVersion})
		return
	}
	raw, ok := a.channelFile(ctx, w, fetched, catalog.File)
	if !ok {
		return
	}
	a.applyOfficialInferenceCatalog(w, r, raw)
}

// uploadOfficialInferenceCatalog applies an official catalog package an
// administrator uploads, for an installation that cannot reach the channel.
// It replaces the upstream catalog exactly as "check for updates" does; a
// user's own templates go through /inference-templates/import instead.
func (a *apiHandlers) uploadOfficialInferenceCatalog(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	a.applyOfficialInferenceCatalog(w, r, raw)
}

// applyOfficialInferenceCatalog replaces the upstream specs with a catalog
// package's and answers the request.
func (a *apiHandlers) applyOfficialInferenceCatalog(w http.ResponseWriter, r *http.Request, raw []byte) {
	applied, err := a.templateLibrary().ApplyOfficial(raw)
	if errors.Is(err, inferencecatalog.ErrMarketEnvelope) {
		a.requireCommunityPreview(w, r, raw)
		return
	}
	if err != nil {
		if inferencecatalog.KindOf(err) == inferencecatalog.KindUnreadable {
			writeOfficialCatalogRejected(w, err)
		} else {
			writeTemplateLibraryErr(w, err)
		}
		return
	}
	skipped := make([]dto.OfficialInferenceCatalogSkipped, len(applied.Skipped))
	for index, item := range applied.Skipped {
		skipped[index] = dto.OfficialInferenceCatalogSkipped{ModelID: item.ModelID, Spec: item.Spec, Reason: item.Reason}
	}
	writeJSON(w, http.StatusOK, dto.OfficialInferenceCatalogResult{Models: applied.Models, PackageDigest: applied.PackageDigest, Version: applied.Version, Skipped: skipped})
}

// writeOfficialCatalogRejected reports an official package this server cannot
// read or validate. Templates are published against the newest server, so the
// usual cause is a field or rule this build predates; the parser's own error
// stays attached for the cases where it is not.
func writeOfficialCatalogRejected(w http.ResponseWriter, err error) {
	writeProductError(w, http.StatusBadRequest, ErrorOfficialCatalogNeedsNewerServer,
		"this inference template catalog requires the latest server: "+err.Error(),
		map[string]any{"error": err.Error()})
}
