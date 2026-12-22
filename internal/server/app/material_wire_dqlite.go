//go:build linux && dqlite

package app

import (
	"context"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/materialdigest"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

type materialProofTiming = materials.ProofTiming

func materialProofTimingFor(tier storagetier.Tier) materialProofTiming {
	return materials.ProofTimingFor(tier)
}

func (b *enrollmentBundle) materialBundle() *materials.Bundle {
	if b == nil {
		return nil
	}
	return &materials.Bundle{
		DataDir:       b.dataDir,
		ClusterID:     b.info.ClusterID,
		CAFingerprint: b.info.CAFingerprint,
		Protocol:      b.info.Protocol,
		PublicURL:     b.info.PublicURL,
		Trust:         b.trust,
		Presented:     b.presented,
	}
}

func (a *App) matSvc() *materials.Service {
	if a == nil {
		return nil
	}
	a.materials.WireHost(func() materials.Host { return a.materialHost() })
	return &a.materials
}

// materialHost builds the callbacks the material service reads. The service
// wires it once; anything the member replaces later (its store after joined
// classification, its enrollment server) is read through a callback.
func (a *App) materialHost() materials.Host {
	return materials.Host{
		DataDir: a.cfg.DataDir,
		Log:     a.log,
		Repo:    func() materialmodel.Repo { return a.store.MaterialRepo() },
		IsGeneration: func() bool {
			return a.ha != nil && a.ha.generation()
		},
		ReadBundle: func(allowPending bool) (*materials.Bundle, error) {
			b, err := readEnrollmentBundle(a.cfg.DataDir, allowPending)
			return b.materialBundle(), err
		},
		ClusterBundle: func() (*materials.Bundle, bool) {
			b, ok := a.clusterMaterialBundle()
			return b.materialBundle(), ok
		},
		Receiver: func() *materials.Receiver {
			if a.enrollment == nil {
				return nil
			}
			return a.enrollment.materialReceiver
		},
		Requests: func() *materials.RequestTracker {
			if a.enrollment == nil {
				return nil
			}
			return a.enrollment.materialRequests
		},
		IngestMetrics: func(node string, samples []proto.MetricSample) {
			if obs := a.activeObs(); obs != nil {
				obs.IngestMetrics(node, samples)
			}
		},
		ProofTiming:        processMaterialProofTiming,
		Invalidate:         a.invalidateCandidateMaterialEligibility,
		InvalidateOutcome:  a.invalidateCandidateMaterialEligibilityOutcome,
		SingleMemberClosed: a.singleMemberTrustClosed,
		SingleMemberEpoch:  a.singleMemberTrustEpoch,
		ReopenSingleMember: func(epoch uint64) { a.reopenSingleMemberTrust(epoch) },
		WaitForWorkerProof: func(ctx context.Context, maxWait time.Duration) error {
			a.materialEligibilityMu.Lock()
			eligibility := a.materialEligibility
			a.materialEligibilityMu.Unlock()
			return eligibility.WaitForWorkerProof(ctx, maxWait)
		},
	}
}

func (a *App) activeObs() *observability {
	if a == nil {
		return nil
	}
	if a.obs != nil {
		return a.obs
	}
	g, ok := a.currentClosedBusiness().(*closedBusinessGeneration)
	if !ok || g == nil {
		return nil
	}
	g.phaseMu.Lock()
	b, stopping := g.business, g.stopping
	g.phaseMu.Unlock()
	if stopping || b == nil {
		return nil
	}
	return b.obs
}

func (a *App) materialHolder(clustered bool) memberdata.Holder {
	return a.matSvc().MaterialHolder(clustered)
}

func (a *App) currentMaterialHolders() *materials.Holders {
	return a.matSvc().CurrentHolders()
}

func (a *App) currentMaterialDigests() *materialdigest.Cache {
	return a.matSvc().CurrentDigests()
}

func (a *App) currentProofRenewals() *materials.ProofRenewalHealth {
	return a.matSvc().CurrentProofRenewals()
}

func (a *App) currentMaterialReplicas() *materials.ReplicaHealth {
	return a.matSvc().CurrentReplicas()
}

func (a *App) materialDigestsAnswer() *dto.MemberMaterialDigests {
	return a.matSvc().DigestsAnswer()
}

func (a *App) memberMaterialsAnswer(now time.Time) *dto.MemberMaterials {
	return a.matSvc().MemberMaterialsAnswer(now)
}

func (a *App) memberMaterialsObservation(now time.Time) *enrollment.ClusterMemberMaterials {
	return a.matSvc().MemberMaterialsObservation(now)
}

func (a *App) materialReplicasAnswer() *dto.MemberMaterialReplicas {
	return a.matSvc().ReplicasAnswer()
}

func (a *App) proofRenewalsAnswer() *dto.MemberProofRenewals {
	return a.matSvc().ProofRenewalsAnswer()
}

func (a *App) installMaterialService(receiver *materials.Receiver) {
	a.matSvc().InstallService(receiver)
}

func (a *App) releaseMaterialDigests(server *enrollmentServer) {
	if server == nil {
		return
	}
	a.matSvc().ReleaseDigests(server.materialReceiver)
}

func (a *App) runMaterialReplication(ctx context.Context, interval time.Duration) {
	a.matSvc().RunReplication(ctx, interval)
}

func (a *App) peersAnswer(now func() time.Time, interval time.Duration) func(context.Context) bool {
	return a.matSvc().PeersAnswer(now, interval)
}

func (a *App) observeOwnCanonicalReplica(issue *materials.OwnCanonicalReplicaIssue) {
	a.matSvc().ObserveOwnCanonicalReplica(issue)
}

func (a *App) holdOwnMaterialCopy(digest string) {
	a.matSvc().HoldOwnCopy(digest)
}

func (a *App) openMaterialHolders(ctx context.Context, bundle *enrollmentBundle, self uint64) error {
	return a.matSvc().OpenHolders(ctx, bundle.materialBundle(), self)
}

func (a *App) completeMaterialsLogged(ctx context.Context, bundle *enrollmentBundle, self uint64) {
	a.matSvc().CompleteMaterialsLogged(ctx, bundle.materialBundle(), self)
}

func (a *App) takeOverBatchFiles(ctx context.Context, bundle *enrollmentBundle) {
	a.matSvc().TakeOverBatchFiles(ctx, bundle.materialBundle())
}

func (a *App) replicateMaterialCycle(ctx context.Context, bundle *enrollmentBundle, sourceID uint64, sourceKey string, expected materialmodel.ClusterIdentity, grant materialmodel.ClusterMembershipGrant, installedDigest string, sameMembers, forceInstall bool, carried materials.Veto) error {
	return a.matSvc().ReplicateCycle(ctx, bundle.materialBundle(), sourceID, sourceKey, expected, grant, installedDigest, sameMembers, forceInstall, carried)
}

func (a *App) materialReplicationPassFailed(err error) {
	a.matSvc().ReplicationPassFailed(err)
}

func (a *App) materialReplicationPassCompleted() {
	a.matSvc().ReplicationPassCompleted()
}
