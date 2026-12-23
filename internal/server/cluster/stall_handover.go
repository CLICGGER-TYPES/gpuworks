package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// LeadershipHandoverInterval is the least time between two handovers of the
// database leadership a member starts on its own. Its own stalls (ADR 0125
// decision 9) and a data directory near full (ADR 0109 decision 7) share
// it: a member that handed over for one does not hand over again for the
// other within it.
const LeadershipHandoverInterval = 5 * time.Minute

const (
	// stallHandoverTimeout bounds one attempt: listing the voters, asking
	// them, checking who leads and the request to hand over. The node that
	// answers is this member's own stalled one, so it can take long.
	stallHandoverTimeout = 15 * time.Second
	// StallQuestionTimeout bounds the question to one member. The leader
	// usually has no connection open to a follower, so the question dials
	// one, and during the stall it is asked for, the lists both ends admit
	// from are older than the proof window: each end's admission may wait
	// its patience (1 s) for a grant before it admits from its list. The
	// bound covers both and the handshake.
	StallQuestionTimeout = 3 * time.Second
)

// leadershipHandovers spaces the handovers one member starts, whatever
// starts them, and lets one run at a time.
type leadershipHandovers struct {
	mu      sync.Mutex
	last    time.Time
	running bool
}

// processHandovers spaces the handovers of this server process.
var processHandovers = &leadershipHandovers{}

// begin claims the next handover at now. It fails while another runs, and
// within LeadershipHandoverInterval of the last one: then wait is how long
// is left of the interval.
func (h *leadershipHandovers) begin(now time.Time) (wait time.Duration, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.running {
		return 0, false
	}
	if !h.last.IsZero() {
		if left := h.last.Add(LeadershipHandoverInterval).Sub(now); left > 0 {
			return left, false
		}
	}
	h.running = true
	return 0, true
}

// end lets the next handover begin; handed says the database accepted this
// one, which starts the interval at now.
func (h *leadershipHandovers) end(now time.Time, handed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.running = false
	if handed {
		h.last = now
	}
}

// HandoverNode is the part of this member's database node a handover of the
// leadership uses.
type HandoverNode struct {
	// Self is this member's node id.
	Self uint64
	// Leads reports, without I/O, whether this member's database node currently
	// leads; nil falls back to querying Leader.
	Leads func() bool
	// Leader is the node that leads now.
	Leader func(context.Context) (uint64, error)
	// Voters are the voting members, this one included.
	Voters func(context.Context) ([]uint64, error)
	// Transfer asks the leader to hand the leadership to a member.
	Transfer func(context.Context, uint64) error
	// Changes is why this member leads; nil knows nothing.
	Changes *LeaderChanges
}

// HandoverNode is this database's node for a handover of the leadership.
func (d *Database) HandoverNode() HandoverNode {
	return HandoverNode{
		Self: d.ID,
		Leads: func() bool {
			return d.LocalLeadership().Leading
		},
		Leader: func(ctx context.Context) (uint64, error) {
			leader, err := d.Leader(ctx)
			return leader.ID, err
		},
		Voters: func(ctx context.Context) ([]uint64, error) {
			members, err := d.Members(ctx)
			if err != nil {
				return nil, err
			}
			var voters []uint64
			for _, m := range members {
				if m.Role == "voter" {
					voters = append(voters, m.ID)
				}
			}
			return voters, nil
		},
		Transfer: d.transfer,
		Changes:  &LeaderChanges{leadership: d.leadership},
	}
}

// PeerStalls is what another member answers about its own database: how long
// ago it last counted a stall past the election timeout, if it has since its
// server started, and whether its window is currently unobserved (during
// startup before its first countable interval, or during upgrade grace).
type PeerStalls struct {
	Since      time.Duration
	Stalled    bool
	Unobserved bool
}

// ErrStallsQuestionUnknown is a member's answer when its program does not
// know the stall question.
var ErrStallsQuestionUnknown = errors.New("the member does not know the stall question")

// stallHandover hands the database leadership over when this member, while it
// leads, stalls for longer than the election timeout (ADR 0125 decision 9):
// such a leader keeps its followers from electing another, and everything
// that commits through it waits. The target is a voting member whose own
// record is clean: it answered, at once, that it has not stalled past the
// election timeout within LeadershipHandoverInterval. Without one the
// leadership stays and the attempt is logged.
type stallHandover struct {
	node      HandoverNode
	ask       func(context.Context, uint64) (PeerStalls, error)
	handovers *leadershipHandovers
	now       func() time.Time
	log       func() *slog.Logger
	timeout   time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	// mu orders a record's attempt against the stop: none starts after it.
	mu      sync.Mutex
	stopped bool
	runs    sync.WaitGroup
}

// StartStallHandover has this server process's storage stall window hand
// its leader's stalls to a handover until ctx ends or the returned function
// is called; that function also waits for an attempt under way. ask puts the
// stall question to another member.
func StartStallHandover(ctx context.Context, node HandoverNode, ask func(context.Context, uint64) (PeerStalls, error), log func() *slog.Logger) (stop func()) {
	if log == nil {
		log = slog.Default
	}
	h := newStallHandover(ctx, node, ask, processHandovers, time.Now, log)
	unwatch := processStorageStalls.watchLeaderStalls(h.stalled)
	mon := newCPUStallMonitor(func(stall, timeout time.Duration, notifyLeader bool) bool {
		return processStorageStalls.observeProcessStall(stall, timeout, h.leadsNow(), notifyLeader)
	})
	h.runs.Go(func() { mon.run(h.ctx) })
	return func() {
		unwatch()
		h.stop()
	}
}

func (h *stallHandover) leadsNow() bool {
	if h.node.Leads != nil {
		return h.node.Leads()
	}
	if h.node.Leader == nil || h.node.Self == 0 {
		return false
	}
	qCtx, cancel := context.WithTimeout(h.ctx, StallQuestionTimeout)
	defer cancel()
	leader, err := h.node.Leader(qCtx)
	return err == nil && leader == h.node.Self
}

func newStallHandover(ctx context.Context, node HandoverNode, ask func(context.Context, uint64) (PeerStalls, error), handovers *leadershipHandovers, now func() time.Time, log func() *slog.Logger) *stallHandover {
	ctx, cancel := context.WithCancel(ctx)
	return &stallHandover{node: node, ask: ask, handovers: handovers, now: now, log: log, timeout: stallHandoverTimeout, ctx: ctx, cancel: cancel}
}

// stop ends the attempt under way and waits for it; no attempt starts
// after it.
func (h *stallHandover) stop() {
	h.mu.Lock()
	h.stopped = true
	h.mu.Unlock()
	h.cancel()
	h.runs.Wait()
}

// stalled starts an attempt for one record, unless one runs or the interval
// has not passed; it does not wait for it.
func (h *stallHandover) stalled(s StallPastElection) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped {
		return
	}
	wait, ok := h.handovers.begin(h.now())
	if !ok {
		if wait > 0 {
			h.log().Info("database leadership kept after a stall",
				append(h.kept(s, stallKeptRecently), "retry_after_ms", wait.Milliseconds())...)
		}
		return
	}
	h.runs.Go(func() {
		handed := h.attempt(h.ctx, s)
		h.handovers.end(h.now(), handed)
	})
}

// stallHandoverReason says why a member cannot take the leadership.
const (
	stallReasonStalled    = "stalled"
	stallReasonUnobserved = "unobserved"
	stallReasonNoAnswer   = "no_answer"
	stallReasonUnknown    = "question_unknown"
	stallReasonNotAsked   = "not_asked"
)

// attempt hands the leadership over for one record and reports whether the
// database accepted the request.
func (h *stallHandover) attempt(parent context.Context, s StallPastElection) bool {
	ctx, cancel := context.WithTimeout(parent, h.timeout)
	defer cancel()
	log := h.log()
	voters, err := h.node.Voters(ctx)
	if err != nil {
		log.Warn("database leadership kept after a stall", append(h.kept(s, stallKeptUnreachable), "err", err)...)
		return false
	}
	peers := slices.DeleteFunc(slices.Clone(voters), func(id uint64) bool { return id == h.node.Self })
	slices.Sort(peers)
	reasons := make([]string, len(peers))
	var wg sync.WaitGroup
	for i, id := range peers {
		wg.Go(func() { reasons[i] = h.judge(ctx, id) })
	}
	wg.Wait()
	target := uint64(0)
	judged := make([]string, 0, len(peers))
	for i, id := range peers {
		if reasons[i] == "" {
			if target == 0 {
				target = id
			}
			judged = append(judged, fmt.Sprintf("%d=clean", id))
			continue
		}
		judged = append(judged, fmt.Sprintf("%d=%s", id, reasons[i]))
	}
	members := strings.Join(judged, ",")
	if target == 0 {
		log.Warn("database leadership kept after a stall", append(h.kept(s, stallKeptNoCleanMember), "members", members)...)
		return false
	}
	// The leadership may have moved since the record: a request now would
	// move it off another member.
	leader, err := h.node.Leader(ctx)
	switch {
	case err != nil:
		log.Warn("database leadership kept after a stall", append(h.kept(s, stallKeptUnreachable), "members", members, "err", err)...)
		return false
	case leader != h.node.Self:
		log.Info("database leadership kept after a stall", append(h.kept(s, stallKeptNotLeader), "members", members, "leader", leader)...)
		return false
	}
	if err := h.node.handOver(ctx, target, stallNote(s)); err != nil {
		log.Warn("database leadership handover after a stall refused", append([]any{"code", messages.ErrorClusterLeadershipStallHandoverRefused,
			"member", h.node.Self, "target", target}, append(stallAttrs(s), "members", members, "err", err)...)...)
		return false
	}
	log.Warn("database leadership handed over after a stall", append([]any{"code", messages.ErrorClusterLeadershipHandedOverAfterStall,
		"member", h.node.Self, "leader", target}, append(stallAttrs(s), "members", members)...)...)
	return true
}

// judge asks one member about its stalls: "" when its record is clean,
// otherwise why it is not.
func (h *stallHandover) judge(ctx context.Context, id uint64) string {
	if ctx.Err() != nil {
		return stallReasonNotAsked
	}
	ask, cancel := context.WithTimeout(ctx, StallQuestionTimeout)
	defer cancel()
	answer, err := h.ask(ask, id)
	switch {
	case errors.Is(err, ErrStallsQuestionUnknown):
		return stallReasonUnknown
	case err != nil:
		return stallReasonNoAnswer
	case answer.Stalled && answer.Since < LeadershipHandoverInterval:
		return stallReasonStalled
	case answer.Unobserved:
		return stallReasonUnobserved
	}
	return ""
}

// Reasons of messages.ErrorClusterLeadershipKeptAfterStall.
const (
	stallKeptNoCleanMember = "no_clean_member"
	stallKeptRecently      = "handed_over_recently"
	stallKeptUnreachable   = "node_unreachable"
	stallKeptNotLeader     = "not_leader"
)

// kept is the start of a messages.ErrorClusterLeadershipKeptAfterStall line.
func (h *stallHandover) kept(s StallPastElection, reason string) []any {
	return append([]any{"code", messages.ErrorClusterLeadershipKeptAfterStall, "reason", reason, "member", h.node.Self}, stallAttrs(s)...)
}

func stallAttrs(s StallPastElection) []any {
	attrs := []any{"stall_ms", s.Stall().Milliseconds(), "log_write_max_ms", s.LogWrite.Milliseconds(),
		"loop_late_max_ms", s.LoopLate.Milliseconds(), "election_timeout_ms", s.ElectionTimeout.Milliseconds()}
	if s.ProcessStall > 0 {
		attrs = append(attrs, "process_stall_ms", s.ProcessStall.Milliseconds())
	}
	return attrs
}
