package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/model/modelmetadata"
	"gpuworks.ai/gpuworks/pkg/modelconfig"
)

// metadataSources is GET /pull/metadata-sources: where the console's browser
// reads a hub's metadata, so it follows the same rules as the management
// node instead of addresses of its own. A browser runs on the operator's
// machine, maybe behind the operator's own proxy, which is why it reads at
// all; which of these addresses it can reach is its own business.
func (a *apiHandlers) metadataSources(w http.ResponseWriter, r *http.Request) {
	source := strings.TrimSpace(r.URL.Query().Get("source"))
	if source != "huggingface" && source != "modelscope" {
		writeProductError(w, http.StatusBadRequest, ErrorFieldInvalid, "source must be huggingface or modelscope", map[string]any{"field": "source", "detail": "source must be huggingface or modelscope"})
		return
	}
	out := dto.MetadataSources{Source: source, Bases: []string{}}
	bases, err := planning.ServerFetchCandidates(a.d.Store, source, "")
	switch {
	case containsProductCode(err, ErrorModelMetadataForbidden):
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
		return
	default:
		out.Bases = bases
	}
	writeJSON(w, http.StatusOK, out)
}

// metadataNotice says why a read of a model's source returned nothing
// usable, or nil when it did. The site's own answer comes first: it has no
// such repository or revision, or refuses access to it. Otherwise the rules
// chosen for the management node forbid every address, or it reached none of
// the ones they give; those two point at the rules, where a site rule can be
// chosen for the management node.
func (a *apiHandlers) metadataNotice(meta *modelmeta.Meta, model *store.Model) *dto.ProductMessage {
	if hasFetchedMetadata(meta) {
		return nil
	}
	source, sourceURL := model.Source, model.SourceURL
	status := 0
	if meta != nil {
		status = meta.Answer.Status
		if code := sourceAnswerCode(meta.Answer.Outcome); code != "" {
			params := map[string]any{"source": source, "repo": model.SourceID, "host": hostOf(meta.Answer.Endpoint), "status": status}
			if code == messages.ErrorModelRevisionNotFound {
				params["revision"] = model.Revision
			}
			return deployment.ProductMessage(productError(code, fmt.Sprintf("%s answered %d for %s", params["host"], status, model.SourceID), params))
		}
	}
	candidates, err := planning.ServerFetchCandidates(a.d.Store, source, sourceURL)
	if containsProductCode(err, ErrorModelMetadataForbidden) {
		return deployment.ProductMessage(err)
	}
	hosts := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		if parsed, err := url.Parse(candidate); err == nil && parsed.Host != "" {
			hosts = append(hosts, parsed.Host)
		}
	}
	params := map[string]any{"source": source, "hosts": strings.Join(hosts, ", "), "route": "/api/v1/pull/source-rules"}
	if status != 0 {
		params["status"] = status
	}
	return deployment.ProductMessage(productError(ErrorModelMetadataUnreachable, "the management node reached none of "+strings.Join(hosts, ", "), params))
}

// sourceAnswerCode is the product code of what a site said about a
// repository; empty when it said nothing definite (unreachable, or read).
func sourceAnswerCode(outcome modelmeta.Outcome) string {
	switch outcome {
	case modelmeta.OutcomeRepoNotFound:
		return messages.ErrorModelRepoNotFound
	case modelmeta.OutcomeRevisionNotFound:
		return messages.ErrorModelRevisionNotFound
	case modelmeta.OutcomeDenied:
		return messages.ErrorModelRepoAccessDenied
	}
	return ""
}

// sourceAnswerStatus is the HTTP status this API answers with when a model's
// source gave the answer code: the site's own meaning, so a caller does not
// take "correct the repository" for "wait for the network".
func sourceAnswerStatus(code string) int {
	switch code {
	case messages.ErrorModelRepoNotFound, messages.ErrorModelRevisionNotFound:
		return http.StatusNotFound
	case messages.ErrorModelRepoAccessDenied:
		return http.StatusForbidden
	}
	return http.StatusBadGateway
}

func hostOf(address string) string {
	if parsed, err := url.Parse(address); err == nil && parsed.Host != "" {
		return parsed.Host
	}
	return address
}

func (a *apiHandlers) applyFetchedMetadata(ctx context.Context, entity *store.Model, meta *modelmeta.Meta) {
	if meta == nil {
		return
	}
	if meta.WeightBytes > 0 {
		entity.WeightBytes = meta.WeightBytes
	}
	if meta.Arch != "" {
		entity.Arch = meta.Arch
	}
	// Metadata is the repository's facts. The editable API contract
	// (operations, input modalities) is not one of them: a registration seeds
	// it once (initRegisteredModelContract) and a template deployment seeds it
	// from the template, so a refresh never touches it.
	if meta.Config != nil {
		entity.Dtype = meta.Config.TorchDtype
	}
	if meta.ConfigRaw != "" {
		entity.Meta = meta.ConfigRaw
	}
	if meta.README != "" {
		entity.README = meta.README
	}
	if meta.ContextLength > 0 {
		entity.ContextLength = meta.ContextLength
	}
	if meta.Precision != "" {
		entity.Precision = meta.Precision
	}
	if meta.OriginCreatedAt != nil {
		entity.OriginCreatedAt = meta.OriginCreatedAt
	}
	if meta.OriginUpdatedAt != nil {
		entity.OriginUpdatedAt = meta.OriginUpdatedAt
	}
	if cached := a.logoFiles().Download(ctx, meta.LogoURL); cached != "" {
		entity.LogoPath = cached
	}
}

// initRegisteredModelContract seeds the editable API contract of a model a
// person registers outside the inference catalog. Repository metadata seeds
// operations; config.json seeds input modalities (text without one). Only empty
// fields are seeded. A template's weights are not registered here; the template
// deploying them states their API.
func initRegisteredModelContract(entity *store.Model) {
	var cfg *modelconfig.Config
	if raw := strings.TrimSpace(entity.Meta); raw != "" {
		cfg, _ = modelconfig.Parse(strings.NewReader(raw))
	}
	if strings.TrimSpace(entity.Operations) == "" {
		if raw, err := json.Marshal(inferenceapi.OperationsForTasks(modelmetadata.InferTasks(modelmetadata.Documents{Config: entity.Meta, README: entity.README}).Tasks)); err == nil {
			entity.Operations = string(raw)
		}
	}
	if strings.TrimSpace(entity.InputModalities) == "" {
		if raw, err := json.Marshal(inferredModelModalities(cfg)); err == nil {
			entity.InputModalities = string(raw)
		}
	}
}

func inferredModelModalities(cfg *modelconfig.Config) []string {
	modalities := modelmeta.InputModalities(cfg)
	if len(modalities) == 0 {
		return []string{"text"}
	}
	return modalities
}

func (a *apiHandlers) applyClientModelMetadata(ctx context.Context, entity *store.Model, configRaw string, weightBytes int64, readme, logoData string) {
	meta := &modelmeta.Meta{
		ConfigRaw:   configRaw,
		WeightBytes: weightBytes,
		README:      clampModelREADME(readme),
	}
	if meta.WeightBytes < 0 {
		meta.WeightBytes = 0
	}
	if meta.ConfigRaw != "" {
		if cfg, err := modelconfig.Parse(strings.NewReader(meta.ConfigRaw)); err == nil {
			meta.Config = cfg
			meta.Arch = archOfConfig(cfg)
			meta.ContextLength = modelmeta.ContextLength(cfg, meta.ConfigRaw)
			meta.Precision = modelmeta.Precision(cfg, meta.ConfigRaw)
		}
	}
	a.applyFetchedMetadata(ctx, entity, meta)
	if cached := a.logoFiles().SaveUpload(ctx, logoData); cached != "" {
		entity.LogoPath = cached
	}
}

const maxModelREADMEBytes = 512 * 1024

func clampModelREADME(readme string) string {
	if len(readme) <= maxModelREADMEBytes {
		return readme
	}
	return readme[:maxModelREADMEBytes]
}

func hasFetchedMetadata(meta *modelmeta.Meta) bool {
	return meta != nil && (meta.ConfigRaw != "" || meta.README != "" || meta.WeightBytes > 0 ||
		meta.OriginCreatedAt != nil || meta.OriginUpdatedAt != nil || meta.LogoURL != "" || meta.ResolvedRevision != "")
}

func (a *apiHandlers) refreshModelMetadata(w http.ResponseWriter, r *http.Request) {
	id := parseUint(chi.URLParam(r, "id"))
	entity, err := a.d.Store.GetModel(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if strings.EqualFold(strings.TrimSpace(entity.Source), "local") {
		writeProductError(w, http.StatusBadRequest, ErrorLocalModelMetadataRefresh, "Refresh local model metadata by registering its node path again.", nil)
		return
	}
	var req struct {
		README          string `json:"readme"`
		ConfigRaw       string `json:"config_raw"`
		WeightBytes     int64  `json:"weight_bytes"`
		LogoData        string `json:"logo_data"`
		BrowserMetadata bool   `json:"browser_metadata"`
	}
	if !decodeJSONBodyAs(w, r, &req, jsonBody{Limit: 10 << 20, Optional: true}) {
		return
	}
	if req.BrowserMetadata && strings.EqualFold(strings.TrimSpace(entity.Source), "huggingface") {
		// The browser sizes the whole repository, which is not the size of a
		// model registered from one subfolder of it; keep the stored size.
		if strings.TrimSpace(entity.ArtifactSubfolder) != "" {
			req.WeightBytes = 0
		}
		if req.ConfigRaw == "" && req.README == "" && req.WeightBytes <= 0 && req.LogoData == "" {
			writeProductError(w, http.StatusBadRequest, ErrorModelMetadataUnavailable, "The browser returned no usable model metadata.", nil)
			return
		}
		a.applyClientModelMetadata(r.Context(), entity, req.ConfigRaw, req.WeightBytes, req.README, req.LogoData)
		updated, err := a.d.Store.UpsertModel(entity)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, a.modelDTO(updated, true))
		return
	}
	meta, err := a.refreshModelMetadataFor(r.Context(), entity)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	if notice := a.metadataNotice(meta, entity); notice != nil {
		writeProductError(w, sourceAnswerStatus(notice.Code), notice.Code, notice.Message, notice.Params)
		return
	}
	a.applyFetchedMetadata(r.Context(), entity, meta)
	updated, err := a.d.Store.UpsertModel(entity)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, a.modelDTO(updated, true))
}

// logoFiles is the model logo files over the handlers' dependencies.
func (a *apiHandlers) logoFiles() modelmeta.LogoFiles {
	return modelmeta.LogoFiles{
		Dir: a.d.ModelLogos.Dir, Keep: a.d.ModelLogos.Keep, Fetch: a.d.ModelLogos.Fetch,
		Digest:    store.ModelLogoDigest,
		Transport: func() http.RoundTripper { return a.outboundTransport() },
		Log:       a.d.Log,
	}
}

func (a *apiHandlers) getModelLogo(w http.ResponseWriter, r *http.Request) {
	file, contentType, err := a.logoFiles().Open(r.Context(), func() (string, error) {
		m, err := a.d.Store.GetModel(parseUint(chi.URLParam(r, "id")))
		if err != nil {
			return "", err
		}
		return m.LogoPath, nil
	})
	if errors.Is(err, modelmeta.ErrNoLogo) {
		writeErr(w, http.StatusNotFound, store.ErrNotFound)
		return
	}
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err)
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", contentType)
	_, _ = io.Copy(w, file)
}
