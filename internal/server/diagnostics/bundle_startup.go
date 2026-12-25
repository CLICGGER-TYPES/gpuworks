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

// maxRemovedInstances bounds the removed instances of one deployment in a
// startup collection, the latest ones kept: a deployment that scaled for days
// has more of them than a collection holds, which must not leave out the ones
// it has now.
const maxRemovedInstances = MaxBundleInstances / 2

// minStartupWindow is the least a collection since the startup covers.
const minStartupWindow = time.Hour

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

// began is when the startup began: the oldest instance the deployment has (a
// restart replaces them all), or the deployment itself when it has none.
func (r StartupRecords) began() time.Time {
	if len(r.Instances) == 0 {
		return r.CreatedAt
	}
	return slices.MinFunc(r.Instances, func(a, b StartupInstance) int { return a.CreatedAt.Compare(b.CreatedAt) }).CreatedAt
}

// coverStartup is req with the window and the scope it leaves out chosen so
// that the collection covers its deployments since their startup: from just
// before it began (at least minStartupWindow, at most MaxBundleWindow),
// with the instances removed since, whose logs and events outlive them, and
// the nodes where a deployment that has no instance yet is prepared. Over
// the bounds, what did not start comes first and what runs last.
func (m *Manager) coverStartup(req BundleRequest, now time.Time) (BundleRequest, error) {
	var waiting, running []StartupInstance
	var preparation []string
	from := now.Add(-minStartupWindow)
	for _, id := range req.DeploymentIDs {
		records, err := m.sources.DeploymentStartup(id)
		if err != nil {
			return req, err
		}
		if at := records.began().Add(-startupLead); at.Before(from) {
			from = at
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
	present := slices.Concat(waiting, running)
	chosen := waiting
	for _, id := range req.DeploymentIDs {
		named, err := m.sources.EventInstances(id, req.From, req.To, MaxBundleInstances)
		if err != nil {
			return req, err
		}
		removed := slices.DeleteFunc(named, func(n StartupInstance) bool {
			return slices.ContainsFunc(present, func(p StartupInstance) bool { return p.UUID == n.UUID })
		})
		chosen = append(chosen, removed[:min(len(removed), maxRemovedInstances)]...)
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
