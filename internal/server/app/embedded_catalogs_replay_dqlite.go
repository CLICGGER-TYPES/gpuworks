//go:build linux && dqlite

package app

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// clusterBuildChecker returns the build-uniformity check for a cluster member,
// or nil when this server is not a cluster member (and has no test override).
func (a *App) clusterBuildChecker() func(context.Context) clusterBuildCheck {
	if a.catalogReplay.checkBuilds != nil {
		return a.catalogReplay.checkBuilds
	}
	runtime, ok := a.ha.(*memberRuntime)
	if !ok || !runtime.clusterMember() {
		return nil
	}
	return func(ctx context.Context) clusterBuildCheck {
		return runtime.checkClusterBuilds(ctx, a.termStore)
	}
}

func (r *memberRuntime) currentForward() *memberForward {
	if r == nil {
		return nil
	}
	if r.forward != nil {
		return r.forward
	}
	if r.route != nil {
		return r.route.current.Load()
	}
	return nil
}

// checkClusterBuilds asks every member in the confirmed membership (including
// spares) for its build over the member route (ADR 0151 decision 2).
func (r *memberRuntime) checkClusterBuilds(ctx context.Context, st *store.Store) clusterBuildCheck {
	if st == nil {
		return clusterBuildCheck{Reason: catalogReplayReasonMembershipUnconfirmed}
	}
	members, ok := st.ConfirmedClusterMembership(memberRouteMembershipAge())
	if !ok || len(members) == 0 {
		return clusterBuildCheck{Reason: catalogReplayReasonMembershipUnconfirmed}
	}
	forward := r.currentForward()
	if forward == nil {
		return clusterBuildCheck{Reason: catalogReplayReasonRouteNotReady, Total: len(members)}
	}
	return forward.checkMemberBuilds(ctx, members)
}

// checkMemberBuilds queries every peer in members over the member route and
// reports Uniform only when every confirmed member (voters, stand-bys, and
// spares) answers with the exact same build string as this member.
func (f *memberForward) checkMemberBuilds(ctx context.Context, members []store.ClusterTransportMember) clusterBuildCheck {
	f.mu.Lock()
	self := f.id
	configured := f.peerTLS != nil
	hasMembershipSync := f.members != nil
	f.mu.Unlock()
	if self == 0 {
		return clusterBuildCheck{Reason: catalogReplayReasonRouteNotReady, Total: len(members)}
	}
	selfInMembership := false
	selfLabel := ""
	peers := make([]store.ClusterTransportMember, 0, len(members))
	for _, member := range members {
		if member.ID == self {
			selfInMembership = true
			selfLabel = fmt.Sprintf("%d %s", member.ID, member.Address)
			continue
		}
		peers = append(peers, member)
	}
	if !selfInMembership {
		return clusterBuildCheck{Reason: catalogReplayReasonMembershipUnconfirmed, Total: len(members)}
	}
	if f.businessClosed != nil && f.businessClosed() {
		return clusterBuildCheck{
			Reason:     catalogReplayReasonMembersNotUniform,
			Total:      len(members),
			Matching:   0,
			Unanswered: []string{selfLabel},
		}
	}
	own := strings.TrimSpace(f.ownBuild())
	if own == "" {
		return clusterBuildCheck{Reason: catalogReplayReasonRouteNotReady, Total: len(members)}
	}
	if len(peers) == 0 {
		return clusterBuildCheck{Uniform: true, Total: 1, Matching: 1}
	}
	if !configured {
		return clusterBuildCheck{Reason: catalogReplayReasonRouteNotReady, Total: len(members), Matching: 1}
	}
	if hasMembershipSync {
		f.routeMembers(members)
	}
	type peerResult struct {
		label      string
		matched    bool
		mismatched bool
	}
	results := make([]peerResult, len(peers))
	var wg sync.WaitGroup
	for i, peer := range peers {
		label := fmt.Sprintf("%d %s", peer.ID, peer.Address)
		wg.Go(func() {
			build, ok := f.askBuild(ctx, peer.ID)
			switch {
			case !ok || build == "":
				results[i] = peerResult{label: label}
			case build == own:
				results[i] = peerResult{label: label, matched: true}
			default:
				results[i] = peerResult{label: label, mismatched: true}
			}
		})
	}
	wg.Wait()
	matching := 1
	var mismatched, unanswered []string
	for _, res := range results {
		switch {
		case res.matched:
			matching++
		case res.mismatched:
			mismatched = append(mismatched, res.label)
		default:
			unanswered = append(unanswered, res.label)
		}
	}
	slices.Sort(mismatched)
	slices.Sort(unanswered)
	if len(mismatched) == 0 && len(unanswered) == 0 {
		return clusterBuildCheck{Uniform: true, Total: len(members), Matching: matching}
	}
	return clusterBuildCheck{
		Reason:     catalogReplayReasonMembersNotUniform,
		Total:      len(members),
		Matching:   matching,
		Mismatched: mismatched,
		Unanswered: unanswered,
	}
}
