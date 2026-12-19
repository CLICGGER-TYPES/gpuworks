//go:build linux && dqlite

package app

import (
	"context"
	"net/http"
	"net/http/httputil"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// memberMembershipFollowInterval is how often the route table is matched
// against the membership this member last confirmed. Reading it is a memory
// read; the confirmation itself is renewed by the member's material proof.
const memberMembershipFollowInterval = 500 * time.Millisecond

// followMembership keeps the routes to the other members equal to the
// membership this member last confirmed, for as long as the route serves.
//
// The routes noted when the database opened name the members of that
// moment. A member that joins later (a restored seed taking new members, an
// expansion, a member replaced), one that moves, or one that leaves would
// otherwise keep its startup entry, or none, until this process restarts; a
// new member that then leads gets no business from this one, which answers
// 503 leader_unreachable (GWKS-755).
func (f *memberForward) followMembership(ctx context.Context) {
	if f.members == nil {
		return
	}
	ticker := time.NewTicker(memberMembershipFollowInterval)
	defer ticker.Stop()
	for {
		if members, ok := f.members(); ok {
			f.routeMembers(members)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// routeMembers sets the route of every member in members other than this
// one to the session address of its database address, and drops the route
// of every member missing from it except the current leader target (the
// freshly observed leader, or the last observed leader while an observation
// has momentarily aged out). A route whose address changes replaces its
// proxy and closes only the old transport's idle connections so responses
// already streaming finish before the transport closes those connections;
// only a removed non-leader member closes every dialed connection
// immediately (GWKS-1144, GWKS-809). A route that stays the same keeps both
// its proxy and its connections. A request already holding the old proxy may
// still dial through it once; that connection is not tracked here and ends
// with the transport's idle timeout.
//
// An empty list, or one that does not name this member, says nothing about
// the others (this member's own admission is closing), so it changes
// nothing; neither does an entry whose address has no session address.
func (f *memberForward) routeMembers(members []store.ClusterTransportMember) {
	leader := f.reachTargetLeader()
	f.mu.Lock()
	self := f.id
	if self == 0 {
		f.mu.Unlock()
		return
	}
	want := make(map[uint64]string, len(members))
	named := false
	for _, member := range members {
		if member.ID == self {
			named = true
			continue
		}
		if member.ID == 0 {
			continue
		}
		if address := sessionMemberAddress(member.Address); address != "" {
			want[member.ID] = address
		}
	}
	if !named {
		f.mu.Unlock()
		return
	}
	var movedProxies []*httputil.ReverseProxy
	var removedConns []*memberRouteConns
	var added, moved, removed []uint64
	for id, address := range f.routes {
		if id == self {
			continue
		}
		next, kept := want[id]
		if kept && next == address {
			continue
		}
		if kept {
			moved = append(moved, id)
			f.routes[id] = next
			if proxy := f.proxies[id]; proxy != nil {
				movedProxies = append(movedProxies, proxy)
			}
			delete(f.proxies, id)
			delete(f.dialed, id)
			continue
		}
		if leader != 0 && id == leader {
			// Never drop the current leader target's route (whether freshly
			// observed or momentarily stale during a storage stall) on a
			// snapshot that omits it: in-flight forwarded responses finish
			// intact and the route is retired only once another leader is
			// observed (GWKS-1144, GWKS-809).
			continue
		}
		removed = append(removed, id)
		delete(f.routes, id)
		delete(f.proxies, id)
		if dialed := f.dialed[id]; dialed != nil {
			removedConns = append(removedConns, dialed)
		}
		delete(f.dialed, id)
	}
	for id, address := range want {
		if _, known := f.routes[id]; !known {
			added = append(added, id)
			f.routes[id] = address
		}
	}
	f.mu.Unlock()
	for _, proxy := range movedProxies {
		if transport, ok := proxy.Transport.(*http.Transport); ok {
			transport.CloseIdleConnections()
		}
	}
	for _, dialed := range removedConns {
		dialed.closeAll()
	}
	if f.log != nil && len(added)+len(moved)+len(removed) > 0 {
		f.log.Info("member routes follow the confirmed membership", "this_member", self, "added", added, "moved", moved, "removed", removed)
	}
}
