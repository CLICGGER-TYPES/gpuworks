package controller

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// tenantHolds reports whether dep's tenant keeps its replicas from being
// placed now (ADR 0100 decision 5): a disabled tenant's replicas wait,
// recorded as tenant_disabled once per window like any refusal, and nothing
// is picked, downloaded, reserved or written for them. Every replica waits
// so, a replacement for one lost to a node failure or moved off a draining
// node included; what runs keeps running. The deployment is queued again
// when its tenant is enabled (onEvent, store.TenantStateTopic), and on the
// slow poll meanwhile. A state that could not be read holds the replica
// too, and the pass is tried again on the same poll. It is one atomic load
// and a map lookup (store.TenantRefusal).
func (c *Controller) tenantHolds(dep *store.Deployment) bool {
	err := c.store.TenantRefusal(dep.TenantID)
	if err == nil {
		return false
	}
	if errors.Is(err, store.ErrTenantDisabled) {
		c.recordRefusal(dep, scheduler.Reason{Code: scheduler.ReasonTenantDisabled}, nil, nil)
	} else {
		c.log.Warn("cannot read the tenant state; the replica waits", "dep", dep.ID, "tenant", dep.TenantID, "err", err)
	}
	c.q.addAfter(depKey(dep.ID), tenantHoldRecheck)
	return true
}

// queueTenant queues every deployment of tenant, once: what its enable lets
// place. A read that fails leaves them to tenantHoldRecheck.
func (c *Controller) queueTenant(tenant store.TenantID) {
	ids, err := c.store.DeploymentIDsInTenant(tenant)
	if err != nil {
		c.log.Warn("cannot list an enabled tenant's deployments; they are placed on their next check", "tenant", tenant, "err", err)
		return
	}
	for _, id := range ids {
		c.q.add(depKey(id))
	}
}
