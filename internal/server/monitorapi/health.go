package monitorapi

import (
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/healthcheck"
)

// Health is a deployment's health check on the wire: enabled and
// thresholdSec are the deployment's own settings, the rest what the checker
// found. A deployment with the check off reads off whatever the checker
// still holds, and one just turned on reads pending until its first round.
//
// ready is how many replicas the deployment can serve from now (nil when
// the caller does not know). The checker runs once a minute, so its latest
// result can predate the last replica going away; with none ready there is
// nothing to check, and a stale ok reads no_replica. Pending, failed and
// timeout claim nothing a deployment that cannot serve contradicts, so they
// stay. The other way round, a no_replica or failed result the checker took
// with no replica ready is contradicted by one ready now: it reads pending
// until the checker checks again, which it does as soon as it sees the
// replica (healthcheck.Checker.Recover). The checks themselves remain as
// history.
func (s *Service) Health(id uint, enabled bool, thresholdSec int, ready *int) dto.DeploymentHealth {
	out := dto.DeploymentHealth{Status: string(healthcheck.StatusOff), ThresholdSec: thresholdSec, Recent: []dto.HealthProbe{}}
	if !enabled {
		return out
	}
	var h healthcheck.Health
	if s.deps.Health != nil {
		h = s.deps.Health(id)
	}
	out.Status = string(h.Status)
	if h.Status == healthcheck.StatusOff || h.Status == "" {
		out.Status = string(healthcheck.StatusPending)
	}
	if ready != nil && *ready == 0 && h.Status == healthcheck.StatusOK {
		out.Status = string(healthcheck.StatusNoReplica)
	}
	if ready != nil && *ready > 0 && h.AwaitingReplica && (h.Status == healthcheck.StatusNoReplica || h.Status == healthcheck.StatusFailed) {
		out.Status = string(healthcheck.StatusPending)
	}
	for _, p := range h.Recent {
		out.Recent = append(out.Recent, dto.HealthProbe{
			AtMS: p.AtMS, Seq: p.Seq, MemberID: p.MemberID, Status: string(p.Status), LatencyMS: p.LatencyMS,
			HTTPStatus: p.HTTPStatus, InstanceUUID: p.InstanceUUID, Message: p.Message,
		})
	}
	if n := len(out.Recent); n > 0 {
		last := out.Recent[n-1]
		out.Last = &last
	}
	if ms, n := h.MeanOK(); n > 0 {
		out.RecentMeanMS, out.RecentOK = &ms, n
	}
	return out
}
