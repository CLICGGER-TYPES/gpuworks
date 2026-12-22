package api

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/api/dto"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/planning"
)

func (a *apiHandlers) engines(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	vendor := query.Get("target_vendor")
	if vendor != "" && accelerator.NormalizeVendor(vendor) == "" {
		writeErr(w, http.StatusBadRequest, productError(ErrorFieldInvalid, "unknown target vendor", map[string]any{"field": "target_vendor", "detail": vendor}))
		return
	}
	pd := query.Get("pd") == "true"
	var image deploy.ImageKVOffload
	if vendor != "" && !pd && query.Get("image") != "" {
		image = planning.ImageKVOffloadOf(a.d.Store, query.Get("image"))
	}
	out := make([]deploy.Profile, 0, len(deploy.EngineNames()))
	for _, name := range deploy.EngineNames() {
		if p, err := deploy.ProfileForTargetImage(name, vendor, image, pd); err == nil {
			out = append(out, p)
		}
	}
	writeJSON(w, http.StatusOK, dto.NewList(out))
}
