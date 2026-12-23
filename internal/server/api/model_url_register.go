package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/outbound"
)

// urlModelPreview is what the register form shows after a directory URL is
// parsed and before anything is written. It mirrors the local-path preview:
// the operator sees the identity that will be stored plus enough of the
// model's own facts to confirm the URL points at the intended weights.
type urlModelPreview struct {
	SourceURL       string   `json:"source_url"`
	SourceID        string   `json:"source_id"`
	Name            string   `json:"name"`
	Arch            string   `json:"arch,omitempty"`
	Precision       string   `json:"precision,omitempty"`
	ContextLength   int64    `json:"context_length,omitempty"`
	WeightBytes     int64    `json:"weight_bytes"`
	FilesCount      int      `json:"files_count"`
	InputModalities []string `json:"input_modalities,omitempty"`
}

func (a *apiHandlers) previewURLModel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL string `json:"url"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.URL) == "" {
		writeProductError(w, http.StatusBadRequest, ErrorModelSourceURLRequired, "url is required", nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	client := outbound.MetadataClient(&http.Client{Transport: a.outboundTransport()})
	defer client.CloseIdleConnections()
	preview, err := modelmeta.PreviewDirectoryWithClient(ctx, req.URL, client)
	if err != nil {
		writeUseCaseErr(w, deployment.DirectoryRefusal(req.URL, err))
		return
	}
	writeJSON(w, http.StatusOK, urlPreviewDTO(preview))
}

// registerURLModel registers the model an HTTP directory serves
// (deployment.ModelRegistrar.Directory).
func (a *apiHandlers) registerURLModel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SourceURL string `json:"source_url"`
		SourceID  string `json:"source_id"`
		Name      string `json:"name"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	read := func(ctx context.Context, rawURL string) (*modelmeta.DirectoryPreview, error) {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		client := outbound.MetadataClient(&http.Client{Transport: a.outboundTransport()})
		defer client.CloseIdleConnections()
		return modelmeta.PreviewDirectoryWithClient(ctx, rawURL, client)
	}
	registered, err := a.modelRegistrar().Directory(r.Context(), read, deployment.DirectoryModel{
		SourceURL: req.SourceURL, SourceID: req.SourceID, Name: req.Name,
	})
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	a.writeRegisteredModel(w, registered)
}

func urlPreviewDTO(preview *modelmeta.DirectoryPreview) urlModelPreview {
	return urlModelPreview{
		SourceURL: preview.SourceURL, SourceID: preview.SourceID, Name: preview.Name,
		Arch: preview.Arch, Precision: preview.Precision, ContextLength: preview.ContextLength,
		WeightBytes: preview.WeightBytes, FilesCount: preview.FilesCount,
		InputModalities: preview.InputModalities,
	}
}
