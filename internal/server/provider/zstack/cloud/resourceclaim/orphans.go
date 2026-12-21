package resourceclaim

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/provider/zstack/cloud/inventory"
	cloudstore "gpuworks.ai/gpuworks/internal/server/store/zstack/cloud"
)

// orphanLeaseGrace is how old a lease must be before a missing instance row
// makes it an orphan. BeforeCreate reserves before the controller writes the
// instance rows (controller/unit_launch.go), so a younger lease may belong to
// an instance still being created. It counts from the reservation, not from
// the instance's removal, so it gives a removed instance's container no time
// of its own.
const orphanLeaseGrace = 10 * time.Minute

// settleOrphanedLeases deals with the leases on these GPUs whose instance no
// longer exists. A lease belongs to the instance it was reserved for, and the
// controller releases it when it retires that instance
// (AfterInstanceTerminal). A force delete, a deployment removed together with
// its model, and a node delete remove instance rows without passing there, so
// their leases outlive the instance; left alone, the card's next reservation
// fails forever while the scheduler, which reads only instance rows, keeps
// placing on it. Judging the owner at the next reservation covers every path
// that deletes a row, including one added later.
//
// An orphan on a card the Cloud still shows disabled under this server's note,
// reserved for this node, needs no Cloud write: the reservation shares the
// card with it as with any holder, and the orphan is handed over afterwards
// (handOver, released in the ledger only once the new lease exists). Any other
// orphan (the card drifted back to enabled, its node was deleted, or an
// earlier release is still pending) is released now, and released reports it
// so the caller reads the card again. The caller holds resourceMu.
func (s *Service) settleOrphanedLeases(ctx context.Context, host *cloudstore.CloudHost, resource inventory.CloudResource, ownership string, gpuIDs []string, instanceUUID string) (handOver []uint, released bool, err error) {
	cutoff := s.now().Add(-orphanLeaseGrace)
	for _, gpuID := range gpuIDs {
		holders, err := s.cloudStore.ActiveCloudResourceLeasesForResource(host.ProviderID, "gpu", gpuID)
		if err != nil {
			return nil, released, err
		}
		for _, holder := range holders {
			orphan, err := s.orphaned(holder, instanceUUID, cutoff)
			if err != nil {
				return nil, released, err
			}
			if !orphan {
				continue
			}
			if holder.State == cloudstore.CloudLeaseReserved && holder.NodeUUID == host.NodeUUID && stillHeldFor(resource, gpuID, ownership) {
				handOver = append(handOver, holder.ID)
				continue
			}
			// The orphan's node may have been deleted and the host enrolled
			// again under a new node: its ownership note is this node's (the
			// note names only the server), so the release does not depend on
			// a node row that is gone.
			if err := s.releaseCloudResourceLeaseFor(ctx, holder.ID, host.NodeUUID); err != nil {
				return nil, released, fmt.Errorf("release Cloud resource lease %d of removed instance %s: %w", holder.ID, holder.InstanceUUID, err)
			}
			released = true
		}
	}
	return handOver, released, nil
}

// stillHeldFor reports whether the Cloud shows the GPU disabled under this
// server's ownership note, as a reservation of it left it.
func stillHeldFor(resource inventory.CloudResource, gpuID, ownership string) bool {
	for _, gpu := range resource.GPUs {
		if gpu.ExternalID == gpuID {
			return strings.EqualFold(gpu.State, "Disabled") && hasGPUOwnershipDescription(gpu.Description, ownership)
		}
	}
	return false
}

// handOverOrphanedLeases releases the orphans the reservation shared their
// cards with. The new leases now hold the cards, so each release changes the
// ledger only (releaseCloudResourceLease writes nothing to the Cloud while
// another holder remains). A release that fails leaves an orphan beside a
// live holder, which the next reservation of the card hands over again; the
// reservation itself has succeeded and is not undone for it.
func (s *Service) handOverOrphanedLeases(ids []uint) {
	for _, id := range ids {
		if err := s.cloudStore.SetCloudResourceLeaseState(id, cloudstore.CloudLeaseReleased, ""); err != nil {
			slog.Default().Warn("hand over a Cloud resource lease of a removed instance", "lease", id, "err", err)
		}
	}
}

// orphaned reports whether a lease belongs to an instance that no longer
// exists. A settled reservation qualifies, and so does a release a refused or
// unanswered Cloud write left pending: nothing else resumes it, and the card
// would stay locked behind it. A pending reservation is not judged: whether
// the Cloud disabled the card is unknown, and it stays protected until it is
// observed.
func (s *Service) orphaned(lease cloudstore.CloudResourceLease, instanceUUID string, cutoff time.Time) (bool, error) {
	switch lease.State {
	case cloudstore.CloudLeaseReserved, cloudstore.CloudLeaseReleasePending:
	default:
		return false, nil
	}
	if lease.InstanceUUID == "" || lease.InstanceUUID == instanceUUID || lease.CreatedAt.After(cutoff) {
		return false, nil
	}
	exists, err := s.nodes.InstanceExists(lease.InstanceUUID)
	if err != nil {
		return false, err
	}
	return !exists, nil
}
