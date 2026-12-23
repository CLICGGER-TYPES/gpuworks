package diagnostics

import (
	"slices"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// startupLead is how long before a replica was created a startup collection
// begins: what led to its placement, and the end of the preparation of its
// image and model, are in the logs just before it.
const startupLead = 10 * time.Minute

// StartupRecords is what the records say of a deployment's startup.
type StartupRecords struct {
	// CreatedAt is when the deployment was created.
	CreatedAt time.Time
	// Instances are the ones it has now, the attempts it kept included.
	Instances []StartupInstance
	// PreparationNodes are the nodes its image and models are prepared on,
	// which it has before any instance.
	PreparationNodes []string
}

// StartupInstance is one instance of a deployment. NodeUUID is empty when
// its node is not known.
type StartupInstance struct {
	UUID, State, NodeUUID string
	CreatedAt             time.Time
}

// began is when the startup that has not succeeded began: the oldest
// instance that is not running, or the deployment itself when it has no
// instance. ok is false when every instance runs.
func (r StartupRecords) began() (at time.Time, ok bool) {
	if len(r.Instances) == 0 {
		return r.CreatedAt, true
	}
	for _, inst := range r.Instances {
		if inst.State != proto.InstRunning && (!ok || inst.CreatedAt.Before(at)) {
			at, ok = inst.CreatedAt, true
		}
	}
	return at, ok
}

// coverStartup is req with the window and the scope it leaves out chosen so
// that the collection covers its deployments' startup: from just before the
// startup that has not succeeded began (at least DefaultBundleWindow, at
// most MaxBundleWindow), with the instances removed since, whose logs and
// events outlive them, and the nodes where a deployment that has no
// instance yet is prepared. Over the bounds, what did not start comes first
// and what runs last.
func (m *Manager) coverStartup(req BundleRequest, now time.Time) (BundleRequest, error) {
	var waiting, running []StartupInstance
	var preparation []string
	from := now.Add(-DefaultBundleWindow)
	for _, id := range req.DeploymentIDs {
		records, err := m.sources.DeploymentStartup(id)
		if err != nil {
			return req, err
		}
		if at, ok := records.began(); ok && at.Add(-startupLead).Before(from) {
			from = at.Add(-startupLead)
		}
		for _, inst := range records.Instances {
			if inst.State == proto.InstRunning {
				running = append(running, inst)
			} else {
				waiting = append(waiting, inst)
			}
		}
		preparation = append(preparation, records.PreparationNodes...)
	}
	if req.From.IsZero() && req.To.IsZero() {
		if oldest := now.Add(-MaxBundleWindow); from.Before(oldest) {
			from = oldest
		}
		req.From, req.To = from, now
	}
	slices.SortStableFunc(waiting, func(a, b StartupInstance) int { return b.CreatedAt.Compare(a.CreatedAt) })
	chosen := waiting
	for _, id := range req.DeploymentIDs {
		named, err := m.sources.EventInstances(id, req.From, req.To, MaxBundleInstances)
		if err != nil {
			return req, err
		}
		for _, inst := range named {
			if !slices.ContainsFunc(running, func(r StartupInstance) bool { return r.UUID == inst.UUID }) {
				chosen = append(chosen, inst)
			}
		}
	}
	chosen = append(chosen, running...)

	instances := slices.Clone(req.InstanceUUIDs)
	var nodes []string
	for _, inst := range chosen {
		if !slices.Contains(instances, inst.UUID) {
			if len(instances) >= MaxBundleInstances {
				break
			}
			instances = append(instances, inst.UUID)
		}
		nodes = append(nodes, inst.NodeUUID)
	}
	req.InstanceUUIDs = instances
	if len(req.NodeUUIDs) == 0 {
		for _, uuid := range append(nodes, preparation...) {
			if uuid != "" && !slices.Contains(req.NodeUUIDs, uuid) && len(req.NodeUUIDs) < MaxBundleNodes {
				req.NodeUUIDs = append(req.NodeUUIDs, uuid)
			}
		}
	}
	return req, nil
}
