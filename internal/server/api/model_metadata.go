package api

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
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

// refreshModelMetadata reads a registered model's metadata again, from its
// source or as the browser sent it (deployment.ModelRefresher).
func (a *apiHandlers) refreshModelMetadata(w http.ResponseWriter, r *http.Request) {
	refresh, err := deployment.NewModelRefresher(a.d.Store, a.storeDeployments(), a.logoFiles()).Of(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeUseCaseErr(w, err)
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
	var browser *deployment.BrowserMeta
	if req.BrowserMetadata {
		browser = &deployment.BrowserMeta{README: req.README, ConfigRaw: req.ConfigRaw, WeightBytes: req.WeightBytes, LogoData: req.LogoData}
	}
	updated, err := refresh.Run(r.Context(), browser)
	if err != nil {
		writeUseCaseErr(w, err)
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
