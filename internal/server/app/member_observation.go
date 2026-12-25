//go:build linux && dqlite

package app

import (
	"context"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"log/slog"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/clustergeneration"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// What the member observation handlers read. An established member's
// session and a single member's open store both provide all three.
type (
	quorumFactsReader interface {
		ReadLocalQuorumFactsForCluster(context.Context, store.ClusterIdentity, string) (bool, store.MaintenancePhaseState, []store.ClusterAdmission, cluster.QuorumProof, error)
	}
	quorumDiscoveryReader interface {
		ReadQuorumDiscoveryForCluster(context.Context, store.ClusterIdentity, string) (store.ClusterAdmission, []store.ClusterTransportMember, error)
	}
	clusterUpgradeStepper interface {
		ClusterUpgrade(context.Context, store.ClusterIdentity, string, string) (store.ClusterUpgradeStatus, bool, bool, error)
	}
	memberObserver interface {
		quorumFactsReader
		quorumDiscoveryReader
		clusterUpgradeStepper
	}
)

var (
	_ memberObserver = (*store.LegacyJoinedRaftSession)(nil)
	_ memberObserver = (*store.SingleMemberObservation)(nil)
)

// registerMemberObservation mounts the routes other members and the
// cluster's commands ask every member: the quorum facts, the discovery of
// the members, the upgrade steps, the storage stall warning, the cluster
// generation (docs/adr/0137) and this member's part of a diagnostics
// collection. Every listener of a member
// mounts them through here, so a route added here is served by all of them.
// The quorum routes are required; an upgrade, storage stall or diagnostics
// route that cannot be built is left out and the reason logged, and the
// member still starts.
func registerMemberObservation(router chi.Router, bundle *enrollmentBundle, session joinedRaftSession, requests *materials.RequestTracker, agents func() (int, bool), local Config, log *slog.Logger, generation *clustergeneration.Watch, materials func() *enrollment.ClusterMemberMaterials, build func() enrollment.ClusterBuildResponse, memberRoute func() *enrollment.ClusterMemberRoute, headroom ...func() *enrollment.ClusterStorageHeadroom) error {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	facts, err := closedQuorumFactsHandler(bundle, session, requests, log)
	if err != nil {
		return err
	}
	discovery, err := closedQuorumDiscoveryHandler(bundle, session, requests)
	if err != nil {
		return err
	}
	router.Post(enrollment.ClusterQuorumFactsPath, facts)
	router.Post(enrollment.ClusterQuorumDiscoveryPath, discovery)
	if upgrade, err := clusterUpgradeHandler(bundle, session, requests, agents); err != nil {
		log.Error("cluster upgrade route is not served: this member cannot be asked its upgrade status", "err", err)
	} else {
		router.Post(enrollment.ClusterUpgradePath, upgrade)
	}
	if stalls, err := clusterStorageStallsHandler(bundle, requests, local); err != nil {
		log.Error("storage stall route is not served: this member cannot be asked its storage stall warning", "err", err)
	} else {
		router.Post(enrollment.ClusterStorageStallsPath, stalls)
	}
	var liveHeadroom func() *enrollment.ClusterStorageHeadroom
	if len(headroom) > 0 {
		liveHeadroom = headroom[0]
	}
	if hr, err := clusterStorageHeadroomHandler(bundle, requests, local, liveHeadroom); err != nil {
		log.Error("storage headroom route is not served: this member cannot be asked its storage headroom", "err", err)
	} else {
		router.Post(enrollment.ClusterStorageHeadroomPath, hr)
	}
	if matHandler, err := clusterMaterialsHandler(bundle, requests, local, materials); err != nil {
		log.Error("materials route is not served: this member cannot be asked its material gaps", "err", err)
	} else {
		router.Post(enrollment.ClusterMaterialsPath, matHandler)
	}
	if buildHandler, err := clusterBuildHandler(bundle, requests, local, build); err != nil {
		log.Error("cluster build route is not served: other members cannot learn this member's build", "err", err)
	} else {
		router.Post(enrollment.ClusterBuildPath, buildHandler)
	}
	if routeHandler, err := clusterMemberRouteHandler(bundle, requests, local, memberRoute); err != nil {
		log.Error("member route observation is not served: other members cannot read this member's route verdict", "err", err)
	} else {
		router.Post(enrollment.ClusterMemberRoutePath, routeHandler)
	}
	if generation != nil {
		if answer, err := clusterGenerationHandler(bundle, requests, generation); err != nil {
			log.Error("cluster generation route is not served: other members cannot learn this member's generation", "err", err)
		} else {
			router.Post(enrollment.ClusterGenerationPath, answer)
		}
	}
	registerClusterDiagnostics(router, bundle, requests, local, log)
	registerClusterObservabilitySnapshot(router, bundle, requests, local, log, liveHeadroom)
	registerClosedMemberExtensions(router, bundle, requests, local, log)
	return nil
}
