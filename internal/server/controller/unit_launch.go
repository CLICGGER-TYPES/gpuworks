package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// materialMissingRecheck is how soon a deployment waiting on a catalog package
// or runtime asset not yet held on this member is re-checked (ADR 0148
// decision 5).
const materialMissingRecheck = 5 * time.Second

// runtimeAssetPreparer checks that the runtime assets of an instance to be
// launched are readable on this member (fetching their package on demand in a
// cluster); *hub.Hub implements it.
type runtimeAssetPreparer interface {
	PrepareRuntimeAssets([]proto.RuntimeAsset) error
}

// groupPollInterval is how often a generation waiting for its ranks' model
// and image is re-checked.
const groupPollInterval = 10 * time.Second

// tenantHoldRecheck is how soon a deployment its disabled tenant holds is
// looked at again (tenant_wait.go): enabling the tenant queues it at once,
// so this is only the backstop for an event the bus coalesced away.
const tenantHoldRecheck = time.Minute

// imagePrePuller pulls an image onto a node ahead of any launch; the hub
// implements it (hub.PullImage) and records the result on the image's node
// row.
type imagePrePuller interface {
	PullImage(ctx context.Context, imageID uint, targetNodeUUID string, fetch imagecatalog.FetchRequest) (*store.ImageNode, error)
}

// imagePrePulled reports whether the deployment's image is on the node,
// asking the node to pull it when it is not, from the same candidates a
// launch would try (the template's sources included). An image the catalog
// does not know, or a hub that cannot pre-pull, leaves the pull to the launch
// as for any other instance. A pull that failed is said on the deployment and
// tried again.
func (c *Controller) imagePrePulled(ctx context.Context, dep *store.Deployment, node *store.Node) bool {
	puller, ok := c.hub.(imagePrePuller)
	if !ok {
		return true
	}
	image, err := c.store.ResolveImageRef(dep.Image)
	if err != nil {
		return true
	}
	if row, err := c.store.ImageNode(image.ID, node.ID); err == nil {
		if row.State == store.ImageStatePresent {
			return true
		}
		if row.State == store.ImageStateFailed && row.Source != "peer" {
			c.recordUnschedulable(dep, scheduler.ImageDeliveryFailed(node.UUID, dep.Image, row.Source, row.Message))
		}
	}
	fetch := imagecatalog.FetchRequest{Copies: c.deploymentImageCopies(dep)}
	// PullImage returns the running attempt instead of starting another.
	if _, err := puller.PullImage(ctx, image.ID, node.UUID, fetch); err != nil {
		c.log.Warn("generation image pre-pull", "dep", dep.ID, "node", node.UUID, "err", err)
	}
	return false
}

// deploymentImageCopies are the references that name a deployment's image:
// its template's sources, the catalog's, the image itself.
func (c *Controller) deploymentImageCopies(dep *store.Deployment) []string {
	selection, _ := deploy.DecodeCatalogSelection([]byte(dep.CatalogSelectionSnapshot))
	return c.store.ImageCopies(dep.Image, selection.ImageSourcesFor(dep.Image))
}

// rankLaunch is one rank of a generation, planned and not yet written: the
// node it runs on, its assembled launch, and what its instance row records.
type rankLaunch struct {
	node          *store.Node
	plan          planning.LaunchPlan
	port          int
	modelHostPath string
	// reads are the model files the instance mounts.
	reads  []store.InstanceModelFile
	extras instanceExtras
}

// launchGeneration launches one generation of a unit on the picked nodes:
// the leader, then every follower with the leader's group identity. A
// generation is placed as a whole (a gang): every rank is planned first, and
// only when all of them fit are their instances written, in one transaction.
// A rank that does not fit leaves nothing behind - no card held by a leader
// whose follower has nowhere to go, no failed attempt against the retry budget
// - and records why, so the replica waits for room. It reports whether the
// generation was written.
func (c *Controller) launchGeneration(ctx context.Context, deployment *unitDeployment, model *store.Model, slot planning.UnitSlot, nodes []*store.Node, attempt int, rec *replicaRecovery) (bool, error) {
	// Read again just before the write: a tenant disabled while the pass
	// picked nodes gets nothing written (tenant_wait.go).
	if c.tenantHolds(deployment.dep) {
		return false, nil
	}
	if refused := c.refuseSharedNode(deployment, nodes); refused {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	nodeIDs := make([]uint, len(nodes))
	for i, node := range nodes {
		nodeIDs[i] = node.ID
	}
	release, pinned := c.store.TryPinNodeCaches(nodeIDs)
	if !pinned {
		// A cache eviction owns one of the nodes (which one is the store's
		// to know, so a single-node replica names it and a multi-node one
		// does not). The wait is recorded, and the re-check stays the short
		// poll: the refusal record's own requeue is a whole timeout window,
		// and an eviction of another model never wakes this deployment.
		at := ""
		if len(nodes) == 1 {
			at = nodes[0].DisplayName()
		}
		c.recordUnitWait(deployment.dep, deployment, waitingStageCacheEviction, at)
		c.q.addAfter(depKey(deployment.dep.ID), groupPollInterval)
		return false, nil
	}
	// Keep every ready model component alive until persistGeneration commits
	// the instance references used by eviction's final eligibility check.
	// PD ranks use the same barrier before their readiness lookup below.
	defer release()
	if deployment.pd != nil {
		return c.launchPDGeneration(ctx, deployment, model, slot, nodes, attempt)
	}
	dep := deployment.dep
	var group netplan.Group
	rank := planning.GroupRank{Ranks: len(nodes)}
	if slot.Unit.MultiNode() {
		// Every rank uses the network its replica's nodes share, decided
		// afresh at each launch so network changes reach newly started
		// instances. Replicas exchange nothing, so each resolves its own.
		members := make([]store.Node, 0, len(nodes))
		for _, node := range nodes {
			members = append(members, *node)
		}
		resolved, err := c.networks.ComputeGroup(members)
		if err != nil {
			return false, fmt.Errorf("deployment %d compute network: %w", dep.ID, err)
		}
		if err := planning.CheckGroupNetwork(members, resolved); err != nil {
			return false, fmt.Errorf("deployment %d compute network: %w", dep.ID, err)
		}
		group = resolved
		// Each generation is its own group: two replicas launched at the
		// same attempt must not read as one generation.
		prefix := dep.DistGroup
		if prefix == "" {
			prefix = fmt.Sprintf("deployment-%d", dep.ID)
		}
		rank.Group, rank.Attempt = prefix+"-"+auth.NewUUID()[:8], attempt
		master, err := replicaMaster(dep, nodes[0], group)
		if err != nil {
			return false, err
		}
		rank.Master = master
		rank.Peers = planning.GroupPeers(nodes, group)
	}
	launches := make([]rankLaunch, 0, len(nodes))
	for index, node := range nodes {
		rank.Rank = index
		var unit *planning.UnitRecord
		if index == 0 {
			unit = &planning.UnitRecord{Key: slot.Key, Followers: slot.Unit.FollowersKey()}
		}
		launch, refusal, yield, err := c.planRank(ctx, dep, node, model, group, rank, slot.Unit.Index, unit, rec)
		if err != nil {
			return false, err
		}
		if launch == nil {
			if !deployment.refused {
				c.recordRankWait(dep, refusal, yield, rank, node)
				deployment.refused = true
			} else if refusal != nil && yield != nil {
				c.noteYieldWait(dep, *refusal, yield)
			}
			return false, nil
		}
		launches = append(launches, *launch)
	}
	return c.persistGeneration(ctx, dep, launches, deployment.replaces[unitRefOf(slot.Unit)])
}

// refuseSharedNode refuses a generation that would put two of its ranks on one
// node. Ranks are planned before any is written, so each is checked against
// the node as it stands; two on the same node would each count the same free
// cards. Replica lists are validated to name distinct nodes, so this only
// guards against a placement that slipped past that.
func (c *Controller) refuseSharedNode(deployment *unitDeployment, nodes []*store.Node) bool {
	seen := make(map[uint]int, len(nodes))
	for index, node := range nodes {
		if first, dup := seen[node.ID]; dup {
			if !deployment.refused {
				c.recordUnschedulableRank(deployment.dep, scheduler.Reason{Code: scheduler.ReasonPlacementRejected, Params: map[string]any{
					"detail": fmt.Sprintf("ranks %d and %d of one replica are on the same node", first, index)}}, &rankPlace{Rank: index, Node: node})
				deployment.refused = true
			}
			return true
		}
		seen[node.ID] = index
	}
	return false
}

// recordRankRefusal records why a rank held its generation back. A nil
// refusal is a rank whose model is still arriving, which says so elsewhere.
func (c *Controller) recordRankRefusal(dep *store.Deployment, refusal *scheduler.Reason, rank planning.GroupRank, node *store.Node) {
	c.recordRankWait(dep, refusal, nil, rank, node)
}

// recordRankWait is recordRankRefusal with what a refusal that waits for
// holders to yield waits for (LaunchPlan.YieldWait).
func (c *Controller) recordRankWait(dep *store.Deployment, refusal *scheduler.Reason, yield *planning.LaunchYield, rank planning.GroupRank, node *store.Node) {
	if refusal == nil {
		return
	}
	c.recordRefusal(dep, *refusal, yield, rankAt(rank, node))
}

// rankAt is where a refusal of rank on node is recorded: the rank of a
// multi-node generation, nil for a single-node replica.
func rankAt(rank planning.GroupRank, node *store.Node) *rankPlace {
	if rank.Ranks > 1 {
		return &rankPlace{Rank: rank.Rank, Node: node}
	}
	return nil
}

// placementCompensationTimeout bounds releasing a placement's external
// reservations (provider.InferenceNodeLifecycleHandler.OnCreateFailed) after
// the placement was not written. A term that lost its role waits for this
// release before it returns, so it is of the order of the supervisor's drain
// limit; a release that runs out leaves the lease to the platform's orphan
// settlement, which releases leases whose instance does not exist.
const placementCompensationTimeout = 10 * time.Second

// persistGeneration writes a planned generation's instances in one
// transaction, then starts each on its node and re-queues the deployment. It
// reports whether the generation was written: a generation its tenant's
// count limits refuse (admitCounts), or a rank whose node's external
// resources (a cloud platform's GPU leases, provider.
// InferenceNodeLifecycleHandler) cannot be reserved, leaves nothing
// written, the ranks reserved before it released, and the refusal recorded
// (recordReservationRefused). replaced are the instances a drain's
// replacement takes over from, which the count limits credit it with.
func (c *Controller) persistGeneration(ctx context.Context, dep *store.Deployment, launches []rankLaunch, replaced []store.Instance) (launched bool, err error) {
	if prep, ok := c.hub.(runtimeAssetPreparer); ok {
		for _, launch := range launches {
			if assetErr := prep.PrepareRuntimeAssets(launch.plan.Resolved.RuntimeAssets); assetErr != nil {
				if c.recordMaterialUnavailable(dep, assetErr) {
					return false, nil
				}
				return false, fmt.Errorf("deployment %d runtime assets: %w", dep.ID, assetErr)
			}
		}
	}
	insts := make([]*store.Instance, 0, len(launches))
	reads := make([][]store.InstanceModelFile, 0, len(launches))
	observation := c.observationFor(dep)
	for _, launch := range launches {
		reads = append(reads, launch.reads)
		startTimeout := launch.plan.Resolved.StartTimeoutSeconds
		if startTimeout <= 0 {
			startTimeout = c.instanceStartTimeout(dep)
		}
		if c.startTimeout > 0 {
			startTimeout = c.startTimeout
		}
		inst, err := scheduledInstance(dep, launch.plan, launch.port, launch.modelHostPath, startTimeout, launch.node, launch.extras, observation)
		if err != nil {
			return false, err
		}
		insts = append(insts, inst)
	}
	// The count limits go first: a refused generation reserves nothing. A
	// drain's replacement names the replica it takes over from in its rows,
	// so no other launch is credited for that replica (node_drain.go).
	counted, admitted := c.admitCounts(dep, launches, insts, replaced)
	if len(replaced) > 0 {
		for _, inst := range insts {
			inst.ReplacesInstance = replaced[0].UUID
		}
	}
	if !admitted {
		return false, nil
	}
	reserved := 0
	// owned says the reservations belong to written instance rows, which
	// release them when they end (AfterInstanceTerminal); the count limits
	// count the launch from then on.
	owned, settled := false, false
	defer func() {
		if !settled {
			c.settleCounts(counted, owned)
		}
		if owned || reserved == 0 {
			return
		}
		// The reservations are released whatever ended the pass: a term
		// that lost its role is cancelled, and a handler refuses a cancelled
		// context, so the release runs on its own bounded context.
		release, cancel := context.WithTimeout(context.WithoutCancel(ctx), placementCompensationTimeout)
		defer cancel()
		for index := range reserved {
			launch := launches[index]
			if releaseErr := c.inferenceNodeHandlerCreateFailed(release, launch.node, launch.plan.Output.Result.Plan.GPUIndexes, insts[index].UUID); releaseErr != nil {
				err = errors.Join(err, fmt.Errorf("external resource compensation: %w", releaseErr))
			}
		}
	}()
	for index, inst := range insts {
		launch := launches[index]
		if reserveErr := c.inferenceNodeHandlerBeforeCreate(ctx, launch.node, launch.plan.Output.Result.Plan.GPUIndexes, inst.UUID); reserveErr != nil {
			// Only the platform refusing the cards is recorded and backed
			// off from; a cancelled pass or a failure on this side (the
			// local database, a ledger conflict) fails the pass: the worker
			// logs it, and the deployment is reconciled again on its next
			// trigger (a node status batch, about every 2 s while it is
			// unsettled, or its next event) (provider.ReservationRefusedError).
			var refused *provider.ReservationRefusedError
			if ctx.Err() != nil || !errors.As(reserveErr, &refused) {
				return false, fmt.Errorf("deployment %d external resource reservation: %w", dep.ID, reserveErr)
			}
			c.recordReservationRefused(dep, launches, index, reserveErr)
			return false, nil
		}
		reserved++
	}
	// The rows commit only while this term's scheduling generation is
	// current; a term another member's has superseded gets
	// store.ErrStaleSchedulingGeneration, and its reservations are released.
	var warnings map[string]messages.Warning
	for i := range launches {
		if w := launches[i].plan.Output.ManualStartupWarning(); w != nil {
			if warnings == nil {
				warnings = make(map[string]messages.Warning)
			}
			warnings[insts[i].UUID] = *w
		}
	}
	if err := c.store.CreateInstancesWithWarnings(ctx, insts, reads, warnings); err != nil {
		owned = placementMayBeWritten(err)
		return false, fmt.Errorf("deployment %d placement: %w", dep.ID, err)
	}
	owned = true
	// The rows are written: the next read counts them, so the launch stops
	// counting as pending from then on rather than after the pushes.
	c.settleCounts(counted, true)
	settled = true
	c.waits.Done(dep.ID)
	// Every rank is pushed even when one push fails: the rows are written,
	// and a rank whose push is skipped would wait for a push nothing else
	// makes. A node that missed its push gets the desired state when it
	// reconnects.
	var pushErrs []error
	for index, inst := range insts {
		if err := c.startScheduledInstance(ctx, dep, launches[index].node, inst); err != nil {
			pushErrs = append(pushErrs, err)
		}
	}
	// CreateInstances emits instance events, but they can race the
	// controller's own reconciliation window (for example when an in-process
	// hub reports the desired state before the subscription observes the DB
	// commit). Explicitly queue the deployment after a successful push so a
	// replicas>1 deployment cannot stall forever after its first replica.
	c.q.add(depKey(dep.ID))
	return true, errors.Join(pushErrs...)
}

// placementMayBeWritten reports whether a generation whose write failed with
// err may still have been written, so its reservations are not released: a
// commit that lost its connection or its leader on the round trip may have
// committed, and releasing its cards would let the platform lease them again
// under a live instance. The store tells that failure apart
// (store.ErrPlacementOutcomeUnknown); any other failure, a refusal of the
// scheduling generation included, wrote nothing. Nothing is read back: a
// commit still on its way may not be visible yet.
func placementMayBeWritten(err error) bool {
	return errors.Is(err, store.ErrPlacementOutcomeUnknown) || errors.Is(err, store.ErrStopWriteOutcomeUnknown)
}

// planRank assembles and checks one rank of an ordinary or multi-node
// deployment without writing it. A nil launch means the rank cannot start
// now: refusal says why, or is nil while the rank's model is still arriving;
// yield is what a refusal that waits for holders to yield waits for.
func (c *Controller) planRank(ctx context.Context, dep *store.Deployment, node *store.Node, model *store.Model, group netplan.Group, rank planning.GroupRank, replica int, unit *planning.UnitRecord, rec *replicaRecovery) (*rankLaunch, *scheduler.Reason, *planning.LaunchYield, error) {
	files, ready, err := c.ensureDeploymentModelsPresent(ctx, node, dep, model, rank.Rank)
	if err != nil {
		return nil, nil, nil, err
	}
	if !ready {
		refusal, err := c.modelUnavailable(dep, node, model, rank.Rank)
		return nil, refusal, nil, err
	}
	req, templateLayer, modelHostPath, err := c.launchRequest(dep, node, model, &files)
	if err != nil {
		return nil, nil, nil, err
	}
	if rank.Ranks > 1 {
		// A multi-node generation rendezvous on its own replica's leader,
		// never on the address stored for another replica's.
		req.MasterAddr = rank.Master
		req.Placement = req.Placement.OnReplicaRank(replica, rank.Rank, node.UUID)
	}
	var compute *netplan.Resolved
	if resolved, ok := group.Ranks[node.ID]; ok {
		compute = &resolved
	}
	topology, err := planning.RankTopology(node, compute, rank)
	if err != nil {
		return nil, nil, nil, err
	}
	req.Topology = topology
	port, metricsPort := 0, 0
	if !topology.Headless {
		var rejected *scheduler.Reason
		if req.NeedsMetricsPort() {
			// A template that declares api.metrics.port: separate has a
			// second port reserved with the API port; it is part of the
			// instance's desired state from here on.
			var picked []int
			if picked, rejected = c.pickAPIPorts(node, dep, 1, 1); rejected == nil {
				port, metricsPort = picked[0], picked[1]
			}
		} else {
			var picked []int
			if picked, rejected = c.pickAPIPorts(node, dep, 1); rejected == nil {
				port = picked[0]
			}
		}
		if rejected != nil {
			return nil, rejected, nil, nil
		}
	}
	req.APIPort, req.MetricsPort = port, metricsPort
	plan, refusal, err := c.planRecovered(ctx, dep, node, req, templateLayer, rec, rank.Rank == 0)
	if err != nil || refusal != nil {
		return nil, refusal, plan.YieldWait(refusal), err
	}
	ports := []int{}
	if !topology.Headless {
		ports = []int{port}
		if metricsPort > 0 {
			ports = append(ports, metricsPort)
		}
	}
	return &rankLaunch{node: node, plan: plan, port: port, modelHostPath: modelHostPath, reads: files.reads(),
		extras: instanceExtras{Ports: ports, ExplainNetwork: topology.NNodes > 1, Unit: unit}}, nil, nil, nil
}

// replicaMaster is where a multi-node generation's ranks rendezvous: the
// deployment's stored master address when the replica is led from the node it
// was stored for (the first replica's leader; the store clears it when the
// list leads the first replica from another node), otherwise the leader's
// address on the network its replica shares. Leaders of different replicas
// are on different nodes, so they never share a master port.
func replicaMaster(dep *store.Deployment, leader *store.Node, group netplan.Group) (string, error) {
	if dep.MasterAddr != "" && leader.ID == dep.NodeID {
		return dep.MasterAddr, nil
	}
	if resolved, ok := group.Ranks[leader.ID]; ok && resolved.IP != "" {
		return resolved.IP, nil
	}
	return "", fmt.Errorf("deployment %d: replica leader %s has no address on its compute network", dep.ID, leader.DisplayName())
}

// instanceStartTimeout is the fallback for an older allocation with no resolved
// budget. Current launches take ResolveLaunch's decision; the harness override
// still wins so short hermetic failure paths remain testable.
func (c *Controller) instanceStartTimeout(dep *store.Deployment) int {
	if c.startTimeout > 0 {
		return c.startTimeout
	}
	if dep != nil && dep.StartTimeoutSec > 0 {
		return dep.StartTimeoutSec
	}
	return c.store.DeploymentPolicy().StartTimeoutSec
}
