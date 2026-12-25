//go:build linux && dqlite

package app

import (
	"context"
	"encoding/json"
	"errors"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// joinedRaftSession owns the local Raft process and runtime lease until a
// classified Store takes ownership. The waiting App does not use SQL or start
// material workers before that later handoff.
type joinedRaftSession interface {
	Close() error
}

// newWaitingJoinedApp is the closed listener boundary for a persisted joined
// member. Material services are deferred until its original Raft owner has
// classified the quorum-backed schema during Run.
func newWaitingJoinedApp(runtime *memberRuntime) (*App, error) {
	cfg, log, bundle := runtime.member.cfg, runtime.member.log, runtime.bundle
	if bundle == nil {
		return nil, errors.New("joined runtime requires local enrollment materials")
	}
	if err := verifyPersistedJoinedEnrollment(cfg, bundle); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	session, err := startWaitingJoinedRaft(ctx, cfg, bundle)
	if err != nil {
		return nil, err
	}
	if candidate, ok := session.(interface{ AwaitingMembershipProof() bool }); ok && candidate.AwaitingMembershipProof() {
		dbPath := cfg.DBPath
		if dbPath == "" && cfg.DataDir != "" {
			dbPath = filepath.Join(cfg.DataDir, "gpuworks.db")
		}
		if notice := joinedDatabaseListenNotice(dbPath + ".dqlite"); notice != "" {
			log.Info("joined database awaiting live spare membership proof before starting", "reason", notice)
		}
	}
	a := newWaitingClosedMemberApp(runtime, session)
	if err := a.prepareClosedFactsListener(bundle); err != nil {
		return nil, errors.Join(err, session.Close())
	}
	return a, nil
}

// Missing published HTTP coordinates leave only the public health listener.
// A prepared facts listener stays unstarted until Run owns its cleanup.
func (a *App) prepareClosedFactsListener(bundle *enrollmentBundle) error {
	if strings.TrimSpace(bundle.info.ListenAddress) == "" || strings.TrimSpace(bundle.info.PublicURL) == "" {
		return nil
	}
	server, err := newClosedFactsEnrollmentServerWithBuild(bundle, a.joinedRaft, a.cfg, a.log, a.businessHTTP.upgradeHold(), a.generationWatch(), a.headroomObservation(), a.memberBuildObservation, a.memberRouteObservation())
	if err != nil {
		return err
	}
	a.enrollment = server
	return nil
}

// newWaitingClosedMemberApp is the App of a member whose business is closed:
// it has no store yet and serves only its closed business gate.
func newWaitingClosedMemberApp(runtime *memberRuntime, session joinedRaftSession) *App {
	member := runtime.member
	log := member.log
	if log == nil {
		log = slog.Default()
	}
	gate := newBusinessHandlerGate(log)
	gate.refusals = runtime.refusals
	gate.hold = runtime.upgradeHold
	runtime.upgradeHold.setBusinessOpen(gate.openUnrecorded)
	gate.requireMaterialEligibility()
	// What an address serves is decided in front of the gate, open or
	// closed; a generation installed behind it is composed without a check
	// of its own (publicHandler).
	proxies, _ := publicProxyTrust(member.cfg)
	a := &App{cfg: member.cfg, log: log, bus: member.events, selfLog: member.cfg.SelfLog, ha: runtime,
		http: &http.Server{Handler: listenerEntry(notServedAnswer(proxies, log, member.cfg.DataDir), gate)}}
	a.joinedClosed, a.legacyClosed = true, true
	a.joinedRaft, a.businessHTTP = session, gate
	// Each generation reads this App's material service pointers through
	// the runtime (memberMaterialPointers), never a copy of its own.
	runtime.material = a.materialPointers()
	runtime.eligibility = a.currentClosedMaterialEligibility
	gate.grace = &a.proofGrace
	if source, ok := session.(clusterUpgradeProgressSource); ok {
		gate.upgradeProgress = newClusterUpgradeProgress(source)
		gate.upgradeProgress.hold = runtime.upgradeHold
	}
	gate.followMemberRoute(runtime.route)
	if responder := runtime.ensureEntryProofResponder(gate, proxies); responder != nil {
		gate.entryProof = responder
	}
	wireClusterUpgradeLaunchConfigNormalization(session)
	return a
}

func newClosedSeedApp(runtime *memberRuntime) (*App, error) {
	cfg, bundle := runtime.member.cfg, runtime.bundle
	if bundle == nil {
		return nil, errors.New("expanded seed requires local enrollment materials")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	session, err := startWaitingSeedRaft(ctx, cfg, bundle)
	if err != nil {
		return nil, err
	}
	a := newWaitingClosedMemberApp(runtime, session)
	if err := a.prepareClosedFactsListener(bundle); err != nil {
		return nil, errors.Join(err, session.Close())
	}
	return a, nil
}

// assembleClosedMemberMaterials borrows the existing Store and public gate.
// Failure leaves Store ownership with the caller, including its runtime lease.
func (a *App) assembleClosedMemberMaterials(ctx context.Context, bundle *enrollmentBundle, joined bool) error {
	cfg, log, st := a.cfg, a.log, a.store
	if err := ctx.Err(); err != nil {
		return err
	}
	if bundle == nil {
		return errors.New("closed cluster runtime requires local enrollment materials")
	}
	if err := verifyEnrollmentState(ctx, st, bundle); err != nil {
		return err
	}
	if !bundle.hasCertificate() {
		return errors.New("closed cluster runtime requires a local member certificate")
	}
	memberKey, err := bundle.trust.VerifyMember(bundle.leaf(), time.Now().UTC())
	if err != nil {
		return err
	}
	if joined {
		if err := verifyPersistedJoinedEnrollment(cfg, bundle); err != nil {
			return err
		}
	} else {
		admission, err := st.ClusterAdmissionForVerifiedKey(ctx, bundle.info.ClusterID, memberKey)
		if err != nil {
			return err
		}
		if admission.InvitationHash != "" {
			return errors.New("expanded runtime local member is not the admitted seed")
		}
	}
	route, ok := st.ClusterSessionRoute()
	if !ok || route.ID == 0 {
		return errors.New("closed cluster runtime has no local member route")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	root, err := filepath.EvalSymlinks(cfg.DataDir)
	if err != nil {
		return err
	}
	replicaDir := filepath.Join(root, "material-replicas")
	if err := os.MkdirAll(replicaDir, 0700); err != nil {
		return err
	}
	if err := materials.SyncDir(root); err != nil {
		return err
	}
	receiver, err := materials.NewReceiver(replicaDir, route.ID)
	if err != nil {
		return err
	}
	receiver.SetLog(log)
	receiver.SetDigests(materials.NewDigestCache(receiver, log, processMaterialProofTiming()))
	receiver.SetRepairs(&a.materials.Replicas)
	if runtime, ok := a.ha.(*memberRuntime); ok {
		receiver.Holders().SetClosure(runtime.materialHolderClosure)
	}
	if err := materials.RecoverOrphanedTransfers(ctx, receiver); err != nil {
		return err
	}
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			next.ServeHTTP(w, r)
		})
	})
	var requests *materials.RequestTracker
	if a.enrollment != nil && a.enrollment.materialRequests != nil {
		requests = a.enrollment.materialRequests
	} else {
		requests = materials.NewRequestTracker()
	}
	if a.joinedRaft != nil {
		materials := func() *enrollment.ClusterMemberMaterials { return a.memberMaterialsObservation(time.Now()) }
		var headroom func() *enrollment.ClusterStorageHeadroom
		if rt, ok := a.ha.(*memberRuntime); ok && rt.headroom != nil {
			headroom = rt.headroom.enrollmentAnswer
		}
		if err := registerMemberObservation(router, bundle, a.joinedRaft, requests, a.heldAgentConnections, a.cfg, log, a.generationWatch(), materials, a.memberBuildObservation, a.memberRouteObservation(), headroom); err != nil {
			return err
		}
	} else {
		var headroom func() *enrollment.ClusterStorageHeadroom
		if rt, ok := a.ha.(*memberRuntime); ok && rt.headroom != nil {
			headroom = rt.headroom.enrollmentAnswer
		}
		registerClusterDiagnostics(router, bundle, requests, a.cfg, log)
		registerClusterObservabilitySnapshot(router, bundle, requests, a.cfg, log, headroom)
		registerClosedMemberExtensions(router, bundle, requests, a.cfg, log)
	}
	materials.RegisterEnrollmentReceiver(router, bundle.materialBundle(), st.MaterialRepo(), receiver, requests)
	registerEnrollmentOriginWithChange(router, bundle, st, func(reqCtx context.Context, key string) {
		if isKeyLiveClusterMember(reqCtx, st, bundle.info.ClusterID, key) {
			a.invalidateCandidateMaterialEligibility(closeOriginRegistered)
		}
	})
	// A closed member still renews the others' certificates: a leader whose
	// business is closed must not let theirs run out.
	registerCertificateRenewal(router, bundle, st, log)
	// Management and join bootstrap routes belong to the control plane, not
	// to a business generation: they stay mounted across business open/close
	// transitions (ADR 0109 decision 19).
	router.Post(enrollment.SecretsPath, authorizeEnrollmentMaterial(bundle, st, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(enrollment.BootstrapSecrets{
			ClusterID: bundle.info.ClusterID, Protocol: bundle.info.Protocol,
			CACertificatePEM: string(bundle.ca), CAKeyPEM: string(bundle.caKey), MasterSecret: []byte(bundle.master),
		})
	}))
	catalogPackages, err := packages.New(filepath.Join(root, "catalog-packages"))
	if err != nil {
		return err
	}
	registerEnrollmentCatalog(router, bundle, st, catalogPackages)
	registerEnrollmentTransportPolicyWithGuard(router, bundle, st, func() bool {
		watch := a.generationWatch()
		return watch != nil && watch.Err() != nil
	})
	registerEnrollmentTransportAuthorization(router, bundle, st)
	registerEnrollmentMembership(router, bundle, st)
	memberSvc := clusterMembershipService(st, bundle)
	registerClusterMemberRoutes(router, bundle, st, memberSvc, receiver, a.managementClosure)
	if bundle.issuer != nil && bundle.master != "" {
		signer, err := auth.NewTokenSigner(bundle.master, 24*time.Hour)
		if err != nil {
			return err
		}
		var membership api.ClusterMembership
		if memberSvc != nil {
			membership = memberSvc
		}
		liveMembers := clusterLiveMemberReader(st)
		var checkInUse func(context.Context, string, time.Time) (bool, error)
		if memberSvc != nil {
			checkInUse = memberSvc.IsAdmissionInUse
		}
		proxies, _ := publicProxyTrust(a.cfg)
		management, err := api.ClusterEnrollmentRouter(ctx, api.ClusterEnrollmentDeps{
			Store:                   st,
			Signer:                  signer,
			Issuer:                  bundle.issuer,
			PublicURL:               bundle.info.PublicURL,
			StorageTier:             bundle.info.StorageTier,
			Membership:              membership,
			ReleaseExpiredAtAddress: clusterExpiredAddressReleaser(memberSvc),
			LiveMembers:             liveMembers,
			CheckAdmissionInUse:     checkInUse,
			Closure:                 a.managementClosure,
			ClusterClock:            a.memberClusterClock(),
			Proxies:                 proxies,
		})
		if err != nil {
			return err
		}
		router.Mount("/", management)
	}
	server, err := newEnrollmentServer(bundle.info.ListenAddress, accessLogHandler(log, router), bundle.tls, log)
	if err != nil {
		return err
	}
	if _, classified := a.joinedRaft.(joinedStoreClassifier); !classified {
		// Classified waiting owners installed the barrier before material
		// preparation. Ordinary closed-member construction installs it here.
		if err := a.installClosedBusinessWriteBarrier(); err != nil {
			return err
		}
	}
	server.materialRequests = requests
	server.materialReceiver = receiver
	return a.replaceClosedEnrollment(ctx, server)
}

func (a *App) managementClosure() *messages.Refusal {
	if a == nil {
		return nil
	}
	if runtime, ok := a.ha.(*memberRuntime); ok {
		return runtime.managementClosure()
	}
	return nil
}

// replaceClosedEnrollment swaps the closed enrollment router, TLS config, and
// material receiver onto the existing running listener without closing or
// reopening the TCP socket (ADR 0109 decision 19). When no listener is running
// yet, it replaces the unstarted server directly.
func (a *App) replaceClosedEnrollment(ctx context.Context, prepared *enrollmentServer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	old := a.enrollment
	if old != nil {
		old.mu.Lock()
		running := old.run != nil
		old.mu.Unlock()
		if running {
			oldReceiver, err := old.replaceClosedHandler(prepared)
			if err != nil {
				return err
			}
			a.installMaterialService(prepared.materialReceiver)
			if oldReceiver != nil && oldReceiver != prepared.materialReceiver {
				a.releaseMaterialDigests(&enrollmentServer{materialReceiver: oldReceiver})
			}
			return nil
		}
		if old.addr != prepared.addr {
			return errors.New("closed enrollment replacement changed listener address")
		}
		if old.materialReceiver != prepared.materialReceiver {
			a.releaseMaterialDigests(old)
		}
	}
	a.enrollment = prepared
	a.installMaterialService(prepared.materialReceiver)
	return nil
}

func (a *App) runClosedJoined(ctx context.Context) error {
	return a.runClosedJoinedWithMaterialInterval(ctx, time.Minute)
}

// startClosedMaterialEligibility starts a fresh proof owner for each Run.
// It never changes the closed business handler; a later assembly step may use
// the result only after its own independent gates have been satisfied.
func (a *App) startClosedMaterialEligibility(ctx context.Context) error {
	a.materialEligibilityMu.Lock()
	defer a.materialEligibilityMu.Unlock()
	if a.materialEligibilityClosed {
		return errors.New("server app already closed")
	}
	if a.materialEligibilityDone != nil {
		select {
		case <-a.materialEligibilityDone:
			a.materialEligibility = nil
			a.materialEligibilityCancel = nil
			a.materialEligibilityDone = nil
		default:
			return errors.New("closed material eligibility still draining")
		}
	}
	eligibility := a.materialEligibility
	if eligibility == nil {
		eligibility = newCandidateMaterialEligibility(a)
	}
	if eligibility == nil {
		return nil
	}
	if a.store != nil {
		eligibility.SetOnInvalidatedVerdict(a.closeBusinessAdmissionVerdict)
	}
	workerCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	a.materialEligibility = eligibility
	a.materialEligibilityCancel = cancel
	a.materialEligibilityDone = done
	if a.businessHTTP != nil {
		eligibility.SetUpgradeHold(a.businessHTTP.upgradeHold())
		a.businessHTTP.setMaterialEligibility(eligibility)
	}
	go func() {
		defer close(done)
		eligibility.Run(workerCtx)
	}()
	return nil
}

// stopClosedMaterialEligibility cancels the proof and waits only as long as
// its caller allows. A timeout leaves the worker recorded so a later Run
// cannot overlap it and Close cannot release the Store until a retry drains it.
func (a *App) stopClosedMaterialEligibility(ctx context.Context) error {
	a.closeBusinessAdmission(closeMemberStopping)
	a.materialEligibilityMu.Lock()
	eligibility := a.materialEligibility
	cancel := a.materialEligibilityCancel
	done := a.materialEligibilityDone
	if eligibility != nil {
		eligibility.Stop()
	}
	if cancel != nil {
		cancel()
	}
	a.materialEligibilityMu.Unlock()
	if done != nil {
		select {
		case <-done:
		default:
			select {
			case <-done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	a.materialEligibilityMu.Lock()
	if a.materialEligibilityDone == done {
		a.materialEligibility = nil
		a.materialEligibilityCancel = nil
		a.materialEligibilityDone = nil
	}
	a.materialEligibilityMu.Unlock()
	return nil
}

// invalidateCandidateMaterialEligibility closes the member on a verdict about
// its material or membership. Invalidation closes the current result
// immediately; the background worker will perform the next full proof. New
// material arriving, installed or published is not a verdict (GWKS-800).
func (a *App) invalidateCandidateMaterialEligibility(cause admissionCloseCause) {
	a.invalidateCandidateMaterialEligibilityOutcome(cause, true)
}

// invalidateCandidateMaterialEligibilityOutcome closes admission immediately
// and notifies the upgrade hold of a verdict only when isVerdict is true.
// Unclassified safe-default closes still close admission without clearing an
// active post-upgrade reopening hold (GWKS-763).
func (a *App) invalidateCandidateMaterialEligibilityOutcome(cause admissionCloseCause, isVerdict bool) {
	a.materialEligibilityMu.Lock()
	eligibility := a.materialEligibility
	a.materialEligibilityMu.Unlock()
	if eligibility != nil {
		// Latch ineligibility before BeginStop can wait on an activation phase.
		// Its callback closes Store admission and withdraws the old routes.
		eligibility.InvalidateWithVerdict(cause, isVerdict)
	}
	a.closeBusinessAdmissionVerdict(cause, isVerdict)
}

// installClosedBusinessWriteBarrier keeps ordinary target writes closed until
// the business owner explicitly opens them after candidate admission. The
// predicate is deliberately local: Store calls it inside a write transaction.
func (a *App) installClosedBusinessWriteBarrier() error {
	a.materialEligibilityMu.Lock()
	if a.materialEligibility != nil {
		a.materialEligibility.SetOnInvalidatedVerdict(a.closeBusinessAdmissionVerdict)
	}
	a.materialEligibilityMu.Unlock()
	// A write the database refused because this member is no longer admitted
	// closes the member now; its next renewal would only learn the same.
	a.store.OnWriterRefused(func() { a.invalidateCandidateMaterialEligibility(closeWriterRefused) })
	return a.store.InstallBusinessWriteBarrier(func(context.Context) error {
		a.materialEligibilityMu.Lock()
		eligibility := a.materialEligibility
		a.materialEligibilityMu.Unlock()
		if eligibility == nil || !eligibility.Eligible() {
			return store.ErrBusinessWritesClosed
		}
		return nil
	})
}

// Only the closed App uses transport refresh as a candidate-readiness signal.
// An ordinary serving App still retains its existing authorization semantics.
func (a *App) closedTransportAuthorizationRefresh(refresh func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		err := refresh(ctx)
		if err == nil {
			err = ctx.Err()
		}
		if err == nil {
			return nil
		}
		// Only a verdict closes the member: a refusal the database returned,
		// an error nothing classifies, and the parent's cancellation. A
		// refresh that was interrupted, found the writer taken, ran out of
		// its cycle or got a database failure response says nothing about
		// this member, whether or not the cycle's deadline was reached. It
		// keeps the proof and the next cycle repeats it. The proof's own
		// window still ends a member that cannot verify for that long.
		ctxErr := ctx.Err()
		undecided := store.GrantUndecided.Unanswered(err)
		closes := errors.Is(ctxErr, context.Canceled) || !undecided
		if closes {
			a.invalidateCandidateMaterialEligibilityOutcome(closeTransportRefused, !errors.Is(ctxErr, context.Canceled))
		}
		if a.log != nil {
			message := "closed transport refresh kept material eligibility after an undecided failure"
			if closes {
				message = "closed transport refresh invalidated material eligibility"
			}
			a.log.DebugContext(ctx, message, "err_class", closedMemberErrorClass(err), "ctx_class", closedMemberErrorClass(ctxErr), "undecided", undecided)
		}
		return err
	}
}
