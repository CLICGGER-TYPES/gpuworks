package obsfan

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// restoredSyntheticBit marks a synthetic member ID allocated when a restored
// pre-restore replica's archived origin ID happens to equal a live member ID
// (e.g., backup taken on member 2 whose restored seed ID is 1, or a member
// that rejoined from an empty data directory and received the same Raft ID).
const restoredSyntheticBit uint64 = 1 << 62

const restoredMemberPrefix = "restored-member-"

type replicaPlan struct {
	mu       sync.RWMutex
	direct   map[uint64]uint64 // synthetic or origin memberdata.Member.ID -> obsreplica originID
	restored map[uint64]bool   // originIDs holding .restored pre-restore archives (must not serve as live-peer fallback)
}

func (p *replicaPlan) directOrigin(memberID uint64) (uint64, bool) {
	if p == nil {
		return 0, false
	}
	p.mu.RLock()
	id, ok := p.direct[memberID]
	p.mu.RUnlock()
	return id, ok
}

// allowFallback reports whether memberID's local obs-replicas/<memberID>/ may
// be used as a fallback when live peer memberID fails to answer. It returns
// false for .restored prior-generation archives, which are already queried
// under their own synthetic restored-member-<id> identity and must never
// double-count or mask an offline live peer.
func (p *replicaPlan) allowFallback(memberID uint64) bool {
	if p == nil {
		return false
	}
	p.mu.RLock()
	isRestored := p.restored[memberID]
	p.mu.RUnlock()
	return !isRestored
}

// membersWithReplicas returns a MemberList that includes live cluster members
// plus any local obs-replicas/<originID>/ databases for origins not currently
// in the live membership (or restored pre-restore archives whose archived ID
// collides with a live member ID). Live members that have a non-restored
// replica are NOT duplicated: their live primary is asked first and the local
// shadow DB is queried only as a fallback if the live member fails to answer.
func (r *Reader) membersWithReplicas(storeName string) (memberdata.MemberList, *replicaPlan) {
	if r.Replicas == nil {
		return r.Members, nil
	}
	plan := &replicaPlan{direct: map[uint64]uint64{}, restored: map[uint64]bool{}}
	list := func(ctx context.Context) ([]memberdata.Member, error) {
		var base []memberdata.Member
		if r.Members != nil {
			var err error
			base, err = r.Members(ctx)
			if err != nil {
				return nil, err
			}
		}
		origins := r.Replicas.OriginsFor(storeName)
		if len(origins) == 0 {
			return base, nil
		}
		out := make([]memberdata.Member, 0, len(base)+len(origins)+1)
		liveIDs := make(map[uint64]bool, len(base))
		hasSelf := false
		for _, m := range base {
			out = append(out, m)
			if m.ID != 0 {
				liveIDs[m.ID] = true
			}
			if m.Self {
				hasSelf = true
			}
		}
		if !hasSelf {
			out = append([]memberdata.Member{{Self: true}}, out...)
		}
		plan.mu.Lock()
		for _, o := range origins {
			if o.Restored {
				plan.restored[o.ID] = true
			}
			if !liveIDs[o.ID] {
				out = append(out, memberdata.Member{
					ID:   o.ID,
					Name: memberdata.MemberName(o.ID, ""),
				})
				plan.direct[o.ID] = o.ID
				continue
			}
			if o.Restored {
				synthID := restoredSyntheticBit | o.ID
				out = append(out, memberdata.Member{
					ID:   synthID,
					Name: fmt.Sprintf("%s%d", restoredMemberPrefix, o.ID),
				})
				plan.direct[synthID] = o.ID
			}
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
