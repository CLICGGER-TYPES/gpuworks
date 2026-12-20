package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func (a *apiHandlers) communityRoutes(r chi.Router) {
	r.Get("/community/plans", a.communityPlans)
	r.Get("/community/plans/{plan_id}", a.communityPlanDetail)
	r.Get("/community/copies", a.communityCopies)
	r.Post("/community/imports/resolve-link", a.resolveCommunityLink)
	r.Post("/community/imports/preview", a.previewCommunityImport)
	r.Post("/community/imports", a.confirmCommunityImport)
	r.Post("/community/copies/{id}/clone", a.changeCommunityCopy)
	r.Delete("/community/stages/{id}", a.cancelCommunityStage)
	r.Delete("/community/copies/{id}", a.changeCommunityCopy)
}

func (a *apiHandlers) communityPlans(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if a.d.Outside.Marketplace == nil {
		writeProductError(w, http.StatusForbidden, messages.ErrorCommunityOffline, "online marketplace access disabled", nil)
		return
	}
	q, paged, err := parseCatalogQuery(r.URL.RawQuery)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if paged {
		out, err := a.d.Outside.Marketplace.CatalogPage(r.Context(), q, communityAccess(r))
		if err != nil {
			communityError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	out, err := a.d.Outside.Marketplace.ListPlans(r.Context(), q.Hub, q.Q)
	if err != nil {
		communityError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *apiHandlers) cancelCommunityStage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	a.catalogWrite.Lock()
	defer a.catalogWrite.Unlock()
	if err := a.inTenant(r).CancelCommunityStage(r.Context(), a.deploymentCaller(r).Account, chi.URLParam(r, "id")); err != nil {
		communityError(w, err)
		return
	}
	if a.d.CatalogPackages != nil {
		if refs, err := a.d.Store.CommunityReceivedDigests(); err == nil {
			if err := a.d.CatalogPackages.PruneReceived(refs); err != nil && a.d.Log != nil {
				a.d.Log.Warn("defer cleanup of deployment originals", "error", err)
			}
		}
		a.pruneUnreferencedCatalogPackages()
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *apiHandlers) communityCopies(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	rows, err := a.d.Store.CommunityCopies(r.Context())
	if err != nil {
		communityError(w, err)
		return
	}
	items := make([]dto.CommunityCopy, 0, len(rows))
	selected := r.URL.Query().Get("copy_id")
	for _, c := range rows {
		if selected != "" && selected != c.CopyID {
			continue
		}
		source := "community"
		if c.PublisherKind == "official" {
			source = "official"
		}
		items = append(items, dto.CommunityCopy{
			CanDeploy: canRequest(r, auth.ActionDeploymentsCreate), CopyID: c.CopyID, Revision: c.Revision, TemplateID: c.TemplateID, LocalSpecName: c.LocalSpecName,
			CommunityPlan: dto.CommunityPlan{
				CommunityRelease: dto.CommunityRelease{Hub: c.HubID, PlanID: c.PlanID, ReleaseID: c.ReleaseID},
				PublisherID:      c.PublisherID, Source: source, ModelKey: c.ModelKey, SpecName: c.OriginalSpecName, Version: c.Version, ManifestSHA: c.ManifestSHA, FileSHA: c.ReceivedFileSHA,
			},
		})
		if selected != "" && a.d.CatalogPackages != nil && a.d.Outside.Marketplace != nil {
			raw, err := a.d.CatalogPackages.ReadReceived(c.ReceivedFileSHA, dto.CommunityMaxArtifactBytes)
			if err != nil {
				communityError(w, err)
				return
			}
			caller := a.deploymentCaller(r)
			review, _, err := a.d.Outside.Marketplace.PreviewFile(r.Context(), caller.Account, uint(caller.Tenant), items[len(items)-1].CanDeploy, raw)
			if err != nil {
				communityError(w, err)
				return
			}
			item := &items[len(items)-1]
			if review.CommunityPlan != item.CommunityPlan || review.ExpectedLocalReleaseID == nil || *review.ExpectedLocalReleaseID != c.ReleaseID {
				writeProductError(w, http.StatusConflict, messages.ErrorCommunityChanged, "local version changed", nil)
				return
			}
			item.Files, item.Risks, item.YAML, item.Image, item.Weights = review.Files, review.Risks, review.YAML, review.Image, review.Weights
		}
	}
	if market := a.d.Outside.Marketplace; market != nil {
		market.AnnotateCopies(r.Context(), items)
	}
	writeJSON(w, http.StatusOK, dto.NewList(items))
}

func (a *apiHandlers) resolveCommunityLink(w http.ResponseWriter, r *http.Request) {
	market := a.d.Outside.Marketplace
	if market == nil || !market.OnlineEnabled() {
		writeProductError(w, http.StatusForbidden, messages.ErrorCommunityOffline, "online marketplace access disabled", nil)
		return
	}
	invalid := func(w http.ResponseWriter, _ error) {
		writeProductError(w, http.StatusBadRequest, messages.ErrorCommunityLinkInvalid, "invalid market import link", nil)
	}
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || kind != "application/json" || len(r.Header.Values("Content-Type")) != 1 || r.URL.RawQuery != "" || r.URL.ForceQuery {
		invalid(w, nil)
		return
	}
	// Reject duplicates in the common decoder and preserve exact key spelling
	// for the market contract. Never echo field names or pasted values.
	noteRequestType(r, &dto.CommunityResolveLinkRequest{})
	var raw json.RawMessage
	if !decodeJSONBodyAs(w, r, &raw, jsonBody{Limit: 4096, Invalid: invalid, RedactFields: true}) {
		return
	}
	ref, err := market.ResolveLink(raw)
	if err != nil {
		communityError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ref)
}

func (a *apiHandlers) previewCommunityImport(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || (kind != "multipart/form-data" && kind != "application/json") {
		writeProductError(w, http.StatusUnsupportedMediaType, messages.ErrorCommunityUpload, "expected multipart/form-data or application/json", nil)
		return
	}
	caller := a.deploymentCaller(r)
	market := a.d.Outside.Marketplace
	var preview dto.CommunityPreview
	var revision int64
	if kind == "application/json" {
		var ref dto.CommunityRelease
		if !decodeJSONBodyAs(w, r, &ref, jsonBody{Limit: 4096}) {
			return
		}
		if ref.Hub == "" || ref.PlanID == "" || ref.ReleaseID == "" || r.URL.RawQuery != "" {
			writeProductError(w, http.StatusBadRequest, messages.ErrorCommunityRequest, "expected one hub, plan and release in the request body", nil)
			return
		}
		if market == nil || !market.OnlineEnabled() {
			writeProductError(w, http.StatusForbidden, messages.ErrorCommunityOffline, "online marketplace access disabled", nil)
			return
		}
		preview, revision, err = market.PreviewOnline(r.Context(), caller.Account, uint(caller.Tenant), ref, communityAccess(r))
	} else {
		if market == nil {
			writeProductError(w, http.StatusInternalServerError, messages.ErrorCommunityUnavailable, "template marketplace unavailable", nil)
			return
		}
		upload, ok := readCommunityUpload(w, r, false)
		if !ok {
			return
		}
		preview, revision, err = market.PreviewFile(r.Context(), caller.Account, uint(caller.Tenant), canRequest(r, auth.ActionDeploymentsCreate), upload.file)
	}
	if err != nil {
		communityError(w, err)
		return
	}
	if preview.ExpectedLocalReleaseID != nil {
		w.Header().Set("ETag", fmt.Sprintf(`"%d"`, revision))
	}
	if preview.ResolutionSource != "" {
		w.Header().Set("X-Community-Resolution", preview.ResolutionSource)
	}
	writeJSON(w, http.StatusOK, preview)
}

// The generic import and evaluation endpoints have no confirmation contract.
// Verify the original upload but never issue an implicit approval or treat a
// failed signature as a private template, even for overwrite requests.
func (a *apiHandlers) requireCommunityPreview(w http.ResponseWriter, r *http.Request, raw []byte) {
	w.Header().Set("Cache-Control", "no-store")
	if !a.requireAction(w, r, auth.ActionTemplatesManage) {
		return
	}
	if len(raw) > dto.CommunityMaxArtifactBytes {
		writeProductError(w, http.StatusRequestEntityTooLarge, messages.ErrorCommunityTooLarge, "signed upload too large", nil)
		return
	}
	if a.d.Outside.Marketplace == nil {
		writeProductError(w, http.StatusInternalServerError, messages.ErrorCommunityUnavailable, "template marketplace unavailable", nil)
		return
	}
	caller := a.deploymentCaller(r)
	if _, _, err := a.d.Outside.Marketplace.PreviewFile(r.Context(), caller.Account, uint(caller.Tenant), canRequest(r, auth.ActionDeploymentsCreate), raw); err != nil {
		communityError(w, err)
		return
	}
	writeProductError(w, http.StatusConflict, messages.ErrorCommunityReview, "preview and confirm the original file in the marketplace import", nil)
}

func communityError(w http.ResponseWriter, err error) {
	// Only a typed refusal promises that the operation did not run. Keep
	// the original error for the shared write-outcome check (ADR 0147).
	var refusal *messages.Refusal
	if errors.As(err, &refusal) || outcomeUnknown(err) {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	var product *messages.ProductError
	if !errors.As(err, &product) {
		writeProductError(w, http.StatusInternalServerError, messages.ErrorCommunityUnavailable, "template marketplace unavailable", nil)
		return
	}
	status := http.StatusInternalServerError
	switch product.Code() {
	case messages.ErrorCommunityRequest, messages.ErrorCommunityLinkInvalid, messages.ErrorCommunityKey, ErrorListPageInvalid, ErrorListFilterInvalid:
		status = http.StatusBadRequest
	case messages.ErrorTooManyRequests:
		status = http.StatusTooManyRequests
	case messages.ErrorCommunityOffline, messages.ErrorCommunityForbidden, messages.ErrorCommunityPreview:
		status = http.StatusForbidden
	case messages.ErrorCommunityInvalid, messages.ErrorCommunityExpired, messages.ErrorCommunityUntrusted, messages.ErrorCommunityRisks, messages.ErrorCommunityBlocked:
		status = http.StatusUnprocessableEntity
	case messages.ErrorCommunityNotFound:
		status = http.StatusNotFound
	case messages.ErrorCommunityRevoked, messages.ErrorCommunityDelisted:
		status = http.StatusGone
	case messages.ErrorCommunityRevision:
		status = http.StatusPreconditionFailed
	case messages.ErrorCommunityCatalogChanged, messages.ErrorCommunityChanged, messages.ErrorCommunityConsumed, messages.ErrorCommunityIdempotency:
		status = http.StatusConflict
	}
	writeErr(w, status, product)
}
