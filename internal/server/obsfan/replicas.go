package obsfan

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/obsreplica"
)

// restoredSyntheticBit marks a synthetic member ID allocated when a restored
// pre-restore replica's archived origin ID happens to equal a live member ID
// (or when a departed origin also carries a separate .restored archive).
const restoredSyntheticBit uint64 = 1 << 62

const restoredMemberPrefix = "restored-member-"

const (
	defaultPeerInventoryTTL = 10 * time.Second
	peerInventoryAskTimeout = 2 * time.Second
)

// replicaHolder names the single best holder (local when Peer == nil, or a
// surviving peer when Peer != nil) of one shadow replica origin.
type replicaHolder struct {
	OriginID    uint64
	Peer        *memberdata.Member // nil means local r.Replicas
	WatermarkMS int64
	Restored    bool
}

func betterHolder(a, b replicaHolder) bool {
	if a.WatermarkMS != b.WatermarkMS {
		return a.WatermarkMS > b.WatermarkMS
	}
	// Prefer local on equal watermark.
	if (a.Peer == nil) != (b.Peer == nil) {
		return a.Peer == nil
	}
	if a.Peer != nil && b.Peer != nil {
		return a.Peer.ID < b.Peer.ID
	}
	return false
}

type replicaPlan struct {
	reader    *Reader
	storeName string

	mu          sync.RWMutex
	members     []memberdata.Member
	direct      map[uint64]replicaHolder // synthetic or departed Member.ID -> chosen holder
	liveHolders map[uint64]replicaHolder // live Member.ID -> highest-watermark non-restored holder
	fallbacks   map[uint64]replicaHolder // live Member.ID that failed round 1 -> locked fallback holder
}

func (p *replicaPlan) directHolder(memberID uint64) (replicaHolder, bool) {
	if p == nil {
		return replicaHolder{}, false
	}
	p.mu.RLock()
	h, ok := p.direct[memberID]
	p.mu.RUnlock()
	return h, ok
}

func (p *replicaPlan) activeFallback(memberID uint64) (replicaHolder, bool) {
	if p == nil {
		return replicaHolder{}, false
	}
	p.mu.RLock()
	h, ok := p.fallbacks[memberID]
	p.mu.RUnlock()
	return h, ok
}

// resolveFallback picks the single surviving holder (local or remote peer)
// with the highest watermark for an offline live memberID (excluding .restored
// prior-generation archives) and locks it for subsequent pagination rounds.
// Peer inventory is fetched lazily on failure (excluding the failed memberID),
// coalesced via singleflight, and bounded by the negative-cache TTL.
func (p *replicaPlan) resolveFallback(ctx context.Context, memberID uint64) (replicaHolder, bool) {
	if p == nil || p.reader == nil || p.reader.Replicas == nil || memberID == 0 {
		return replicaHolder{}, false
	}
	p.mu.RLock()
	if h, ok := p.fallbacks[memberID]; ok {
		p.mu.RUnlock()
		return h, true
	}
	members := slices.Clone(p.members)
	p.mu.RUnlock()

	peerInv := p.reader.fetchPeerInventoryLazy(ctx, members, memberID)
	best, ok := pickBestHolder(p.reader.Replicas, peerInv, members, p.storeName, memberID, false, memberID)
	if !ok {
		return replicaHolder{}, false
	}
	p.mu.Lock()
	p.liveHolders[memberID] = best
	p.fallbacks[memberID] = best
	p.mu.Unlock()
	return best, true
}

func (r *Reader) inventoryTTL() time.Duration {
	if r.invTTLOverride > 0 {
		return r.invTTLOverride
	}
	return defaultPeerInventoryTTL
}

func peerInvHasDepartedOrRestored(inv map[uint64][]obsreplica.OriginInventory, liveIDs map[uint64]bool) bool {
	for _, items := range inv {
		for _, item := range items {
			if item.OriginID == 0 {
				continue
			}
			if item.Restored || !liveIDs[item.OriginID] {
				return true
			}
		}
	}
	return false
}

// observeMembership tracks live member IDs and reports whether a peer
// inventory refresh is needed: either a previously observed live member
// permanently departed (shrank) or a previously discovered departed/restored
// peer archive's cache TTL expired. Healthy steady-state clusters with no
// departed/restored peer archives issue ZERO member_obs_replicas RPCs.
func (r *Reader) observeMembership(base []memberdata.Member) (needsRefresh bool, cached map[uint64][]obsreplica.OriginInventory) {
	cur := make(map[uint64]bool, len(base))
	for _, m := range base {
		if m.ID != 0 {
			cur[m.ID] = true
		}
	}
	r.invMu.Lock()
	defer r.invMu.Unlock()
	shrank := false
	if len(r.invSeenMembers) > 0 {
		for prevID := range r.invSeenMembers {
			if !cur[prevID] {
				shrank = true
				break
			}
		}
	}
	if len(cur) > 0 {
		r.invSeenMembers = cur
	}
	if shrank {
		r.invFetchedAt = time.Time{}
		r.invPeers = nil
		r.invSkippedPeer = 0
		return true, nil
	}
	fresh := !r.invFetchedAt.IsZero() && time.Now().UTC().Sub(r.invFetchedAt) < r.inventoryTTL()
	if fresh {
		return false, r.invPeers
	}
	if r.invHasPeerDeparted {
		// TTL expired while a departed/restored peer archive was tracked:
		// refresh so departed history remains visible across TTL windows
		// until retention GCs it and invHasPeerDeparted flips back to false.
		return true, nil
	}
	return false, nil
}

// fetchPeerInventoryLazy returns cached peer replica inventory when fresh
// (including negative cache hits), otherwise refreshes from surviving peers
// excluding skipPeerID, coalescing concurrent callers via singleflight so
// fallback storms cannot stall queries. If the cached snapshot previously
// skipped a different peer (invSkippedPeer != 0 && invSkippedPeer != skipPeerID),
// the cache is bypassed so rapid failover to a second failing peer is never
// starved.
func (r *Reader) fetchPeerInventoryLazy(ctx context.Context, members []memberdata.Member, skipPeerID uint64) map[uint64][]obsreplica.OriginInventory {
	if r == nil || r.Ask == nil || len(members) == 0 {
		return nil
	}
	now := time.Now().UTC()

	r.invMu.Lock()
	cacheValid := !r.invFetchedAt.IsZero() && now.Sub(r.invFetchedAt) < r.inventoryTTL() &&
		(r.invSkippedPeer == 0 || r.invSkippedPeer == skipPeerID)
	if cacheValid {
		cached := r.invPeers
		r.invMu.Unlock()
		return cached
	}
	if flight := r.invFlight; flight != nil && (flight.skipPeerID == 0 || flight.skipPeerID == skipPeerID) {
		r.invMu.Unlock()
		select {
		case <-flight.done:
			return flight.res
		case <-ctx.Done():
			return nil
		}
	}
	flight := &peerInvFlight{done: make(chan struct{}), skipPeerID: skipPeerID}
	r.invFlight = flight
	r.invMu.Unlock()

	liveIDs := make(map[uint64]bool, len(members))
	var peers []memberdata.Member
	for _, m := range members {
		if m.ID != 0 {
			liveIDs[m.ID] = true
		}
		if !m.Self && m.ID != 0 && m.ID != skipPeerID {
			peers = append(peers, m)
		}
	}
	fresh := make(map[uint64][]obsreplica.OriginInventory, len(peers))
	if len(peers) > 0 {
		results := make([][]obsreplica.OriginInventory, len(peers))
		var wg sync.WaitGroup
		for i, peer := range peers {
			wg.Add(1)
			go func(idx int, p memberdata.Member) {
				defer wg.Done()
				qCtx, cancel := context.WithTimeout(ctx, peerInventoryAskTimeout)
				defer cancel()
				raw, err := r.Ask(qCtx, p, ReplicaInventoryModule, nil)
				if err != nil || len(raw) == 0 {
					return
				}
				var inv []obsreplica.OriginInventory
				if err := json.Unmarshal(raw, &inv); err == nil {
					results[idx] = inv
				}
			}(i, peer)
		}
		wg.Wait()
		for i, peer := range peers {
			if len(results[i]) > 0 {
				fresh[peer.ID] = results[i]
			}
		}
	}

	hasDeparted := peerInvHasDepartedOrRestored(fresh, liveIDs)
	r.invMu.Lock()
	// Record invFetchedAt even when fresh is empty (negative cache) so missing
	// replicas do not trigger repeated 2s peer broadcasts within TTL.
	if ctx.Err() == nil {
		r.invPeers = fresh
		r.invFetchedAt = time.Now().UTC()
		r.invSkippedPeer = skipPeerID
		r.invHasPeerDeparted = hasDeparted
	}
	flight.res = fresh
	if r.invFlight == flight {
		r.invFlight = nil
	}
	close(flight.done)
	r.invMu.Unlock()
	return fresh
}

// pickBestHolder picks the single highest-watermark holder (local or surviving
// peer, excluding skipPeerID) matching (originID, storeName, wantRestored).
func pickBestHolder(
	local *obsreplica.Pool,
	peerInv map[uint64][]obsreplica.OriginInventory,
	members []memberdata.Member,
	storeName string,
	originID uint64,
	wantRestored bool,
	skipPeerID uint64,
) (replicaHolder, bool) {
	var best replicaHolder
	found := false
	consider := func(cand replicaHolder) {
		if !found || betterHolder(cand, best) {
			best = cand
			found = true
		}
	}
	if local != nil {
		for _, item := range local.InventoryForStore(storeName) {
			if item.OriginID == originID && item.Restored == wantRestored {
				consider(replicaHolder{
					OriginID:    originID,
					WatermarkMS: item.WatermarkMS,
					Restored:    wantRestored,
				})
			}
		}
	}
	peerByID := make(map[uint64]memberdata.Member, len(members))
	for _, m := range members {
		if !m.Self && m.ID != 0 && m.ID != skipPeerID {
			peerByID[m.ID] = m
		}
	}
	for pid, items := range peerInv {
		if pid == skipPeerID {
			continue
		}
		peer, ok := peerByID[pid]
		if !ok {
			continue
		}
		for _, item := range items {
			if item.OriginID == originID && item.Store == storeName && item.Restored == wantRestored {
				pCopy := peer
				consider(replicaHolder{
					OriginID:    originID,
					Peer:        &pCopy,
					WatermarkMS: item.WatermarkMS,
					Restored:    wantRestored,
				})
			}
		}
	}
	return best, found
}

// membersWithReplicas returns a MemberList that includes live cluster members
// plus any local or cached peer-held obs-replicas/<originID>/ databases for
// origins not currently in the live membership (or restored pre-restore
// archives). Healthy steady-state queries issue ZERO member_obs_replicas RPCs
// and scan only the requested store's cached local inventory (ADR 0155).
func (r *Reader) membersWithReplicas(storeName string) (memberdata.MemberList, *replicaPlan) {
	if r.Replicas == nil {
		return r.Members, nil
	}
	plan := &replicaPlan{
		reader:      r,
		storeName:   storeName,
		direct:      map[uint64]replicaHolder{},
		liveHolders: map[uint64]replicaHolder{},
		fallbacks:   map[uint64]replicaHolder{},
	}
	list := func(ctx context.Context) ([]memberdata.Member, error) {
		var base []memberdata.Member
		if r.Members != nil {
			var err error
			base, err = r.Members(ctx)
			if err != nil {
				return nil, err
			}
		}
		localInv := r.Replicas.InventoryForStore(storeName)
		needsRefresh, peerInv := r.observeMembership(base)
		if needsRefresh {
			// Either a previously observed live member permanently departed,
			// or a tracked departed/restored peer archive's TTL expired:
			// refresh via singleflight so departed history stays visible
			// throughout retention and returns to zero RPCs once GC'd.
			peerInv = r.fetchPeerInventoryLazy(ctx, base, 0)
		}

		peerByID := make(map[uint64]memberdata.Member, len(base))
		liveIDs := make(map[uint64]bool, len(base))
		hasSelf := false
		for _, m := range base {
			if m.ID != 0 {
				liveIDs[m.ID] = true
				if !m.Self {
					peerByID[m.ID] = m
				}
			}
			if m.Self {
				hasSelf = true
			}
		}

		type originKey struct {
			originID uint64
			restored bool
		}
		bestByKey := map[originKey]replicaHolder{}
		consider := func(item obsreplica.OriginInventory, peer *memberdata.Member) {
			if item.Store != storeName || item.OriginID == 0 {
				return
			}
			key := originKey{originID: item.OriginID, restored: item.Restored}
			cand := replicaHolder{
				OriginID:    item.OriginID,
				Peer:        peer,
				WatermarkMS: item.WatermarkMS,
				Restored:    item.Restored,
			}
			if cur, exists := bestByKey[key]; !exists || betterHolder(cand, cur) {
				bestByKey[key] = cand
			}
		}
		for _, item := range localInv {
			consider(item, nil)
		}
		for pid, items := range peerInv {
			peer, ok := peerByID[pid]
			if !ok {
				continue
			}
			for _, item := range items {
				pCopy := peer
				consider(item, &pCopy)
			}
		}

		if len(bestByKey) == 0 {
			plan.mu.Lock()
			plan.members = slices.Clone(base)
			plan.mu.Unlock()
			return base, nil
		}

		out := make([]memberdata.Member, 0, len(base)+len(bestByKey)+1)
		out = append(out, base...)
		if !hasSelf {
			out = append([]memberdata.Member{{Self: true}}, out...)
		}

		keys := make([]originKey, 0, len(bestByKey))
		for k := range bestByKey {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, func(a, b originKey) int {
			if a.originID != b.originID {
				if a.originID < b.originID {
					return -1
				}
				return 1
			}
			if a.restored != b.restored {
				if !a.restored {
					return -1
				}
				return 1
			}
			return 0
		})

		addedDeparted := map[uint64]bool{}
		plan.mu.Lock()
		plan.members = slices.Clone(base)
		for _, k := range keys {
			holder := bestByKey[k]
			if !liveIDs[k.originID] {
				if !addedDeparted[k.originID] {
					addedDeparted[k.originID] = true
					out = append(out, memberdata.Member{
						ID:   k.originID,
						Name: memberdata.MemberName(k.originID, ""),
					})
					plan.direct[k.originID] = holder
					continue
				}
				// A departed origin that holds BOTH a non-restored live replica
				// and a prior-generation .restored archive exposes the restored
				// copy under restored-member-<id> rather than dropping it.
				if k.restored {
					synthID := restoredSyntheticBit | k.originID
					out = append(out, memberdata.Member{
						ID:   synthID,
						Name: fmt.Sprintf("%s%d", restoredMemberPrefix, k.originID),
					})
					plan.direct[synthID] = holder
				}
				continue
			}
			if k.restored {
				synthID := restoredSyntheticBit | k.originID
				out = append(out, memberdata.Member{
					ID:   synthID,
					Name: fmt.Sprintf("%s%d", restoredMemberPrefix, k.originID),
				})
				plan.direct[synthID] = holder
				continue
			}
			plan.liveHolders[k.originID] = holder
		}
		plan.mu.Unlock()
		return out, nil
	}
	return list, plan
}

// parseReplicaMemberName parses a synthetic replica member name ("member-<id>"
// or "restored-member-<id>") back into its positive origin ID.
func parseReplicaMemberName(name string) (uint64, bool) {
	var raw string
	switch {
	case strings.HasPrefix(name, restoredMemberPrefix):
		raw = strings.TrimPrefix(name, restoredMemberPrefix)
	case strings.HasPrefix(name, "member-"):
		raw = strings.TrimPrefix(name, "member-")
	default:
		return 0, false
	}
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 || strconv.FormatUint(id, 10) != raw {
		return 0, false
	}
	return id, true
}
