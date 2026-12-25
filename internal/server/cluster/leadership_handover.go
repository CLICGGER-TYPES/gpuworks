package cluster

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// handoverFloor is the least a stop's handover is given, whatever the tier:
// enough for the connection to the local node and its answers on a tier
// whose election timer is shorter than that.
const handoverFloor = time.Second

// handoverPoll is how often a stop that handed over looks for the member
// that took over.
const handoverPoll = 20 * time.Millisecond

// handoverBound is how long a stop's handover may take in all: the longest
// a follower of tier waits before it campaigns, and at least handoverFloor.
// A handover that succeeds ends in milliseconds; one that fails adds at most
// this bound to the stop, before the followers' own election timeout.
// The node itself abandons a transfer that has not finished within one
// election timeout, so the transfer ends well inside this bound; the rest
// is the connection to the node and the look for the new leader.
//
// It does not share the stop's StopDeadline. The handover runs inside
// Database.Close after both pools are closed, so every write of the stop
// has ended before it starts: the deadline bounds those writes' waits for
// a leader, and the bound is added after them. The longest stop is
// therefore the business drain, then the writes within their deadline, then
// this bound, then the database process's own stop (HelperStopWait).
func handoverBound(tier storagetier.Tier) time.Duration {
	_, longest := tier.ElectionTimer()
	return max(longest, handoverFloor)
}

// Reasons a stop skipped the handover, the reason parameter of
// messages.ErrorClusterLeadershipHandoverSkipped.
const (
	handoverNotLeader    = "not_leader"
	handoverNoOtherVoter = "no_other_voter"
)

// Reasons a stopping leader did not hand its leadership over, the reason
// parameter of messages.ErrorClusterLeadershipNotHandedOver.
const (
	handoverNodeUnreachable = "node_unreachable"
	handoverRefused         = "refused"
	handoverTimedOut        = "timed_out"
	handoverNoSuccessor     = "no_successor"
)

// leadershipNode is what a stopping member asks its own database node: who
// it takes to lead, how many voters other than itself its configuration
// has, and to hand the leadership over to a voter it picks.
type leadershipNode interface {
	// Leader is the leader the node knows of; 0 when it knows none.
	Leader(ctx context.Context) (uint64, error)
	OtherVoters(ctx context.Context) (int, error)
	// TransferToAnyVoter returns once this node no longer leads; an error
	// when it still does, or could not start the transfer.
	TransferToAnyVoter(ctx context.Context) error
	Close() error
}

// handOverLeadership is the step of a stop just before the database process
// is interrupted: when this member leads, it asks its own node to hand the
// leadership to another voter, so the others need not wait out an election
// timeout (docs/explanation/control-plane-cluster.md, the stop of a member).
// The node picks the voter: one whose log is up to date, if there is one,
// whatever else is true of that member. The whole step is bounded by bound
// (handoverBound). Each stop logs one coded line: handed over, skipped (this
// member does not lead, for instance after the upgrade's lead step handed
// the leadership away, or it has no other voter), or not handed over. Any
// failure leaves a plain stop: it returns no error, the stop goes on either
// way.
func handOverLeadership(self uint64, bound time.Duration, open func(context.Context) (leadershipNode, error), log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	began := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	notHanded := func(reason string, err error) {
		attrs := []any{"code", messages.ErrorClusterLeadershipNotHandedOver, "reason", reason, "member", self, "duration_ms", time.Since(began).Milliseconds()}
		if err != nil {
			attrs = append(attrs, "err", err)
		}
		log.Warn("database leadership not handed over", attrs...)
	}
	skipped := func(reason string, leader uint64) {
		attrs := []any{"code", messages.ErrorClusterLeadershipHandoverSkipped, "reason", reason, "member", self}
		if leader != 0 {
			attrs = append(attrs, "leader", leader)
		}
		log.Info("database leadership handover skipped", append(attrs, "duration_ms", time.Since(began).Milliseconds())...)
	}
	node, err := open(ctx)
	if err != nil {
		notHanded(handoverNodeUnreachable, err)
		return
	}
	defer func() { _ = node.Close() }()
	leader, err := node.Leader(ctx)
	if err != nil {
		notHanded(handoverNodeUnreachable, err)
		return
	}
	if leader != self {
		skipped(handoverNotLeader, leader)
		return
	}
	voters, err := node.OtherVoters(ctx)
	if err != nil {
		notHanded(handoverNodeUnreachable, err)
		return
	}
	if voters == 0 {
		// A single member, or one whose peers are not voters: there is
		// nobody to hand over to, and nobody waits for an election.
		skipped(handoverNoOtherVoter, 0)
		return
	}
	if err := node.TransferToAnyVoter(ctx); err != nil {
		reason := handoverRefused
		// The connection's deadline is the bound's, so its i/o timeout can
		// end the call a moment before ctx reports it.
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) || ctx.Err() != nil {
			reason = handoverTimedOut
		}
		notHanded(reason, err)
		return
	}
	// The node has stepped down. It learns who took over from that member's
	// first message, a moment later; a node that stepped down for another
	// reason in the meantime (it lost its majority) sees nobody take over.
	next, err := successor(ctx, node, self)
	if err != nil {
		notHanded(handoverNoSuccessor, err)
		return
	}
	log.Info("database leadership handed over", "code", messages.ErrorClusterLeadershipHandedOver, "member", self, "leader", next, "duration_ms", time.Since(began).Milliseconds())
}

// successor is the leader node sees once self no longer leads, looked for
// until ctx ends.
func successor(ctx context.Context, node leadershipNode, self uint64) (uint64, error) {
	ticker := time.NewTicker(handoverPoll)
	defer ticker.Stop()
	var last error
	for {
		next, err := node.Leader(ctx)
		if err == nil && next != 0 && next != self {
			return next, nil
		}
		if err != nil {
			last = err
		}
		select {
		case <-ctx.Done():
			return 0, errors.Join(errors.New("no other member was seen leading"), last, ctx.Err())
		case <-ticker.C:
		}
	}
}
