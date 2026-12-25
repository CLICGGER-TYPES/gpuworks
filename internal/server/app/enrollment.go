//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func verifyEnrollmentState(ctx context.Context, st *store.Store, bundle *enrollmentBundle) error {
	current, err := st.ClusterIdentity(ctx)
	if bundle == nil {
		if errors.Is(err, store.ErrClusterNotInitialized) {
			return nil
		}
		if err != nil {
			return err
		}
		return errors.New("cluster enrollment identity exists but local materials are missing; restore them before starting")
	}
	if err != nil {
		return err
	}
	if current.ClusterID != bundle.info.ClusterID || current.CAFingerprint != bundle.info.CAFingerprint || current.Protocol != bundle.info.Protocol {
		return errors.New("local enrollment materials do not match the database cluster identity")
	}
	return nil
}

func prepareEnrollmentServer(bundle *enrollmentBundle, st *store.Store, signer *auth.TokenSigner, log *slog.Logger, catalog *packages.Store) (*enrollmentServer, error) {
	return prepareEnrollmentServerWithOwner(bundle, st, signer, log, catalog, nil, nil)
}

// enrollmentObservation puts the member observation routes of a listener
// that has no closed listener behind it in front of its prepared routes.
type enrollmentObservation func(prepared http.Handler, requests *materials.RequestTracker) http.Handler

// prepareEnrollmentServerWithOwner borrows the running closed listener's
// material owner when preparing routes for a later live handler transfer.
func prepareEnrollmentServerWithOwner(bundle *enrollmentBundle, st *store.Store, signer *auth.TokenSigner, log *slog.Logger, catalog *packages.Store, owner *enrollmentServer, observation enrollmentObservation) (*enrollmentServer, error) {
	return prepareEnrollmentServerWithClosure(bundle, st, signer, log, catalog, owner, observation, nil, nil, nil)
}

func clusterLiveMemberReader(st *store.Store) func(context.Context) ([]store.ClusterLiveMember, error) {
	if st == nil {
		return nil
	}
	node, ok := st.ClusterMembershipNode()
	if !ok {
		return nil
	}
	return func(ctx context.Context) ([]store.ClusterLiveMember, error) {
		members, err := node.Members(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]store.ClusterLiveMember, len(members))
		for i, m := range members {
			out[i] = store.ClusterLiveMember{ID: m.ID, Address: m.Address, Role: m.Role}
		}
		return out, nil
	}
}

func prepareEnrollmentServerWithClosure(bundle *enrollmentBundle, st *store.Store, signer *auth.TokenSigner, log *slog.Logger, catalog *packages.Store, owner *enrollmentServer, observation enrollmentObservation, closure func() *messages.Refusal, clusterClock func() time.Time, proxies *auth.ProxyTrust) (*enrollmentServer, error) {
	if bundle == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	memberSvc := clusterMembershipService(st, bundle)
	var membership api.ClusterMembership
	if memberSvc != nil {
		membership = memberSvc
	}
	liveMembers := clusterLiveMemberReader(st)
	var checkInUse func(context.Context, string, time.Time) (bool, error)
	if memberSvc != nil {
		checkInUse = memberSvc.IsAdmissionInUse
	}
	handler, err := api.ClusterEnrollmentRouter(ctx, api.ClusterEnrollmentDeps{Store: st, Signer: signer, Issuer: bundle.issuer, PublicURL: bundle.info.PublicURL, StorageTier: bundle.info.StorageTier,
		Membership: membership, ReleaseExpiredAtAddress: clusterExpiredAddressReleaser(memberSvc), LiveMembers: liveMembers, CheckAdmissionInUse: checkInUse, Closure: closure, ClusterClock: clusterClock, Proxies: proxies})
	if err != nil {
		return nil, err
	}
	var receiver *materials.Receiver
	var requests *materials.RequestTracker
	if owner != nil {
		route, ok := st.ClusterSessionRoute()
		if !ok || route.ID == 0 || owner.materialReceiver == nil || owner.materialRequests == nil || owner.materialReceiver.MemberID() != route.ID || bundle.dataDir == "" {
			return nil, errors.New("closed enrollment material owner does not match the local member")
		}
		root, err := filepath.EvalSymlinks(bundle.dataDir)
		if err != nil {
			return nil, err
		}
		if owner.materialReceiver.Root() != filepath.Join(root, "material-replicas") {
			return nil, errors.New("closed enrollment material owner has a different replica root")
		}
		receiver, requests = owner.materialReceiver, owner.materialRequests
	} else if route, ok := st.ClusterSessionRoute(); ok && route.ID != 0 && bundle.dataDir != "" {
		root := filepath.Join(bundle.dataDir, "material-replicas")
		if err := os.MkdirAll(root, 0o700); err != nil {
			return nil, err
		}
		if err := materials.SyncDir(bundle.dataDir); err != nil {
			return nil, err
		}
		receiver, err = materials.NewReceiver(root, route.ID)
		if err != nil {
			return nil, err
		}
		receiver.SetLog(log)
		receiver.SetDigests(materials.NewDigestCache(receiver, log, processMaterialProofTiming()))
		if err := materials.RecoverOrphanedTransfers(ctx, receiver); err != nil {
			return nil, err
		}
	}
	if (receiver != nil || observation != nil) && requests == nil {
		requests = materials.NewRequestTracker()
	}
	handler = enrollmentMaterialHandlerWithMemberRoutes(bundle, st, handler, catalog, receiver, requests, memberSvc, closure, log)
	if observation != nil {
		handler = observation(handler, requests)
	}
	server, err := newEnrollmentServer(bundle.info.ListenAddress, accessLogHandler(log, handler), bundle.tls, log)
	if err != nil {
		return nil, err
	}
	server.materialRequests = requests
	server.materialReceiver = receiver
	return server, nil
}

// EnrollmentAddr is empty until enrollment has been explicitly initialized.
func (a *App) EnrollmentAddr() string {
	if a.enrollment == nil {
		return ""
	}
	return a.enrollment.Addr()
}

func (a *App) stopEnrollment() {
	if a.enrollment == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), enrollmentShutdownTimeout)
	defer cancel()
	if err := a.enrollment.Close(ctx); err != nil {
		a.log.Warn("enrollment HTTPS forced shutdown", "err", err)
	}
	_ = a.enrollment.Wait()
	a.releaseMaterialDigests(a.enrollment)
}
