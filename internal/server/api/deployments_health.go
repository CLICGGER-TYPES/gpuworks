package api

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// setHealthCheck answers PUT /deployments/{id}/health-check
// (deployment.Settings.SetHealthCheck).
func (a *apiHandlers) setHealthCheck(w http.ResponseWriter, r *http.Request) {
	settings, ok := a.settingsOf(w, r)
	if !ok {
		return
	}
	var req dto.HealthCheckRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	dep, err := settings.SetHealthCheck(req)
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a.deploymentAnswer(r, dep))
}

// deploymentHealth is a deployment's health check on the wire; ready is
// the deployment's ready_replicas, nil when it could not be counted.
func (a *apiHandlers) deploymentHealth(d *store.Deployment, ready *int) dto.DeploymentHealth {
	if a.d.Monitor != nil {
		// Keep the rank counts and probe history intact. Like the monitor,
		// health describes what can serve now, not a late running report.
		if d.State.StopsInstances() {
			ready = new(int)
		}
		return a.d.Monitor.Health(d.ID, d.HealthCheck, d.HealthCheckThresholdSec, ready)
	}
	status := "off"
	if d.HealthCheck {
		status = "pending"
	}
	return dto.DeploymentHealth{Status: status, ThresholdSec: d.HealthCheckThresholdSec, Recent: []dto.HealthProbe{}}
}
