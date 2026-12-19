//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/server/accessaddress"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/clustergeneration"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/materialdigest"
	"gpuworks.ai/gpuworks/internal/server/requestdrain"
	"gpuworks.ai/gpuworks/internal/server/restorehold"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// memberRuntime is the haRuntime of a server on a replicated store, in one
// of three roles:
//
//   - a closed member (its App has joinedClosed set): a joining or
//     established member. The App has no business; Run serves the closed
//     listener, proves the member's materials against the cluster and opens
//     business generations while the proof holds.
//   - a generation (borrowed): the business App of one such generation. It
//     borrows the closed member's store, listeners and enrollment endpoint.
//   - a single member, whose business is open on its own store.
type memberRuntime struct {
	// admitted is the request set of the closed member's generation: the
	// generation runtime is assembled inside the closed App, so the member
	// route needs the owner's accessor (generation_requests.go).
	admitted func() *requestdrain.Set
	// member is what New established before any store; a closed member
	// assembles every generation from it.
	member closedMember
	// bundle is the local enrollment material; nil on a single member that
	// was never initialized as a cluster.
	bundle *enrollmentBundle
	// owner is the closed member's enrollment endpoint a generation prepares
	// its routes for; holdScheduling keeps a restored member from scheduling
	// until the old member is confirmed isolated.
	owner          *enrollmentServer
	borrowed       bool
	holdScheduling bool
	// business is the App whose requests this runtime admits.
	business *App
	// refusals is the member's record of the business requests it refused.
	// One record serves the closed member and every generation after it.
	refusals *businessRefusals
	// forward hands business requests to the member that leads, and serves
	// what the other members hand over (member_forward.go).
	forward *memberForward
	// certificates holds the member's certificate renewer once it runs. A
	// generation shares its closed member's.
	certificates *atomic.Pointer[memberCertificateRenewer]
	// route is the member route of the generation serving now, shared by
	// the closed member and its generations (cluster_upgrade_rolling.go).
	route *memberRoute
	// clock is the member's clock verdict (member_clock_skew.go): the
	// forwarder of every generation borrows it, so a rebuilt business stack
	// keeps the verdict (GWKS-958). nil leaves each forwarder its own.
	clock *memberClockVerdict
	// reach is the member's verdict on its route to the leader
	// (member_forward_reach.go), borrowed the same way (GWKS-959). nil
	// leaves each forwarder its own.
	reach *memberReachVerdict
	// headroom tracks this member's data directory headroom across generations
	// (ADR 0109 decision 7).
	headroom *memberStorageHeadroom
	// material is the closed member's pointers to its material service's
	// state: set on the closed member's runtime when its App is built
	// (newWaitingClosedMemberApp) and copied to each generation, like the
	// clock and route verdicts. Zero on a single member, whose App uses its
	// own.
	material memberMaterialPointers
	// clusterGeneration is the member process's cluster generation and whether a
	// restore superseded its data (cluster_generation_dqlite.go), shared by
	// every generation of its business. nil on a member without enrollment.
	clusterGeneration *clustergeneration.Watch
	// upgradeHold is what the member knows of a cluster upgrade it is part
	// of, shared by its gate, its forwarder and its proof worker
	// (cluster_upgrade_hold.go). nil on a member that never closes for one.
	upgradeHold *clusterUpgradeHold
	// grace is the closed member's proof-expiry grace window, borrowed by
	// each generation: its controller stops and its member route refuses
	// while the window is open (closed_business_grace.go). nil has none.
	grace *proofGrace
	// gate is the closed member's business gate, borrowed by each
	// generation: its readiness rule on the member's proof is what the
	// member's answers say about readiness (memberHealthAnswers). nil has
	// none.
	gate *businessHandlerGate
	// eligibility returns the closed member's current material eligibility
	// owner, used by managementClosure and materialHolderClosure (ADR 0109
	// decision 19).
	eligibility func() *materialEligibility
	// stopping: the member's process stops (markServerStopping), so the
	// hub of every business generation, a late one included, keeps its
	// nodes' state as their sessions end.
	stopping atomic.Bool
	// entryProof answers GET /api/v1/entry-proof for this member across its
	// closed gate and every business generation (ADR 0153 decision 4).
	entryProof *accessaddress.ProofResponder
	// build and askBuild are test overrides for the member build reported over
	// /_cluster/build and the peer query used before pre-business launch
	// configuration normalization (ADR 0151 decision 6).
	build    atomic.Pointer[string]
	askBuild func(context.Context, store.ClusterTransportMember) (enrollment.ClusterBuildResponse, error)
}

func (r *memberRuntime) ownBuild() string {
	if r != nil {
		if p := r.build.Load(); p != nil {
			return *p
		}
	}
	return ""
}

func (r *memberRuntime) setBuild(b string) {
	if r == nil {
		return
	}
	if b == "" {
		r.build.Store(nil)
		return
	}
	r.build.Store(&b)
}

// startCertificateRenewal runs the member's certificate renewer on st until
// ctx ends (docs/adr/0119). wait runs it.
func (r *memberRuntime) startCertificateRenewal(ctx context.Context, a *App, wait *sync.WaitGroup) {
	renewer := newMemberCertificateRenewer(r.bundle, a.store, a.cfg, a.log)
	if renewer == nil || r.certificates == nil {
		return
	}
	r.certificates.Store(renewer)
	wait.Go(func() { renewer.run(ctx) })
}

// certificateExpiresAt is when the first certificate this member presents
// runs out; zero on a member without one.
func (r *memberRuntime) certificateExpiresAt() time.Time {
	if r.certificates != nil {
		if renewer := r.certificates.Load(); renewer != nil {
			return renewer.expiresAt()
		}
	}
	if leaf := r.bundle.leaf(); leaf != nil {
		return leaf.NotAfter
	}
	return time.Time{}
}

// newJoiningMemberRuntime is the runtime of a member with a join marker.
func newJoiningMemberRuntime(member closedMember) (*memberRuntime, error) {
	return newClosedMemberRuntime(member)
}

// newEstablishedMemberRuntime is the runtime of a member of an established
// multi-member cluster.
func newEstablishedMemberRuntime(member closedMember) (*memberRuntime, error) {
	return newClosedMemberRuntime(member)
}

func newClosedMemberRuntime(member closedMember) (*memberRuntime, error) {
	bundle, err := readEnrollmentBundle(member.cfg.DataDir, false)
	if err != nil {
		return nil, err
	}
	return &memberRuntime{member: member, bundle: bundle, refusals: newBusinessRefusals(), upgradeHold: newClusterUpgradeHold(member.log), certificates: new(atomic.Pointer[memberCertificateRenewer]), route: &memberRoute{}, clock: new(memberClockVerdict), reach: new(memberReachVerdict), headroom: newMemberStorageHeadroom(member.cfg.DataDir, member.cfg.DBPath), clusterGeneration: newMemberGenerationWatch(bundle, member.log)}, nil
}

// newSingleMemberRuntime is the runtime of a single member whose business is
// open on st.
func newSingleMemberRuntime(cfg Config, bundle *enrollmentBundle) (*memberRuntime, error) {
	hold, err := restorehold.SchedulingIsolationRequired(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	return &memberRuntime{bundle: bundle, holdScheduling: hold, refusals: newBusinessRefusals(), certificates: new(atomic.Pointer[memberCertificateRenewer]), route: &memberRoute{}, clock: new(memberClockVerdict), reach: new(memberReachVerdict), headroom: newMemberStorageHeadroom(cfg.DataDir, cfg.DBPath), clusterGeneration: newMemberGenerationWatch(bundle, nil)}, nil
}

func (r *memberRuntime) generation() bool { return r.borrowed }

func (r *memberRuntime) clusterMember() bool { return r.borrowed || r.bundle != nil }

func (r *memberRuntime) assemble(a *App, signer *auth.TokenSigner, catalog *packages.Store) error {
	r.business = a
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := verifyEnrollmentState(ctx, a.store, r.bundle)
	cancel()
	if err != nil {
		return err
	}
	if r.borrowed {
		// The generation serves stored deployments as they are: another
		// member may be launching from them while this one opens.
		if err := requireNormalizedLaunchConfigs(a.store); err != nil {
			return err
		}
	}
	if r.borrowed {
		// Management and join routes stay permanently mounted on the closed
		// member's enrollment listener and are never torn down with business
		// generations (ADR 0109 decision 19). The generation only borrows the
		// closed member's material service pointers.
		if r.owner != nil && r.owner.materialReceiver != nil {
			r.takeMaterialReceiver(a, r.owner.materialReceiver)
		}
	} else {
		enrollment, err := prepareEnrollmentServerWithClosure(r.bundle, a.store, signer, a.log, catalog, r.owner, a.singleMemberObservation(r), r.managementClosure, r.clusterClock)
		if err != nil {
			return err
		}
		a.enrollment = enrollment
		// Writers hold their copies from the start, before the replication
		// loop runs its first cleanup (ADR 0148 decision 1).
		if enrollment != nil && enrollment.materialReceiver != nil {
			r.takeMaterialReceiver(a, enrollment.materialReceiver)
		}
		if r.bundle != nil {
			// Enforce ADR 0148 decision 3 trust-root closure and auto-reopen
			// in the single-member cluster runtime (GWKS-1160).
			if err := a.installSingleMemberTrustClosure(); err != nil {
				return err
			}
		}
	}
	if r.holdScheduling {
		state := BeginDisasterRecovery()
		a.disaster = &state
	}
	return nil
}

// memberMaterialPointers are a closed member's pointers to the state of its
// material service: the holder-route state (ADR 0148 decision 1) and the
// digest cache (ADR 0109 decision 10, amendment of 2026-12-12). A business
// generation borrows them and never writes them (ADR 0066): its majority
// writes hold their copies, and its healthz reads the cache, of the service
// the closed member runs now, which may be replaced while the generation
// serves.
type memberMaterialPointers struct {
	holders       *atomic.Pointer[materialHolders]
	digests       *atomic.Pointer[materialdigest.Cache]
	completion    *materialCompletion
	stability     *materialScanStability
	replicas      *materialReplicaHealth
	proofRenewals *proofRenewalHealth
}

// materialPointers are a's own pointers, to lend to its generations.
func (a *App) materialPointers() memberMaterialPointers {
	return memberMaterialPointers{
		holders:       &a.materialHolders,
		digests:       &a.materialDigests,
		completion:    &a.materialCompletion,
		stability:     &a.materialStability,
		replicas:      &a.materialReplicas,
		proofRenewals: &a.proofRenewals,
	}
}

// currentMaterialCompletion is the completion state this App shares with the
// closed member that lent its material service (memberMaterialPointers).
func (a *App) currentMaterialCompletion() *materialCompletion {
	if a.lentMaterial.completion != nil {
		return a.lentMaterial.completion
	}
	return &a.materialCompletion
}

// currentMaterialStability is the trust-root scan stability tracker this App
// shares with the closed member that lent its material service.
func (a *App) currentMaterialStability() *materialScanStability {
	if a.lentMaterial.stability != nil {
		return a.lentMaterial.stability
	}
	return &a.materialStability
}

// takeMaterialReceiver gives a the holder routes and the digest cache of
// receiver. A generation serves the closed member's receiver, whose material
// service owns both and installed them already: the generation reads the
// closed member's pointers, lent to it, and never keeps or adopts its own, so
// a replacement of the closed member's enrollment while the generation runs
// leaves its holds and its healthz on the new service, not the stopped one.
// A generation lent nothing has neither: no cache and no holds, rather than
// a copy that would outlive the closed member's service.
func (r *memberRuntime) takeMaterialReceiver(a *App, receiver *materialReceiver) {
	if r.borrowed {
		a.lentMaterial = r.material
	} else {
		a.installMaterialService(receiver)
	}
	receiver.holders.setClosure(r.materialHolderClosure)
}

func (r *memberRuntime) runClosed(ctx context.Context, a *App) (bool, error) {
	if err := a.prepareEntry(); err != nil {
		return true, err
	}
	if !a.joinedClosed {
		return false, nil
	}
	return true, a.runClosedJoined(ctx)
}

func (r *memberRuntime) handler(next http.Handler) http.Handler {
	next = r.refusals.serving(next)
	if a := r.business; a != nil && a.log != nil && r.refusals != nil {
		r.refusals.log.Store(a.log)
	}
	if a := r.business; a != nil && a.store != nil && a.hub != nil {
		r.forward = newMemberForward(a.log, r.refusals, a.store.ObservedActionLeader, a.hub.SessionCount, a.hub.DropSessions)
		r.forward.trust = a.proxyTrust
		r.lendMemberState(r.forward)
		// The reader runs with the member route (ServeMemberSessions). A
		// server with no noted route identity or no enrollment bundle never
		// starts that route, so it has no reader; its readyz answers as a
		// server that is no member does, rather than 503 with no code forever
		// (ADR 0109 decision 14).
		routed := r.routesMemberSessions(a.store)
		if routed {
			r.forward.readiness = newMemberReadiness(a.store, a.log)
		}
		// Routes follow the membership the material proof keeps
		// confirming, not the members of the moment the database opened.
		st := a.store
		r.forward.members = func() ([]store.ClusterTransportMember, bool) {
			return st.ConfirmedClusterMembership(memberRouteMembershipAge())
		}
		// Admission comes first on either end: a member whose business is
		// not ready neither serves nor forwards. Storage-full refusal runs
		// only after memberServiceHandler admits the request (ADR 0109
		// decision 3 & 7).
		r.forward.local = memberServiceHandler(r.forward.withStorageFull(next), a, r.refusals)
		// A generation's requests count in its closed member's request set;
		// a single member has none (nil).
		r.forward.admitted = r.admitted
		r.forward.agents = newMemberAgentRelay(r.forward, a.hub)
		a.hub.SetClusterClock(r.clusterClock)
		// The grace reads the leader observation, which runs with the
		// member route as the reader does. A server that never starts the
		// route writes an ended session's node offline at the end, as a
		// server that is no member does (ADR 0110 decision 12.1, GWKS-981).
		if routed {
			a.hub.SetReconnectGrace(memberReconnectGrace(r.forward, a.store.DatabaseLocalLeadership))
		}
		r.forward.answers, r.forward.files, r.forward.bundles = a.memberAnswerer, a.memberFileReceiver, a.ownBundle
		r.attachObsSync(a)
		r.attachEventStreamLeadership(a)
		r.forward.entryProof = r.ensureEntryProofResponder(r.gate, a.proxyTrust)
		r.forward.agentListeners = r.memberAgentListeners(a.cfg)
		if r.gate != nil && r.gate.entryProof == nil && r.forward.entryProof != nil {
			r.gate.entryProof = r.forward.entryProof
		}
		forward := r.forward
		forward.businessClosed = func() bool {
			if r.gate != nil && (r.gate.clusterUpgrade.Load() || !r.gate.openUnrecorded()) {
				return true
			}
			if forward.businessRefusal() != "" {
				return true
			}
			return a.heldInProofGrace() || !a.memberService(context.Background(), false).BusinessReady
		}
		if r.route != nil {
			r.route.current.Store(r.forward)
		}
		// The forwarder serving now is the route half of rule 3's clear.
		r.upgradeHold.setRouteReady(r.forward.routeReadyForReopening)
		return memberServiceHandler(r.forward.wrap(next), a, r.refusals)
	}
	return memberServiceHandler(next, r.business, r.refusals)
}

// routesMemberSessions reports whether this runtime serves the member route
// (routeClusterMemberSessions, memberSessions): it needs a noted route
// identity and the enrollment bundle. The route's server is what runs the
// leader observation (ServeMemberSessions), so what reads that observation
// is set up only when this holds.
func (r *memberRuntime) routesMemberSessions(st *store.Store) bool {
	_, noted := st.ClusterSessionRoute()
	return noted && r.bundle != nil
}

// lendMemberState hands a forwarder what the member process owns rather than
// one business generation: the upgrade hold and the clock and route
// verdicts. Every generation's forwarder gets the same, so a business stack
// rebuilt in the process keeps them (GWKS-958, GWKS-959). A runtime without
// a holder leaves the forwarder its own.
func (r *memberRuntime) lendMemberState(f *memberForward) {
	f.hold = r.upgradeHold
	if r.clock != nil {
		f.clock = r.clock
	}
	if r.reach != nil {
		r.reach.forNewRelay()
		f.reach = r.reach
	}
	f.headroom = r.headroom
}

// start runs what a single member keeps beside business. A generation is
// never run: its closed member owns these loops.
func (r *memberRuntime) start(ctx context.Context, a *App, failed chan<- error) (func(), error) {
	stopSessions, err := a.routeClusterMemberSessions(ctx, a.memberSessions())
	if err != nil {
		return nil, err
	}
	closeSessions := func() {
		if stopSessions == nil {
			return
		}
		if err := stopSessions(); err != nil {
			a.log.Warn("member session route did not close cleanly", "err", err)
		}
	}
	var adminSock *adminSessionServer
	if a.enrollment != nil {
		if err := a.enrollment.Start(ctx); err != nil {
			closeSessions()
			return nil, err
		}
		memberLabel := a.cfg.DataDir
		if route, ok := a.store.ClusterSessionRoute(); ok && route.ID != 0 {
			memberLabel = fmt.Sprintf("%d", route.ID)
		}
		var sockErr error
		adminSock, sockErr = startAdminSessionServer(a.cfg.DataDir, a.store, memberLabel, r.managementClosure, a.log)
		if sockErr != nil {
			a.stopEnrollment()
			closeSessions()
			return nil, sockErr
		}
	}
	var control sync.WaitGroup
	if bf := a.buildMemberIDBackfiller(); bf != nil {
		// Synchronous first round before control loops and material replication
		// start so initial grants see our MemberID (ADR 0137 decision 19).
		bf.RunFirstRound(ctx)
		control.Go(func() { bf.Run(ctx) })
	}
	if a.store.TransportAuthorizationEnabled() {
		a.store.SetTransportAdmissionsObserver(newPeerOriginsPersister(a.cfg.DataDir, a.log))
		refresh := a.store.RefreshTransportAuthorization
		if a.singleMemberTrust != nil {
			refresh = a.closedTransportAuthorizationRefresh(refresh)
		}
		control.Go(func() {
			runTransportAuthorization(ctx, refresh, a.log, time.Second, 5*time.Second)
		})
	}
	if a.enrollment != nil {
		r.startCertificateRenewal(ctx, a, &control)
	}
	if a.enrollment != nil {
		// The enrollment owner tracks every material iteration and bounds its
		// shutdown. Waiting here could block forever in a filesystem sync.
		go a.runMaterialReplication(ctx, time.Minute)
		go func() {
			err := a.enrollment.Wait()
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				err = errors.New("enrollment HTTPS server stopped unexpectedly")
			}
			select {
			case failed <- err:
			default:
			}
		}()
	}
	stopHeadroom := r.startStorageHeadroom(ctx, a)
	return func() {
		stopHeadroom()
		control.Wait()
		_ = adminSock.Close()
		closeSessions()
		a.stopEnrollment()
	}, nil
}

func (r *memberRuntime) runLeaderTerm(ctx context.Context, a *App, run func(context.Context)) {
	a.runLeaderController(ctx, r.grace, run)
}

// beforeClose keeps a member's store and runtime lease until every in-flight
// material proof and request has left it.
func (r *memberRuntime) beforeClose(a *App) error {
	if r.borrowed {
		return nil
	}
	return a.withdrawMember(enrollmentShutdownTimeout)
}

func (r *memberRuntime) afterClose(a *App) error {
	if a.joinedRaft == nil {
		return nil
	}
	if err := a.joinedRaft.Close(); err != nil {
		return memberStopError(a.log, "stop_database_helper", "", "stop database helper", err)
	}
	return nil
}

// withdrawMember stops the member's business generation, material requests
// and material proof, each within timeout. A failure leaves all three with
// the App for a later Close.
func (a *App) withdrawMember(timeout time.Duration) error {
	businessCtx, businessCancel := context.WithTimeout(context.Background(), timeout)
	err := a.stopClosedBusiness(businessCtx)
	businessCancel()
	if err != nil {
		return memberStopError(a.log, "withdraw_business_generation", a.closedBusinessDrainStep(), "withdraw joined business generation", err)
	}
	if a.enrollment != nil && a.enrollment.materialRequests != nil {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if err := a.enrollment.materialRequests.withdraw(ctx); err != nil {
			// A forced listener close does not wait for a handler that ignores
			// cancellation. Keep Store and its runtime lease for a later retry.
			return memberStopError(a.log, "withdraw_material_requests", "", "withdraw material requests", err)
		}
	}
	a.materialEligibilityMu.Lock()
	a.materialEligibilityClosed = true
	a.materialEligibilityMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// A proof stuck in external I/O may outlive cancellation. Its Store and
	// runtime lease stay owned by this App until a later Close drains it.
	if err := a.stopClosedMaterialEligibility(ctx); err != nil {
		return memberStopError(a.log, "withdraw_material_eligibility", "", "withdraw material eligibility", err)
	}
	return nil
}

// assembleBusinessGeneration builds one business generation on the closed
// member's store, from the enrollment material its current proof read.
func (a *App) assembleBusinessGeneration(bundle *enrollmentBundle, holdScheduling bool) (*App, error) {
	closed, ok := a.ha.(*memberRuntime)
	if !ok || !a.joinedClosed {
		return nil, errors.New("business generation requires a closed member")
	}
	member := closed.member
	if err := checkStoredPluginState(a.store); err != nil {
		return nil, err
	}
	if err := requireNormalizedLaunchConfigs(a.store); err != nil {
		return nil, err
	}
	// The cluster's key, never a new one: a member that lost master.key must
	// fail here rather than seal credentials no other member can open.
	master, err := enrollmentAppSecret(member.cfg, bundle, member.policy)
	if err != nil {
		return nil, err
	}
	generation := closed.generationRuntime(bundle, a.enrollment, holdScheduling, &a.proofGrace, a.businessHTTP, a.admittedRequests)
	staged, err := assembleBusiness(member.cfg, a.log, a.bus, a.store, master, generation)
	if err != nil {
		// A failed assembly has closed what it opened; the member's store
		// must not keep the credential key of a generation that never ran.
		a.store.SetSecretbox(nil)
		a.store.ReleaseNodeAdmission()
		return nil, err
	}
	return staged, nil
}

// generationRuntime is a business generation's runtime on this closed
// member: it borrows the closed member's enrollment and shares what lives
// for the member process, not for one generation (refusal counts, the
// certificate renewer, the member route, the upgrade hold, the clock and
// route verdicts, the material service pointers). admitted is the
// owner's accessor for the request set of the generation it serves.
func (closed *memberRuntime) generationRuntime(bundle *enrollmentBundle, owner *enrollmentServer, holdScheduling bool, grace *proofGrace, gate *businessHandlerGate, admitted func() *requestdrain.Set) *memberRuntime {
	return &memberRuntime{bundle: bundle, owner: owner, borrowed: true, holdScheduling: holdScheduling,
		refusals: closed.refusals, upgradeHold: closed.upgradeHold, certificates: closed.certificates, route: closed.route, clock: closed.clock, reach: closed.reach, headroom: closed.headroom, clusterGeneration: closed.clusterGeneration, grace: grace, gate: gate, eligibility: closed.eligibility, admitted: admitted, material: closed.material, entryProof: closed.entryProof}
}

// discardBusinessGeneration releases a generation that was assembled but
// never activated, and takes its credential key back off the member's store.
func (a *App) discardBusinessGeneration(staged *App) error {
	err := staged.Close()
	a.store.SetSecretbox(nil)
	a.store.ReleaseNodeAdmission()
	return err
}
