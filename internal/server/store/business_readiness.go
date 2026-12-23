package store

import (
	"context"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// CheckBusinessReads exercises the settings, node and login tables.
// It returns no business data and does not seed, recover, or authorize writes.
// Ordinary replicated reads may reach the leader; the HTTP entry must retain
// its separate current membership and material admission checks.
func (s *Store) CheckBusinessReads(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	// Store holds mutexes, so this read uses its own value instead of copying s.
	// A replicated store reads on connections of its own, never behind the
	// business pool's statements (ADR 0109 decision 14).
	scoped := &Store{db: s.readinessHandle().WithContext(ctx), storeState: &storeState{}}
	if err := scoped.RequireServingMaintenancePhase(ctx); err != nil {
		return err
	}
	// Bounded real column reads detect broken business tables without loading
	// a fleet or publishing node details, login identities, or password hashes.
	// The settings read proves the table answers and nothing about its values:
	// one setting that does not parse is that setting's fault, reported by
	// GET /settings and by its readers, and must not take every member out of
	// the entry while the rest of the service works.
	var settingRows []Setting
	if err := scoped.db.Select("key", "value").Limit(1).Find(&settingRows).Error; err != nil {
		return err
	}
	var nodeIDs []uint
	if err := scoped.db.Model(&Node{}).Limit(1).Pluck("id", &nodeIDs).Error; err != nil {
		return err
	}
	var users []User
	t := scoped.defaultTenant()
	if err := t.users(t.db()).Limit(1).Find(&users).Error; err != nil {
		return err
	}
	return ctx.Err()
}

// readinessHandle is the handle CheckBusinessReads reads through.
func (s *Store) readinessHandle() *gorm.DB {
	if s.readinessDB != nil {
		return s.readinessDB
	}
	return s.db
}

// SetDatabaseNodeLeader installs the source DatabaseNodeLeader reads. The
// native runtime installs its database's node verdict while it opens the
// store; a test installs one before it shares the store. It is not
// synchronized with the readers, so it is not called once the store is in
// use. A nil source leaves the previous one in place, and a zero Store,
// which has no shared state, ignores it, as its DatabaseNodeLeader answers
// as a store without a node.
func (s *Store) SetDatabaseNodeLeader(node func() cluster.NodeLeader) {
	if node == nil || s == nil || s.storeState == nil {
		return
	}
	s.nodeLeader = node
}

// DatabaseNodeLeader is what this member's own database node says about its
// leader (ADR 0109 decision 14); a store without a node of its own always
// knows one. It does no I/O.
func (s *Store) DatabaseNodeLeader() cluster.NodeLeader {
	if s == nil || s.storeState == nil || s.nodeLeader == nil {
		return cluster.NodeLeader{Known: true}
	}
	return s.nodeLeader()
}

// SetDatabaseNodeLeaderWatch installs the source WatchDatabaseNodeLeader reads,
// beside SetDatabaseNodeLeader.
func (s *Store) SetDatabaseNodeLeaderWatch(watch func() (cluster.NodeLeader, <-chan struct{})) {
	if watch == nil || s == nil || s.storeState == nil {
		return
	}
	s.nodeLeaderWatch = watch
}

// WatchDatabaseNodeLeader returns the current database node leader snapshot and
// a channel closed on the next leadership Epoch advance; a store without a node
// of its own returns (NodeLeader{Known: true}, nil).
func (s *Store) WatchDatabaseNodeLeader() (cluster.NodeLeader, <-chan struct{}) {
	if s == nil || s.storeState == nil || s.nodeLeaderWatch == nil {
		return cluster.NodeLeader{Known: true}, nil
	}
	return s.nodeLeaderWatch()
}

// SetDatabaseLocalLeadership installs the source DatabaseLocalLeadership
// reads, beside SetDatabaseNodeLeader.
func (s *Store) SetDatabaseLocalLeadership(local func() cluster.LocalLeadership) {
	if local == nil || s == nil || s.storeState == nil {
		return
	}
	s.localLeadership = local
}

// DatabaseLocalLeadership reports whether this member's own database node
// currently leads and how many leadership losses it has seen (ADR 0110
// decision 12.6, GWKS-1012); a store without a node of its own returns the
// zero value (Known=false). It does no I/O.
func (s *Store) DatabaseLocalLeadership() cluster.LocalLeadership {
	if s == nil || s.storeState == nil || s.localLeadership == nil {
		return cluster.LocalLeadership{}
	}
	return s.localLeadership()
}

// ClusterMembershipNode is this member's own database node for a change of
// the cluster membership (docs/adr/0137 decision 6); false on a store
// without one.
func (s *Store) ClusterMembershipNode() (cluster.MembershipNode, bool) {
	if s == nil || s.storeState == nil || s.membershipNode == nil {
		return cluster.MembershipNode{}, false
	}
	return *s.membershipNode, true
}

// SetDatabaseHandoverNode installs the node DatabaseHandoverNode returns.
func (s *Store) SetDatabaseHandoverNode(node cluster.HandoverNode) { s.handoverNode = &node }

// DatabaseHandoverNode is this member's own database node for a handover of
// the leadership (ADR 0125 decision 9); false on a store without one.
func (s *Store) DatabaseHandoverNode() (cluster.HandoverNode, bool) {
	if s == nil || s.storeState == nil || s.handoverNode == nil {
		return cluster.HandoverNode{}, false
	}
	return *s.handoverNode, true
}
