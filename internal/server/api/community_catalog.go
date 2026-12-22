package api

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func communityAccess(r *http.Request) dto.CommunityCatalogAccess {
	return dto.CommunityCatalogAccess{
		ReadConfiguration: r.Header.Get("X-Template-Configuration") == "yaml",
		Manage:            canRequest(r, auth.ActionTemplatesManage),
		Nodes:             canRequest(r, auth.ActionNodesRead),
		Images:            canRequest(r, auth.ActionImagesRead),
		Models:            canRequest(r, auth.ActionModelsRead),
		Deploy:            canRequest(r, auth.ActionDeploymentsCreate),
	}
}

func parseCatalogQuery(raw string) (dto.CommunityCatalogQuery, bool, error) {
	q := dto.CommunityCatalogQuery{Limit: 20}
	args, err := url.ParseQuery(raw)
	if err != nil {
		return q, false, listFilterError("query", "")
	}
	paged := false
	invalidPage := func() error { return productError(ErrorListPageInvalid, "invalid catalog limit or cursor", nil) }
	for name, values := range args {
		if len(values) != 1 || len(values[0]) > 512 {
			return q, false, listFilterError(name, "")
		}
		v := strings.TrimSpace(values[0])
		if name != "hub" && name != "q" {
			paged = true
		}
		switch name {
		case "hub":
			q.Hub = v
		case "q":
			q.Q = v
		case "model_key":
			if inferencecatalog.ValidateModelID(v) != nil {
				return q, false, listFilterError(name, v)
			}
			q.ModelKey = v
		case "source":
			if v != "community" && v != "official" {
				return q, false, listFilterError(name, v)
			}
			q.Source = v
		case "engine":
			q.Engine = v
		case "gpu":
			q.GPU = v
		case "compatible_only":
			if v != "true" && v != "false" {
				return q, false, listFilterError(name, v)
			}
			q.CompatibleOnly = v == "true"
		case "limit":
			q.Limit, err = strconv.Atoi(v)
			if err != nil || q.Limit < 1 || q.Limit > 100 {
				return q, false, invalidPage()
			}
		case "cursor":
			if v == "" {
				return q, false, invalidPage()
			}
			q.Cursor = v
		case "index_revision":
			q.IndexRevision, err = strconv.ParseInt(v, 10, 64)
			if err != nil || q.IndexRevision < 1 {
				return q, false, invalidPage()
			}
		default:
			return q, false, listFilterError(name, "")
		}
	}
	if args.Has("index_revision") != args.Has("cursor") {
		return q, false, invalidPage()
	}
	return q, paged, nil
}

func (a *apiHandlers) communityPlanDetail(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	market := a.d.Outside.Marketplace
	if !catalogAvailable(market) {
		writeProductError(w, http.StatusForbidden, messages.ErrorCommunityOffline, "online marketplace access disabled", nil)
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q) != 2 || len(q["hub"]) != 1 || len(q["release_id"]) != 1 || q.Get("hub") == "" || q.Get("release_id") == "" {
		writeErr(w, http.StatusBadRequest, listFilterError("release_id", ""))
		return
	}
	ref := dto.CommunityRelease{Hub: q.Get("hub"), PlanID: chi.URLParam(r, "plan_id"), ReleaseID: q.Get("release_id")}
	access := communityAccess(r)
	access.Account = a.deploymentCaller(r).Account
	out, err := market.PlanDetail(r.Context(), ref, access)
	if err != nil {
		communityError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
