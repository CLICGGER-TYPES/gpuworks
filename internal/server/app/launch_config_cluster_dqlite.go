//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	clusterBuildAskTimeout      = 2 * time.Second
	launchConfigWaitLogInterval = time.Minute

	launchConfigReasonMembershipUnconfirmed = "membership_unconfirmed"
	launchConfigReasonBuildUnknown          = "build_unknown"
	launchConfigReasonMembersNotReady       = "members_not_ready"
)

// wireClusterUpgradeLaunchConfigNormalization attaches launch configuration
// normalization to a cluster member's schema-upgrade session so upgrades with
// a schema window normalize rows on the database leader inside the upgrading
// phase, and Finish verifies no rows remain unnormalized before reopening
// serving (ADR 0151 decision 6).
func wireClusterUpgradeLaunchConfigNormalization(session joinedRaftSession) {
	upgrader, ok := session.(interface {
		SetClusterUpgradePostMigrate(apply, check func(context.Context, *store.Store) error)
	})
	if !ok {
		return
	}
	upgrader.SetClusterUpgradePostMigrate(
		func(ctx context.Context, st *store.Store) error {
			_, err := normalizeLaunchConfigsOnLeader(ctx, st, store.MaintenanceUpgrading)
			return err
		},
		func(_ context.Context, st *store.Store) error {
			return requireNormalizedLaunchConfigs(st)
		},
	)
}

// closedClusterBuildCheck is one leader observation of whether every member in
// the confirmed cluster membership (voters, stand-bys, and spares) answers over
// its enrollment listener with this member's exact build and has no open
// business generation (ADR 0151 decision 6).
type closedClusterBuildCheck struct {
	Ready        bool
	Reason       string
	Total        int
	Matching     int
	Mismatched   []string
	OpenBusiness []string
	Unanswered   []string
}

func (c closedClusterBuildCheck) waitKey() string {
	return fmt.Sprintf("%s|%d|%d|%s|%s|%s",
		c.Reason, c.Total, c.Matching,
		strings.Join(c.Mismatched, ","),
		strings.Join(c.OpenBusiness, ","),
		strings.Join(c.Unanswered, ","),
	)
}

func checkClosedClusterBuilds(
	ctx context.Context,
	members []store.ClusterTransportMember,
	selfID uint64,
	ownBuild string,
	selfBusinessOpen bool,
	askPeer func(context.Context, store.ClusterTransportMember) (enrollment.ClusterBuildResponse, error),
) closedClusterBuildCheck {
	if selfID == 0 || len(members) == 0 {
		return closedClusterBuildCheck{Reason: launchConfigReasonMembershipUnconfirmed}
	}
	ownBuild = strings.TrimSpace(ownBuild)
	if ownBuild == "" {
		return closedClusterBuildCheck{Reason: launchConfigReasonBuildUnknown, Total: len(members)}
	}
	selfInMembership := false
	selfLabel := ""
	peers := make([]store.ClusterTransportMember, 0, len(members))
	for _, member := range members {
		if member.ID == selfID {
			selfInMembership = true
			selfLabel = fmt.Sprintf("%d %s", member.ID, member.Address)
			continue
		}
		peers = append(peers, member)
	}
	if !selfInMembership {
		return closedClusterBuildCheck{Reason: launchConfigReasonMembershipUnconfirmed, Total: len(members)}
	}
	if selfBusinessOpen {
		return closedClusterBuildCheck{
			Reason:       launchConfigReasonMembersNotReady,
			Total:        len(members),
			OpenBusiness: []string{selfLabel},
		}
	}
	if len(peers) == 0 {
		return closedClusterBuildCheck{Ready: true, Total: 1, Matching: 1}
	}
	if askPeer == nil {
		unanswered := make([]string, 0, len(peers))
		for _, peer := range peers {
			unanswered = append(unanswered, fmt.Sprintf("%d %s", peer.ID, peer.Address))
		}
		slices.Sort(unanswered)
		return closedClusterBuildCheck{
			Reason:     launchConfigReasonMembersNotReady,
			Total:      len(members),
			Matching:   1,
			Unanswered: unanswered,
		}
	}

	type peerOutcome struct {
		label      string
		matched    bool
		mismatched bool
		open       bool
	}
	outcomes := make([]peerOutcome, len(peers))
	var wg sync.WaitGroup
	for i, peer := range peers {
		label := fmt.Sprintf("%d %s", peer.ID, peer.Address)
		wg.Go(func() {
			answer, err := askPeer(ctx, peer)
			build := strings.TrimSpace(answer.Build)
			switch {
			case err != nil || build == "":
				outcomes[i] = peerOutcome{label: label}
			case build != ownBuild:
				outcomes[i] = peerOutcome{label: label, mismatched: true}
			case answer.BusinessOpen:
				outcomes[i] = peerOutcome{label: label, open: true}
			default:
				outcomes[i] = peerOutcome{label: label, matched: true}
			}
		})
	}
	wg.Wait()

	matching := 1
	var mismatched, openBusiness, unanswered []string
	for _, outcome := range outcomes {
		switch {
		case outcome.matched:
			matching++
		case outcome.mismatched:
			mismatched = append(mismatched, outcome.label)
		case outcome.open:
			openBusiness = append(openBusiness, outcome.label)
		default:
			unanswered = append(unanswered, outcome.label)
		}
	}
	slices.Sort(mismatched)
	slices.Sort(openBusiness)
	slices.Sort(unanswered)
	if len(mismatched) == 0 && len(openBusiness) == 0 && len(unanswered) == 0 {
		return closedClusterBuildCheck{Ready: true, Total: len(members), Matching: matching}
	}
	return closedClusterBuildCheck{
		Reason:       launchConfigReasonMembersNotReady,
		Total:        len(members),
		Matching:     matching,
		Mismatched:   mismatched,
		OpenBusiness: openBusiness,
		Unanswered:   unanswered,
	}
}

// launchConfigClusterWait throttles repeated log lines while a closed member
// waits for leadership or uniform closed builds before normalizing stored
// deployment launch configurations.
type launchConfigClusterWait struct {
	lastKey string
	lastLog time.Time
	now     func() time.Time
}

func (w *launchConfigClusterWait) shouldLog(key string) bool {
	if w == nil {
		return true
	}
	nowFn := w.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	if key != w.lastKey || w.lastLog.IsZero() || now.Sub(w.lastLog) >= launchConfigWaitLogInterval {
		w.lastKey = key
		w.lastLog = now
		return true
	}
	return false
}

func (w *launchConfigClusterWait) reset() {
	if w == nil {
		return
	}
	w.lastKey = ""
	w.lastLog = time.Time{}
}

// tryLeaderPreBusinessLaunchConfigNormalization performs the pre-business
// leader rewrite for deployment launch configurations outside a schema window
// (ADR 0151 decision 6). It returns true once rows have been normalized (or
// were already normalized) so the caller can immediately retry business
// generation assembly.
func (a *App) tryLeaderPreBusinessLaunchConfigNormalization(ctx context.Context, wait *launchConfigClusterWait) bool {
	if a == nil || a.store == nil || a.currentClosedBusiness() != nil || ctx.Err() != nil {
		return false
	}
	eligibility := a.currentClosedMaterialEligibility()
	if eligibility == nil || !eligibility.Eligible() {
		return false
	}
	log := a.log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	phaseCtx, phaseCancel := context.WithTimeout(ctx, clusterBuildAskTimeout)
	phase, err := a.store.ReadMaintenancePhase(phaseCtx)
	phaseCancel()
	if err != nil {
		if ctx.Err() == nil && wait.shouldLog("phase_err") {
			log.Warn("reading maintenance phase before launch configuration normalization failed; retrying", "err", err)
		}
		return false
	}
	if phase.Phase != store.MaintenanceServing {
		if wait.shouldLog("phase:" + phase.Phase) {
			log.Info("launch configuration normalization deferred while maintenance phase is not serving", "phase", phase.Phase)
		}
		return false
	}
	route, ok := a.store.ClusterSessionRoute()
	if !ok || route.ID == 0 {
		return false
	}
	leaderCtx, leaderCancel := context.WithTimeout(ctx, clusterBuildAskTimeout)
	leader, err := a.store.ObservedActionLeader(leaderCtx)
	leaderCancel()
	if err != nil {
		if ctx.Err() == nil && wait.shouldLog("leader_err") {
			log.Warn("observing database leader before launch configuration normalization failed; retrying", "err", err)
		}
		return false
	}
	if leader != route.ID {
		if wait.shouldLog(fmt.Sprintf("follower:%d", leader)) {
			log.Info("deployment launch configuration normalization awaits the database leader", "leader", leader, "member", route.ID)
		}
		return false
	}
	askPeer, ok := a.resolveClosedPeerBuildAsker(ctx)
	if !ok {
		if ctx.Err() == nil && wait.shouldLog("no_bundle") {
			log.Warn("local enrollment material unavailable before launch configuration normalization; retrying")
		}
		return false
	}
	members, confirmed := a.store.ConfirmedClusterMembership(memberRouteMembershipAge())
	if !confirmed {
		members = nil
	}
	own := a.clusterBuildString()
	check := checkClosedClusterBuilds(ctx, members, route.ID, own, a.currentClosedBusiness() != nil, askPeer)
	if ctx.Err() != nil {
		return false
	}
	if !check.Ready {
		if wait.shouldLog("builds:" + check.waitKey()) {
			log.Warn("deployment launch configuration normalization is waiting for all cluster members to run this build with business closed",
				"build", own,
				"reason", check.Reason,
				"total_members", check.Total,
				"matching_members", check.Matching,
				"mismatched_members", check.Mismatched,
				"open_business_members", check.OpenBusiness,
				"unanswered_members", check.Unanswered)
		}
		return false
	}
	if a.currentClosedBusiness() != nil || !eligibility.Eligible() || ctx.Err() != nil {
		return false
	}
	updated, err := normalizeLaunchConfigsOnLeader(ctx, a.store, store.MaintenanceServing)
	if err != nil {
		if ctx.Err() == nil && wait.shouldLog("write_err:"+err.Error()) {
			log.Warn("leader launch configuration normalization failed; retrying", "build", own, "err", err)
		}
		return false
	}
	wait.reset()
	if updated > 0 {
		log.Info("normalized deployment launch configurations on cluster leader before business generation assembly",
			"deployments", updated,
			"members", check.Total,
			"build", own)
	}
	return true
}

func (a *App) resolveClosedPeerBuildAsker(ctx context.Context) (func(context.Context, store.ClusterTransportMember) (enrollment.ClusterBuildResponse, error), bool) {
	if runtime, ok := a.ha.(*memberRuntime); ok && runtime.askBuild != nil {
		return runtime.askBuild, true
	}
	bundle, _, _ := a.candidateEnrollment(ctx)
	if bundle == nil {
		return nil, false
	}
	return func(ctx context.Context, peer store.ClusterTransportMember) (enrollment.ClusterBuildResponse, error) {
		if strings.TrimSpace(peer.EnrollmentOrigin) == "" || strings.TrimSpace(peer.KeyFingerprint) == "" {
			return enrollment.ClusterBuildResponse{}, errors.New("member has no registered enrollment endpoint")
		}
		askCtx, cancel := context.WithTimeout(ctx, clusterBuildAskTimeout)
		defer cancel()
		client, err := materials.MemberMaterialClient(bundle.materialBundle(), peer.EnrollmentOrigin, peer.KeyFingerprint)
		if err != nil {
			return enrollment.ClusterBuildResponse{}, err
		}
		defer client.CloseIdleConnections()
		return enrollment.AskClusterBuild(askCtx, client, peer.EnrollmentOrigin)
	}, true
}
