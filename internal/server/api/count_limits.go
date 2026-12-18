package api

import (
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// CountLimits are the tenants' count limits and what each tenant holds of
// them (ADR 0102, countlimit.Counter through the app): the deployment
// writes that ask for more are judged against them, and GET /api/v1/limits
// shows them.
type CountLimits interface {
	deployment.CountLimits
	// TenantLimits is tenant's limits in force and what it holds of each,
	// nil when none is; ready is false while what the tenants hold has not
	// been counted since a limit came into force.
	TenantLimits(tenant uint) (limits []dto.CountLimit, ready bool)
}

// getLimits answers GET /api/v1/limits (action limits.read): the count
// limits of the caller's tenant with what it holds. Every account of the
// tenant sees the tenant's whole view (ADR 0102 decision 6): there is no
// wider read for an administrator. A server without limits answers an
// empty list.
func (a *apiHandlers) getLimits(w http.ResponseWriter, r *http.Request) {
	out := dto.CountLimits{Limits: []dto.CountLimit{}}
	if src := a.d.Extensions.CountLimits; src != nil {
		limits, ready := src.TenantLimits(uint(requestTenant(r)))
		if !ready {
			writeErr(w, http.StatusServiceUnavailable, messages.Retryable(messages.ErrorCountLimitsNotRead, time.Second, nil,
				"what the tenants hold is being counted; read the limits again in a second"))
			return
		}
		if limits != nil {
			out.Limits = limits
		}
	}
	writeJSON(w, http.StatusOK, out)
}
