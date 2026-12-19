//go:build linux && dqlite

package app

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// formerLeaderWatcher keeps probing a former database leader that this member
// still has active forwarded connections dialed to (typically upgraded agent
// data lanes), after leader observation has moved on to another member.
//
// Only members that were previously observed as leader are watched, and only on
// leader transitions: inter-member keep-alive pools to non-leader followers
// (such as observability sync or material transfers) are never touched.
//
// On a healthy leader change the former leader still answers the member-route
// reach probe (503 not_the_leader) and retires those data lanes on its own
// schedule so in-flight inference streams finish (ADR 0096). When the former
// leader is isolated on the member route instead, the majority elects a new
// leader before the old route is judged down, so probeLeaderRoute stops probing
// the former leader; without this watcher the forwarded data lanes stay open on
// the blackholed socket until the agent's own yamux keepalive expires (~40 s,
// GWKS-921). Once the former leader fails memberReachFailuresDown probes, this
// watcher closes the remaining dialed connections so the agent redials its data
// lane to the new leader at once. If leadership returns to a watched member,
// its watcher is cancelled immediately so live connections to the restored
// leader are never closed.
type formerLeaderWatcher struct {
	wg       sync.WaitGroup
	mu       sync.Mutex
	watching map[uint64]*formerWatchEntry
}

type formerWatchEntry struct {
	cancel context.CancelFunc
}

// cancel aborts any active watcher for member, used when member becomes the
// active leader target again.
func (w *formerLeaderWatcher) cancel(member uint64) {
	w.mu.Lock()
	entry := w.watching[member]
	if entry != nil {
		delete(w.watching, member)
	}
	w.mu.Unlock()
	if entry != nil {
		entry.cancel()
	}
}

// watchFormer starts watching former if it still has active dialed connections
// after idle sockets are closed. It is a no-op if former is current, this
// member, already watched, or has no active dialed connections.
func (w *formerLeaderWatcher) watchFormer(ctx context.Context, f *memberForward, former, current uint64) {
	if former == 0 || former == current || former == f.memberID() {
		return
	}
	f.closeIdleTo(former)
	if f.dialedCount(former) == 0 {
		return
	}
	reach := f.reach.current()
	prior := 0
	if reach != nil && reach.leader == former {
		prior = reach.failures
	}
	watchCtx, cancel := context.WithCancel(ctx)
	entry := &formerWatchEntry{cancel: cancel}
	w.mu.Lock()
	if w.watching == nil {
		w.watching = map[uint64]*formerWatchEntry{}
	}
	if w.watching[former] != nil {
		w.mu.Unlock()
		cancel()
		return
	}
	w.watching[former] = entry
	w.mu.Unlock()
	w.wg.Go(func() {
		defer func() {
			cancel()
			w.mu.Lock()
			if w.watching[former] == entry {
				delete(w.watching, former)
			}
			w.mu.Unlock()
		}()
		f.watchFormerLeaderRoute(watchCtx, former, prior)
	})
}

func (w *formerLeaderWatcher) wait() { w.wg.Wait() }

// noteFormerLeader records previous.leader as a genuine former leader when
// observeLeaderOnce transitions to a different leader, and removes leader
// itself from the pending former set if it became leader again.
func (f *memberForward) noteFormerLeader(previous *memberLeaderObservation, leader uint64) {
	if previous == nil || previous.leader == leader {
		return
	}
	f.mu.Lock()
	if f.formerLeaders != nil {
		delete(f.formerLeaders, leader)
	}
	if previous.leader != 0 && previous.leader != f.id {
		if f.formerLeaders == nil {
			f.formerLeaders = map[uint64]struct{}{}
		}
		f.formerLeaders[previous.leader] = struct{}{}
	}
	f.mu.Unlock()
}

// takeFormerLeaders drains genuine former leader ids recorded since the last
// call, omitting current. Steady-state ticks return nil without touching any
// proxy or dialed connection set.
func (f *memberForward) takeFormerLeaders(current uint64) []uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.formerLeaders) == 0 {
		return nil
	}
	delete(f.formerLeaders, current)
	if len(f.formerLeaders) == 0 {
		return nil
	}
	out := make([]uint64, 0, len(f.formerLeaders))
	for id := range f.formerLeaders {
		if id != 0 && id != f.id {
			out = append(out, id)
		}
	}
	clear(f.formerLeaders)
	return out
}

// isCurrentLeaderTarget reports whether id is the leader target
// probeLeaderRoute currently owns (the freshly observed leader, or the last
// observed leader while an observation has aged out).
func (f *memberForward) isCurrentLeaderTarget(id uint64) bool {
	current, known := f.observedLeader()
	if !known {
		current = f.lastObservedLeader()
	}
	return current == id
}

func (f *memberForward) dialedCount(member uint64) int {
	f.mu.Lock()
	dialed := f.dialed[member]
	f.mu.Unlock()
	if dialed == nil {
		return 0
	}
	return dialed.count()
}

func (f *memberForward) closeIdleTo(member uint64) {
	f.mu.Lock()
	proxy := f.proxies[member]
	f.mu.Unlock()
	if proxy == nil {
		return
	}
	if transport, ok := proxy.Transport.(*http.Transport); ok {
		transport.CloseIdleConnections()
	}
}

// formerLeaderReachable probes former on the member route and reports whether
// the peer answered over TLS/HTTP (including 503 not_the_leader /
// no_known_leader, which is the expected healthy reply from a former leader).
func (f *memberForward) formerLeaderReachable(ctx context.Context, former uint64) bool {
	proxy := f.proxyTo(former)
	f.mu.Lock()
	address := f.routes[former]
	f.mu.Unlock()
	if proxy == nil || address == "" {
		return false
	}
	failure, answered, _ := f.askReach(ctx, proxy, address)
	return failure == reachNotFailed || !answered
}

func (f *memberForward) watchFormerLeaderRoute(ctx context.Context, former uint64, priorFailures int) {
	failures := priorFailures
	for {
		if ctx.Err() != nil || f.isCurrentLeaderTarget(former) {
			return
		}
		f.closeIdleTo(former)
		if f.dialedCount(former) == 0 {
			return
		}
		if f.formerLeaderReachable(ctx, former) {
			if ctx.Err() != nil || f.isCurrentLeaderTarget(former) {
				return
			}
			failures = 0
			f.closeIdleTo(former)
			if f.dialedCount(former) == 0 {
				return
			}
			if !waitMemberForwardContext(ctx, memberReachInterval) {
				return
			}
			continue
		}
		if ctx.Err() != nil || f.isCurrentLeaderTarget(former) {
			return
		}
		failures++
		if failures >= memberReachFailuresDown {
			if ctx.Err() != nil || f.isCurrentLeaderTarget(former) || f.dialedCount(former) == 0 {
				return
			}
			closed := f.closeFormerRouteTo(former)
			if f.log != nil && closed > 0 {
				f.log.Warn("route to former database leader is down; closed remaining forwarded connections",
					"former_leader", former, "this_member", f.memberID(),
					"failed_probes", failures, "connections_closed", closed)
			}
			return
		}
		if !waitMemberForwardContext(ctx, memberLeaderObserveInterval) {
			return
		}
	}
}

// closeFormerRouteTo closes dialed connections to former only if former is
// still not the current leader target when the dialed set is fetched under
// f.mu, preventing a concurrent leadership return from having its live
// connections torn down mid-response (GWKS-809).
func (f *memberForward) closeFormerRouteTo(former uint64) int {
	f.mu.Lock()
	if f.isCurrentLeaderTarget(former) {
		f.mu.Unlock()
		return 0
	}
	dialed := f.dialed[former]
	f.mu.Unlock()
	if dialed == nil || f.isCurrentLeaderTarget(former) {
		return 0
	}
	return dialed.closeAll()
}

func waitMemberForwardContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
