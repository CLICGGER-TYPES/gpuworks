package cluster

import "context"

// MembershipNode is this member's database node as a membership change
// sees it: the membership, the leader, and the calls that change a
// member's role or take it out of the membership. It holds no SQL pool,
// so a holder cannot read or write business data through it. Which calls
// may be made, and in which order, is the caller's to decide (the server's
// MembershipChange, docs/adr/0137 decision 6).
type MembershipNode struct {
	db *Database
}

// MembershipNode is this database's node for membership changes.
func (d *Database) MembershipNode() MembershipNode { return MembershipNode{db: d} }

// Self is this member's node id, 0 when it has none.
func (n MembershipNode) Self() uint64 {
	if n.db == nil {
		return 0
	}
	return n.db.ID
}

func (n MembershipNode) Members(ctx context.Context) ([]Member, error) {
	if n.db == nil || n.db.members == nil {
		return nil, ErrUnavailable
	}
	return n.db.Members(ctx)
}

func (n MembershipNode) Leader(ctx context.Context) (Member, error) {
	if n.db == nil || n.db.leader == nil {
		return Member{}, ErrUnavailable
	}
	return n.db.Leader(ctx)
}

func (n MembershipNode) Transfer(ctx context.Context, id uint64) error {
	if n.db == nil || n.db.transfer == nil {
		return ErrUnavailable
	}
	return n.db.Transfer(ctx, id)
}

func (n MembershipNode) Assign(ctx context.Context, id uint64, role string) error {
	return n.db.Assign(ctx, id, role)
}

func (n MembershipNode) Remove(ctx context.Context, id uint64) error {
	return n.db.Remove(ctx, id)
}

func (n MembershipNode) Answers(ctx context.Context, address string) error {
	return n.db.Answers(ctx, address)
}

func (n MembershipNode) Weigh(ctx context.Context, address string, weight uint64) error {
	return n.db.Weigh(ctx, address, weight)
}

func (n MembershipNode) QuorumProof(ctx context.Context) (QuorumProof, error) {
	if n.db == nil {
		return QuorumProof{}, ErrUnavailable
	}
	return n.db.QuorumProof(ctx)
}
