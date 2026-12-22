package api

import (
	"context"
	"io"
	"mime"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

type templateRepositoryController interface {
	Settings() dto.TemplateRepository
	SetRepository(context.Context, dto.TemplateRepositoryUpdate, []byte) (dto.TemplateRepository, error)
}

func hasLocalCatalog(m CommunityMarketplace) bool {
	local, ok := m.(interface{ LocalCatalog() bool })
	return ok && local.LocalCatalog()
}

func catalogAvailable(m CommunityMarketplace) bool {
	return m != nil && (m.OnlineEnabled() || hasLocalCatalog(m))
}

func (a *apiHandlers) getTemplateRepository(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	repo, ok := a.d.Outside.Marketplace.(templateRepositoryController)
	if !ok {
		writeProductError(w, http.StatusServiceUnavailable, messages.ErrorCommunityUnavailable, "template repository configuration unavailable", nil)
		return
	}
	writeJSON(w, http.StatusOK, repo.Settings())
}

func (a *apiHandlers) putTemplateRepository(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var settings dto.TemplateRepositoryUpdate
	var catalog []byte
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err == nil && len(r.Header.Values("Content-Type")) == 1 {
		switch kind {
		case "application/json":
			if !decodeJSONBodyAs(w, r, &settings, jsonBody{Limit: repositoryConfigLimit}) {
				return
			}
		case "multipart/form-data":
			var config []byte
			config, catalog = readRepositoryUpload(w, r)
			if config == nil || !decodeJSONBytes(w, config, &settings, jsonBody{}) {
				if config == nil {
					writeProductError(w, http.StatusBadRequest, messages.ErrorCommunityRequest, "invalid catalog upload", nil)
				}
				return
			}
		}
	}
	if settings.Revision == "" || r.URL.RawQuery != "" {
		writeProductError(w, http.StatusBadRequest, messages.ErrorCommunityRequest, "invalid template repository settings or catalog upload", nil)
		return
	}
	repo, ok := a.d.Outside.Marketplace.(templateRepositoryController)
	if !ok || repo.Settings().ReadOnly {
		writeProductError(w, http.StatusForbidden, messages.ErrorCommunityOffline, "repository settings require a standalone controller", nil)
		return
	}
	out, err := repo.SetRepository(r.Context(), settings, catalog)
	if err != nil {
		communityError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

const repositoryConfigLimit = 32 << 10

// Stream both parts under explicit limits. No temporary file, trusted path or
// public key is ever taken from a catalog entry.
func readRepositoryUpload(w http.ResponseWriter, r *http.Request) ([]byte, []byte) {
	const configLimit = repositoryConfigLimit
	var data, config []byte
	r.Body = http.MaxBytesReader(w, r.Body, dto.TemplateCatalogLimit+2*configLimit)
	reader, err := r.MultipartReader()
	if err != nil {
		return nil, nil
	}
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil
		}
		switch part.FormName() {
		case "config":
			if config != nil {
				return nil, nil
			}
			config, err = io.ReadAll(io.LimitReader(part, configLimit+1))
			if err != nil || len(config) > configLimit {
				return nil, nil
			}
		case "catalog":
			if data != nil {
				return nil, nil
			}
			data, err = io.ReadAll(io.LimitReader(part, dto.TemplateCatalogLimit+1))
			if err != nil || len(data) == 0 || len(data) > dto.TemplateCatalogLimit {
				return nil, nil
			}
		default:
			return nil, nil
		}
	}
	if data == nil {
		return nil, nil
	}
	return config, data
}
