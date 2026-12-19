//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// The carry-over of an unanswered renewal holds only while the peers still
// answer this member (ADR 0109 decision 11). A stall of the shared storage
// leaves every member's renewal unanswered, but their listeners still answer
// HTTP; a member cut off from its peers gets no answer from any of them.

// materialPeerContactPath is what the contact check asks. Its answer does not
// matter: any HTTP answer is an answer, including a 404 from a peer whose
// build serves nothing there.
const materialPeerContactPath = materialReplicaPath

// peersAnswer asks every peer of the last confirmed member list, on its
// enrollment listener with this member's identity (the listener the proof's
// peer quorum reads material from), and reports whether at least half of the
// members other than this one answered: with this member, a majority. ctx
// bounds the whole check. While the peers stay silent the background recheck
// and the check after each result each run about once per interval, so the
// check that finds no majority warns at most once per interval of now.
func (a *App) peersAnswer(now func() time.Time, interval time.Duration) func(context.Context) bool {
	if a == nil {
		return func(context.Context) bool { return false }
	}
	warn := warnAtMostEvery(now, interval, a.log)
	return func(ctx context.Context) bool {
		return peersAnswerFor(ctx, a.store, func() (*enrollmentBundle, error) {
			return readEnrollmentBundle(a.cfg.DataDir, false)
		}, warn)
	}
}

// warnAtMostEvery is log.Warn that drops a call within interval of the last
// one it passed on.
func warnAtMostEvery(now func() time.Time, interval time.Duration, log *slog.Logger) func(string, ...any) {
	var mu sync.Mutex
	var last time.Time
	return func(msg string, args ...any) {
		if log == nil {
			return
		}
		mu.Lock()
		at := now()
		if !last.IsZero() && at.Sub(last) < interval {
			mu.Unlock()
			return
		}
		last = at
		mu.Unlock()
		log.Warn(msg, args...)
	}
}

// peersAnswerFor is peersAnswer for a store and this member's enrollment
// identity. A check that does not find a majority warns why, with a stable
// reason: what it could not ask, or each peer that did not answer.
func peersAnswerFor(ctx context.Context, st *store.Store, loadIdentity func() (*enrollmentBundle, error), warn func(string, ...any)) bool {
	unanswered := func(reason string, args ...any) bool {
		if warn != nil {
			warn("cluster peers did not answer this member", append([]any{"reason", reason}, args...)...)
		}
		return false
	}
	if st == nil {
		return unanswered("store_unavailable")
	}
	route, ok := st.ClusterSessionRoute()
	if !ok || route.ID == 0 {
		return unanswered("member_identity_unknown")
	}
	grant, ok := st.ConfirmedClusterMembershipGrant(processMaterialProofTiming().unconfirmedLimit())
	if !ok {
		return unanswered("membership_unconfirmed")
	}
	bundle, err := loadIdentity()
	if err == nil && bundle == nil {
		err = errors.New("no enrollment identity")
	}
	if err != nil {
		return unanswered("enrollment_identity_unavailable", "error", err)
	}
	answered, failures := askPeersForContactGrant(ctx, grant, route.ID, func(peer store.ClusterTransportMember) (*http.Client, error) {
		return memberMaterialClient(bundle, peer.EnrollmentOrigin, peer.KeyFingerprint)
	})
	if !answered {
		return unanswered("peers_silent", "members", len(grant.Counted()), "failures", failures)
	}
	return true
}

// askPeersForContactGrant asks the voter/eligible peers from store.MaterialMajority
// once in parallel and reports whether at least the required number answered.
func askPeersForContactGrant(ctx context.Context, grant store.ClusterMembershipGrant, self uint64, client func(store.ClusterTransportMember) (*http.Client, error)) (bool, []string) {
	if len(grant.Counted()) < 2 {
		return false, []string{"no peer to ask"}
	}
	peers, need := store.MaterialMajority(grant, self)
	if need == 0 || len(peers) == 0 {
		return false, []string{"no peer to ask"}
	}
	return askPeerListForContact(ctx, peers, need, client)
}

// askPeersForContact asks each member other than self once, in parallel, and
// reports whether at least len(members)/2 of them gave an HTTP answer, and
// for each peer that did not, its ID, origin and error.
func askPeersForContact(ctx context.Context, members []store.ClusterTransportMember, self uint64, client func(store.ClusterTransportMember) (*http.Client, error)) (bool, []string) {
	need := len(members) / 2
	if need == 0 {
		return false, []string{"no peer to ask"}
	}
	peers := make([]store.ClusterTransportMember, 0, len(members))
	for _, peer := range members {
		if peer.ID != self {
			peers = append(peers, peer)
		}
	}
	return askPeerListForContact(ctx, peers, need, client)
}

// peerContactQuorumGrace bounds how long askPeerListForContact waits for
// remaining peers after enough peers have already answered to form a majority.
// This lets fast peers finish without letting a silent or dead follower stall
// the proof slot for the entire retry interval.
var peerContactQuorumGrace = 200 * time.Millisecond

func askPeerListForContact(ctx context.Context, peers []store.ClusterTransportMember, need int, client func(store.ClusterTransportMember) (*http.Client, error)) (bool, []string) {
	askCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	answered := 0
	var failures []string
	var grace *time.Timer
	var asks sync.WaitGroup
	for _, peer := range peers {
		asks.Go(func() {
			err := askPeer(askCtx, peer, client)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failures = append(failures, fmt.Sprintf("member %d at %q: %v", peer.ID, peer.EnrollmentOrigin, err))
				return
			}
			answered++
			if answered >= need && grace == nil && peerContactQuorumGrace > 0 {
				grace = time.AfterFunc(peerContactQuorumGrace, cancel)
			} else if answered >= need && peerContactQuorumGrace <= 0 {
				cancel()
			}
		})
	}
	asks.Wait()
	mu.Lock()
	if grace != nil {
		grace.Stop()
	}
	ok := answered >= need
	mu.Unlock()
	return ok, failures
}

// askPeer returns nil when the peer gave any HTTP answer.
func askPeer(ctx context.Context, peer store.ClusterTransportMember, client func(store.ClusterTransportMember) (*http.Client, error)) error {
	if peer.EnrollmentOrigin == "" {
		return errors.New("no enrollment origin")
	}
	c, err := client(peer)
	if err != nil {
		return fmt.Errorf("client: %w", err)
	}
	defer c.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, peer.EnrollmentOrigin+materialPeerContactPath, nil)
	if err != nil {
		return fmt.Errorf("request: %w", err)
	}
	response, err := c.Do(request)
	if err != nil {
		return err
	}
	_ = response.Body.Close()
	return nil
}
