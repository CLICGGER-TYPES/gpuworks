package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
)

// setDeploymentDGPUQuota answers PUT /deployments/{id}/dgpu: a new dGPU
// memory limit for a single-node dGPU deployment, in effect at once
// (deployment.DGPUQuotas). The response names the instances held to it in
// place, and each one that keeps its own limit until its next restart with
// the reason.
func (a *apiHandlers) setDeploymentDGPUQuota(w http.ResponseWriter, r *http.Request) {
	quotas := deployment.NewDGPUQuotas(a.inTenant(r), a.d.Store, a.dgpuMemory, a.deployments().CheckStoredCanEverFit)
	quota, err := quotas.Of(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	var req dto.DeploymentDGPUQuotaRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	change, err := quota.Change(r.Context(), req)
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto.DGPUQuotaResult{Deployment: a.deploymentAnswer(r, change.Deployment), Live: change.Live, Pending: change.Pending})
}

// dgpuMemory is the last report since sinceMS of what each dGPU instance
// holds on each of its cards; none on a server without a metrics store.
func (a *apiHandlers) dgpuMemory(sinceMS int64) ([]deployment.DGPUMemoryPoint, error) {
	if a.d.MetricsLatest == nil {
		return nil, nil
	}
	points, err := a.d.MetricsLatest("gpuworks_dgpu_memory_used_bytes", nil, sinceMS)
	if err != nil {
		return nil, err
	}
	out := make([]deployment.DGPUMemoryPoint, 0, len(points))
	for _, point := range points {
		out = append(out, deployment.DGPUMemoryPoint{InstanceUUID: point.Labels["instance"], Bytes: int64(point.Value)})
	}
	return out, nil
}
