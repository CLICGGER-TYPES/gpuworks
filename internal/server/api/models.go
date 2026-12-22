package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// listModels answers GET /models. With page or page_size it returns one
// dto.ModelPage (see modelPage); without them, every model the filters match,
// in full with its per-location presence, as the deploy page and scripts read
// it. The filters and order apply either way: a filter never goes unheard.
func (a *apiHandlers) listModels(w http.ResponseWriter, r *http.Request) {
	query, filter, order, err := parseModelListQuery(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	models, err := a.d.Store.ListModels()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	tenant := requestTenant(r)
	rows, err := a.modelDTOs(models, !query.paged && tenant == store.DefaultTenantID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if !query.paged {
		writeJSON(w, http.StatusOK, dto.NewList(modelsForTenant(tenant, modelsMatching(rows, query, filter, order)...)))
		return
	}
	writeJSON(w, http.StatusOK, modelPage(rows, query, filter, order))
}

func (a *apiHandlers) createModel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Source          string `json:"source"`
		SourceID        string `json:"source_id"`
		Revision        string `json:"revision"`
		Name            string `json:"name"`
		Arch            string `json:"arch"`
		README          string `json:"readme"`
		ConfigRaw       string `json:"config_raw"`
		WeightBytes     int64  `json:"weight_bytes"`
		LogoData        string `json:"logo_data"`
		BrowserMetadata bool   `json:"browser_metadata"`
		// Force registers a repository its site says it does not have.
		Force bool `json:"force"`
	}
	// A registration may carry a README and a logo inline.
	if !decodeJSONBodyAs(w, r, &req, jsonBody{Limit: 10 << 20}) {
		return
	}
	if !validateName(w, req.Name) {
		return
	}
	if req.Source == "" {
		req.Source = "huggingface"
	}
	req.Source = strings.ToLower(strings.TrimSpace(req.Source))
	req.SourceID = strings.TrimSpace(req.SourceID)
	req.Revision = strings.TrimSpace(req.Revision)
	// ModelScope uses master as its default branch; accepting Hugging Face's
	// main silently produces an empty file listing and a zero-byte download.
	if req.Source == "modelscope" && strings.EqualFold(req.Revision, "main") {
		req.Revision = "master"
	}
	if req.SourceID == "" {
		writeProductError(w, http.StatusBadRequest, ErrorModelSourceIDRequired, "source_id is required", nil)
		return
	}
	// A repository id names nothing on a plain file server: an HTTP directory
	// model is only well formed with the directory it is served from, and
	// /models/register-url is the one place that directory is read and stored.
	if req.Source == modelmeta.SourceURL {
		writeProductError(w, http.StatusBadRequest, ErrorModelSourceURLRequired,
			"register a model served from an HTTP directory through the directory URL", map[string]any{"source": req.Source})
		return
	}
	if req.Name == "" {
		req.Name = req.SourceID
	}
	if !validateName(w, req.Name) {
		return
	}
	// Registering is creating: a model already registered under the same
	// identity is named back, not written over (GWKS-559). With a revision
	// asked for, the identity is known before any remote metadata read, so
	// the refusal does not wait for one; without, the revision the site pins
	// decides it, and RegisterModel below is the authoritative check.
	if req.Revision != "" {
		if existing, err := a.d.Store.FindModelArtifact(req.SourceID, req.Source, req.Revision, ""); err == nil {
			writeModelAlreadyRegistered(w, existing)
			return
		} else if !errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	}
	entity := &store.Model{
		Source: req.Source, SourceID: req.SourceID, Revision: req.Revision,
		Name: req.Name, Arch: req.Arch,
	}
	// A browser can reach Hugging Face through the operator's local proxy even
	// when the control-plane server cannot. Keep that metadata and avoid
	// repeating the remote fetch, which otherwise blocks registration until the
	// server-side network timeout expires.
	var notice *dto.ProductMessage
	if req.BrowserMetadata && strings.EqualFold(req.Source, "huggingface") {
		deployment.ApplyBrowserMeta(r.Context(), a.logoFiles(), entity, deployment.BrowserMeta{README: req.README, ConfigRaw: req.ConfigRaw, WeightBytes: req.WeightBytes, LogoData: req.LogoData})
	} else {
		// Best-effort metadata fetch (config.json + weight size) so the estimator
		// works before download. Network failures leave fields unknown, and the
		// answer says why.
		if meta, err := a.storeDeployments().FetchModelMeta(r.Context(), req.Source, req.SourceID, req.Revision, "", ""); err == nil {
			notice = deployment.ModelSourceNotice(a.d.Store, meta, entity)
			// A site that says it has no such repository or revision has
			// nothing to register: the model would stay without metadata and
			// without files to download. A site that gave no answer does not
			// refuse anything, since an offline one still registers models
			// whose files are copied in by hand.
			if notice != nil && meta != nil && meta.Answer.Definite() && !req.Force {
				writeProductError(w, http.StatusUnprocessableEntity, notice.Code, notice.Message, notice.Params)
				return
			}
			deployment.ApplyModelMeta(r.Context(), a.logoFiles(), entity, meta)
			// A registration without a chosen ref would otherwise follow a moving
			// default branch: every node could download different bytes under the
			// same identity. Pin the commit the branch points at now when the
			// upstream told us; an unreachable repository stays unpinned and the
			// registration still succeeds.
			if req.Revision == "" && meta != nil && strings.TrimSpace(meta.ResolvedRevision) != "" {
				entity.Revision = strings.TrimSpace(meta.ResolvedRevision)
			}
		}
	}
	deployment.SeedModelContract(entity)
	m, err := a.d.Store.RegisterModel(entity)
	var registered *store.ModelRegisteredError
	if errors.As(err, &registered) {
		writeModelAlreadyRegistered(w, registered.Model)
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	out := a.modelDTO(m, true)
	out.MetadataNotice = notice
	writeJSON(w, http.StatusCreated, out)
}

// writeModelAlreadyRegistered refuses a registration of an identity a model
// already holds, naming that model so the caller can open it.
func writeModelAlreadyRegistered(w http.ResponseWriter, existing *store.Model) {
	writeProductError(w, http.StatusConflict, ErrorModelAlreadyRegistered,
		"this model is already registered; open the existing model instead",
		map[string]any{"id": existing.ID, "name": existing.Name})
}

func (a *apiHandlers) deleteModel(w http.ResponseWriter, r *http.Request) {
	id := parseUint(chi.URLParam(r, "id"))
	if id == 0 {
		writeProductError(w, http.StatusBadRequest, ErrorModelIDInvalid, "invalid model id", nil)
		return
	}
	withIdle, ok := singleBoolQuery(w, r, "delete_stopped_deployments")
	if !ok {
		return
	}
	by := requestDeleter(r)
	deleted, err := a.d.Store.DeleteModel(id, withIdle, by)
	if err != nil {
		if refusal := modelDeleteRefusalOf(r, err); refusal.product {
			writeProductError(w, refusal.status, refusal.Code, refusal.Message, refusal.Params)
		} else {
			writeErr(w, refusal.status, err)
		}
		return
	}
	a.releaseDeletedDeploymentDirs(r.Context(), deleted)
	w.WriteHeader(http.StatusNoContent)
}

// modelDeleteRefusal is how a refused model deletion reads on the wire:
// its HTTP status and its code, params and English fallback. product says
// the code is the deletion's own (MODEL_IN_USE); otherwise it is the
// status's generic code, which writeErr gives the error. DELETE
// /models/{id} answers it, and each model of POST /models/batch-delete
// carries the same code and params (docs/dev/batch-operations.md). by is
// the caller, whose tenant's deployments alone a refusal names.
type modelDeleteRefusal struct {
	status  int
	product bool
	dto.ProductMessage
}

func modelDeleteRefusalOf(r *http.Request, err error) modelDeleteRefusal {
	var refused *store.InUseError
	status := http.StatusInternalServerError
	switch {
	case errors.As(err, &refused):
		return modelDeleteRefusal{status: http.StatusConflict, product: true, ProductMessage: dto.ProductMessage{
			Code: refused.Code, Message: refused.Error(), Params: refused.Params(requestTenant(r))}}
	case errors.Is(err, store.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, store.ErrCacheDeletionPending), errors.Is(err, store.ErrStateChanged):
		status = http.StatusConflict
	}
	code, params := messages.HTTPErrorCode(status, err)
	return modelDeleteRefusal{status: status, ProductMessage: dto.ProductMessage{Code: code, Message: err.Error(), Params: params}}
}

// updateModelInferenceConfig stores the model's editable operation contract
// and input modalities. Empty operations are accepted, but they mean "none
// declared": the next template deployment of the model fills them again.
func (a *apiHandlers) updateModelInferenceConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Operations      []inferenceapi.Operation `json:"operations"`
		InputModalities []string                 `json:"input_modalities"`
	}
	if !decodeJSONBodyAs(w, r, &req, jsonBody{Limit: 2 << 20, Invalid: func(w http.ResponseWriter, err error) {
		writeProductError(w, http.StatusBadRequest, ErrorModelInferenceConfigInvalid, "invalid model inference config JSON", map[string]any{"detail": err.Error()})
	}}) {
		return
	}
	operations, modalities, err := inferenceapi.NormalizeModelConfig(req.Operations, req.InputModalities)
	if err != nil {
		writeProductError(w, http.StatusBadRequest, ErrorModelInferenceConfigInvalid, err.Error(), map[string]any{"detail": err.Error()})
		return
	}
	if operations == nil {
		operations = []inferenceapi.Operation{}
	}
	operationsJSON, err := json.Marshal(operations)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	modalitiesJSON, err := json.Marshal(modalities)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	model, err := a.d.Store.SetModelInferenceConfig(parseUint(chi.URLParam(r, "id")), string(operationsJSON), string(modalitiesJSON))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, err)
		} else {
			writeErr(w, http.StatusInternalServerError, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, a.modelDTO(model, true))
}

func (a *apiHandlers) getModel(w http.ResponseWriter, r *http.Request) {
	id := parseUint(chi.URLParam(r, "id"))
	m, err := a.d.Store.GetModel(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	out := a.modelDTO(m, false)
	if requestTenant(r) == store.DefaultTenantID {
		lookup, err := a.newPresenceLookup(&id, true)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		lookup.fill(&out, id)
	}
	writeJSON(w, http.StatusOK, out)
}

// modelsForTenant is models as a caller of tenant reads them. The models
// are the platform's catalog, the same for every tenant, but where their
// files lie is the fleet's: a caller outside the default tenant gets no
// nodes[] and no storages[] (ADR 0099 decision 6), as the paged list and
// the template weight models leave them out for everyone. The filters have
// already been applied to the full rows, so a presence filter means the same
// for every tenant.
func modelsForTenant(tenant store.TenantID, models ...dto.Model) []dto.Model {
	if tenant != store.DefaultTenantID {
		for i := range models {
			models[i].Nodes, models[i].Storages = nil, nil
		}
	}
	return models
}

func (a *apiHandlers) syncModelToNode(w http.ResponseWriter, r *http.Request) {
	if a.d.ModelTransfers == nil {
		writeUnavailable(w, ErrorModelSyncUnavailable, "model sync is not configured", nil)
		return
	}
	id := parseUint(chi.URLParam(r, "id"))
	nodeUUID := chi.URLParam(r, "uuid")
	var req struct {
		SourceNode   string `json:"source_node"`
		RateLimitKiB *int   `json:"rate_limit_kib_s"`
	}
	if !decodeJSONBodyAs(w, r, &req, jsonBody{Limit: 64 << 10, Optional: true}) {
		return
	}
	rate := -1
	if req.RateLimitKiB != nil {
		rate = *req.RateLimitKiB
	}
	if req.RateLimitKiB != nil && rate < 0 {
		writeProductError(w, http.StatusBadRequest, ErrorModelSyncUnavailable, "rate_limit_kib_s must be non-negative", nil)
		return
	}
	mf, err := a.d.ModelTransfers.Sync(r.Context(), id, nodeUUID, req.SourceNode, rate)
	if err != nil {
		writeErr(w, http.StatusConflict, deployment.ModelFilePathProductError(err))
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"state": mf.State, "transfer_id": mf.TransferID, "message": mf.Message})
}

func (a *apiHandlers) probeModelToNode(w http.ResponseWriter, r *http.Request) {
	if a.d.ModelTransfers == nil {
		writeUnavailable(w, ErrorModelSyncUnavailable, "model direct probe is not configured", nil)
		return
	}
	var req struct {
		SourceNode string `json:"source_node"`
	}
	if !decodeJSONBodyAs(w, r, &req, jsonBody{Limit: 64 << 10, Optional: true}) {
		return
	}
	if strings.TrimSpace(req.SourceNode) == "" {
		writeProductError(w, http.StatusBadRequest, ErrorModelSyncUnavailable, "source_node is required for direct model probe", nil)
		return
	}
	if err := a.d.ModelTransfers.Probe(r.Context(), parseUint(chi.URLParam(r, "id")), chi.URLParam(r, "uuid"), req.SourceNode); err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"state": "ready"})
}

func (a *apiHandlers) cancelModelSync(w http.ResponseWriter, r *http.Request) {
	if a.d.ModelTransfers == nil {
		writeUnavailable(w, ErrorModelSyncUnavailable, "model sync is not configured", nil)
		return
	}
	id := parseUint(chi.URLParam(r, "id"))
	nodeUUID := chi.URLParam(r, "uuid")
	mf, err := a.d.ModelTransfers.Cancel(r.Context(), id, nodeUUID)
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"state": mf.State, "transfer_id": mf.TransferID, "message": mf.Message,
	})
}

// writeModelFileReferenced answers MODEL_IN_USE for a model file active
// deployments still use. A model file is platform data every tenant's
// deployments may use, so deployment_ids names only the caller's tenant's;
// the others are counted in other_tenants, sent only when there are any
// (ADR 0099 decision 7).
func writeModelFileReferenced(w http.ResponseWriter, r *http.Request, err error) {
	params := map[string]any{}
	short := err.Error()
	var referenced *store.ModelFileReferencedError
	if errors.As(err, &referenced) {
		tenant := requestTenant(r)
		own := []uint{}
		others := 0
		for _, id := range referenced.DeploymentIDs {
			switch owner, known := referenced.Tenants[id]; {
			case !known:
				// Deleted since the reference was read: it no longer
				// keeps the file and belongs to no tenant to count.
			case owner != tenant:
				others++
			default:
				own = append(own, id)
			}
		}
		params["deployment_ids"] = own
		short = fmt.Sprintf("model file is referenced by active deployments %v", own)
		if others > 0 {
			params["other_tenants"] = others
			short += fmt.Sprintf(" and %d of other tenants", others)
		}
	}
	writeProductError(w, http.StatusConflict, ErrorModelInUse, short, params)
}

func (a *apiHandlers) nodeFSList(w http.ResponseWriter, r *http.Request) {
	if a.d.CallNode == nil {
		writeUnavailable(w, ErrorNodeRPCUnavailable, "node RPC is not configured", nil)
		return
	}
	uuid := chi.URLParam(r, "uuid")
	path := strings.TrimSpace(r.URL.Query().Get("path"))
	if path == "" {
		path = "/"
	}
	out, err := callNodeFSList(r.Context(), a.d.CallNode, uuid, path)
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	items := out.Entries
	if items == nil {
		items = []fsEntry{}
	}
	writeJSON(w, http.StatusOK, fsListing{Path: out.Path, Items: items, Total: len(items)})
}
