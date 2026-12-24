package api

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
)

func (a *apiHandlers) listTemplateChips(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, dto.NewList(deployment.TemplateChips()))
}

func (a *apiHandlers) listDetectedTemplateChips(w http.ResponseWriter, _ *http.Request) {
	chips, err := deployment.DetectedTemplateChips(a.d.Store)
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto.NewList(chips))
}

// resolveTemplateChip answers GET /inference-templates/chips/resolve with
// what the server makes of a custom chip (deployment.ResolveChip).
func (a *apiHandlers) resolveTemplateChip(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	resolution, err := deployment.ResolveChip(a.visibleTemplates(r), deployment.CustomChip{
		Vendor: query.Get("vendor"), Name: query.Get("name"), CC: query.Get("cc"), ArchID: query.Get("arch_id"),
	})
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resolution)
}
