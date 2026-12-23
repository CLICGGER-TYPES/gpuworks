package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Why the leadership moved to this member (ADR 0120 decision 8). A member
// that gives the leadership up knows why; the one that takes it knows only
// that it was asked to, or that it heard nothing. So the one giving it up
// sends the others a note before it asks for the transfer, and the new
// leader answers from that note and its own role records. The note goes
// ahead of the change: the new leader waits for nobody, and the old one may
// be gone. A note that does not arrive, from an older program for instance,
// leaves the reason unknown; nothing is guessed.

const (
	// HandoverNoteName is the member route's question (/_member/ask/) a
	// handover note is delivered as; the answer is empty.
	HandoverNoteName = "leadership_handover"
	// noteWait bounds the delivery of one note.
	noteWait = time.Second
	// noteHold is how long a transfer waits for the note sent ahead of it.
	// A stalled leader keeps its followers from electing another and every
	// commit waits on it, so it is well below the election timeout.
	noteHold = 200 * time.Millisecond
)

// errLeadershipMoved is a handover given up because this member stopped
// leading while it told the target: the transfer would move the leadership
// off another member.
var errLeadershipMoved = errors.New("this member no longer leads")

// handoverNote is what a member that gives the leadership up says about it,
// on the wire and in memory. Term is the Raft term it led, which ties the
// note to one change.
type handoverNote struct {
	Member            uint64 `json:"member"`
	Term              uint64 `json:"term"`
	Code              string `json:"code"`
	Stall             string `json:"stall,omitempty"`
	StallMS           int64  `json:"stall_ms,omitempty"`
	ElectionTimeoutMS int64  `json:"election_timeout_ms,omitempty"`
	AvailableBytes    int64  `json:"available_bytes,omitempty"`
	RequiredBytes     int64  `json:"required_bytes,omitempty"`
}

func stallNote(s StallPastElection) handoverNote {
	note := handoverNote{Code: messages.ErrorClusterLeadershipHandedOverAfterStall, Stall: messages.LeaderStallLogWrite,
		StallMS: s.Stall().Milliseconds(), ElectionTimeoutMS: s.ElectionTimeout.Milliseconds()}
	switch s.Stall() {
	case s.LogWrite:
	case s.LoopLate:
		note.Stall = messages.LeaderStallLoopLate
	default:
		note.Stall = messages.LeaderStallProcess
	}
	return note
}

func storageNote(h StorageHeadroom) handoverNote {
	return handoverNote{Code: messages.ErrorClusterLeadershipHandedOverForStorage, AvailableBytes: h.AvailableBytes, RequiredBytes: h.RequiredBytes}
}

// leaderCampaign is why this member started the election it may win, from
// its database process' election_start record.
type leaderCampaign struct {
	requested       bool   // the leader from asked it to take over
	from            uint64 // the leader it was asked by, or heard nothing from
	silent, timeout int64  // how long it heard nothing and its limit, ms
}

// campaignOf reads an election_start record. A later record of the same
// campaign that names no leader says less than the first one, which stands.
func campaignOf(fields []roleField, last leaderCampaign) leaderCampaign {
	number := func(key string) int64 {
		n, _ := strconv.ParseInt(roleValue(fields, key), 10, 64)
		return n
	}
	switch roleValue(fields, "reason") {
	case "transfer_requested":
		return leaderCampaign{requested: true, from: parseRoleMemberID(roleValue(fields, "from"))}
	case "election_timeout":
		if leader := parseRoleMemberID(roleValue(fields, "leader")); leader != 0 {
			return leaderCampaign{from: leader, silent: number("since_leader_contact_ms"), timeout: number("timeout_ms")}
		}
	}
	return last
}

// leaderTakeover is one change that made this member the leader.
type leaderTakeover struct {
	at       time.Time
	self     uint64
	selfAddr string
	// from led before; fromTerm is the term this member followed it in, 0
	// when it did not.
	from     uint64
	fromAddr string
	fromTerm uint64
	campaign leaderCampaign
	// askedAt is when this member itself had asked for the leadership, zero
	// when it had not.
	askedAt time.Time
}

// leaderChanges is what a member keeps to answer for its latest takeover:
// one takeover and one note, whatever happens. It belongs to the database
// node, like the leadership it describes, and not to a leadership term of
// the server, which can begin again under the same leadership.
type leaderChanges struct {
	mu sync.Mutex
	// ledBefore says this member has known a leader since its database
	// process started: a leadership after that is a change.
	ledBefore bool
	taken     *leaderTakeover
	note      handoverNote
	noteAt    time.Time
	askedAt   time.Time
	// stopping says the server is stopping as it was asked to: every term
	// this member leads from then on ends with that stop.
	stopping bool
	tell     func(ctx context.Context, member uint64, note []byte) error
	// telling counts the notes on their way; none starts once closed is set.
	telling sync.WaitGroup
	closed  bool
}

// recordLeader notes a new leadership from the role records: took is this
// member's takeover, nil when another member leads.
func (l *nodeLeadership) recordLeader(took *leaderTakeover) {
	if l == nil {
		return
	}
	if l.changes.record(took) {
		// Won while stopping: the note sent as the stop began, if any, was
		// about another term.
		l.announce(0, handoverNote{Code: messages.ErrorClusterLeadershipHandedOver})
	}
}

// record keeps took and reports whether this member now leads a term that
// ends with its stop.
func (c *leaderChanges) record(took *leaderTakeover) (stopping bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	first := !c.ledBefore
	c.ledBefore = true
	if took == nil {
		return false
	}
	if took.at.Sub(c.askedAt) <= roleReasonFresh {
		took.askedAt = c.askedAt
	}
	c.askedAt = time.Time{}
	c.taken = took
	if first {
		c.taken = nil
	}
	return c.stopping
}

// learnedLeading notes a leadership only a query showed, its records lost:
// nothing is known of it but that it began. l.mu is held.
func (l *nodeLeadership) learnedLeading(at time.Time) {
	c := &l.changes
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ledBefore {
		c.taken = &leaderTakeover{at: at, self: l.selfID, selfAddr: l.selfAddr}
	}
}

// matches reports whether the note is the word of the leader t took over
// from, about the term that ended with it.
func (n handoverNote) matches(t *leaderTakeover) bool {
	return n.Term != 0 && n.Term == t.fromTerm && n.Member == t.from && t.campaign.from == t.from
}

// current is the change that made this member the leader; false when it is
// the first leader since its database process started, or never led.
func (c *leaderChanges) current() (messages.LeaderChange, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.taken
	if t == nil {
		return messages.LeaderChange{}, false
	}
	out := messages.LeaderChange{Code: messages.LeaderChangeUnknown, At: t.at}
	out.From, out.To = memberNames(t)
	noted := c.note.matches(t)
	switch {
	case t.from != 0 && t.from == t.self:
		out.Code = messages.LeaderChangeRegained
	case noted && c.note.Code == messages.ErrorClusterLeadershipHandedOver:
		// A stop is announced as it begins and the leadership ends at its
		// end, by a transfer or, when that fails, by the silence after it.
		out.Code = c.note.Code
	case t.campaign.requested && noted && t.at.Sub(c.noteAt) <= roleReasonFresh && c.note.known() && c.noteAt.After(t.askedAt):
		// A note older than this member's own request is about a transfer
		// that was refused.
		out.Code = c.note.Code
		out.Stall, out.StallMS, out.ElectionTimeoutMS = c.note.Stall, c.note.StallMS, c.note.ElectionTimeoutMS
		out.AvailableBytes, out.RequiredBytes = c.note.AvailableBytes, c.note.RequiredBytes
	case t.campaign.requested && !t.askedAt.IsZero():
		out.Code = messages.LeaderChangeOnRequest
	case !t.campaign.requested && t.campaign.silent > 0 && t.campaign.timeout > 0:
		out.Code = messages.LeaderChangeSilentLeader
		out.SilentMS, out.ElectionTimeoutMS = t.campaign.silent, t.campaign.timeout
	}
	return out, true
}

// known reports whether this program knows the note's code; a newer one may
// send another.
func (n handoverNote) known() bool {
	switch n.Code {
	case messages.ErrorClusterLeadershipHandedOverAfterStall:
		return n.StallMS > 0 && n.ElectionTimeoutMS > 0 &&
			(n.Stall == messages.LeaderStallLogWrite || n.Stall == messages.LeaderStallLoopLate || n.Stall == messages.LeaderStallProcess)
	case messages.ErrorClusterLeadershipHandedOverForStorage:
		return n.RequiredBytes > 0
	}
	return n.Code == messages.LeaderChangeOnRequest
}

// memberNames names both members by host, by full address when they share
// the host, and by id without an address.
func memberNames(t *leaderTakeover) (from, to string) {
	name := func(addr string, id uint64, full bool) string {
		if host, _, err := net.SplitHostPort(addr); err == nil && !full {
			return host
		}
		if addr != "" {
			return addr
		}
		if id == 0 {
			return ""
		}
		return strconv.FormatUint(id, 10)
	}
	from, to = name(t.fromAddr, t.from, false), name(t.selfAddr, t.self, false)
	if from == to && t.from != t.self {
		from, to = name(t.fromAddr, t.from, true), name(t.selfAddr, t.self, true)
	}
	return from, to
}

// announce tells target (0: every other member) why this member gives up the
// leadership of the term it leads now. It does not wait: the returned channel
// closes once the note is delivered or given up, within noteWait. A failure
// costs the reason only.
func (l *nodeLeadership) announce(target uint64, note handoverNote) <-chan struct{} {
	done := make(chan struct{})
	if l == nil {
		close(done)
		return done
	}
	l.mu.Lock()
	leads := l.selfLeads
	note.Member, note.Term = l.selfID, parseRoleMemberID(l.selfTerm)
	l.mu.Unlock()
	c := &l.changes
	c.mu.Lock()
	defer c.mu.Unlock()
	tell := c.tell
	if tell == nil || !leads || c.closed || note.Member == 0 || note.Term == 0 {
		close(done)
		return done
	}
	c.telling.Go(func() {
		defer close(done)
		raw, err := json.Marshal(note)
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), noteWait)
			defer cancel()
			err = tell(ctx, target, raw)
		}
		if err != nil {
			slog.Info("reason of a leadership handover not delivered", "code", note.Code, "target", target, "err", err)
		}
	})
	return done
}

// announceAhead announces a transfer about to be asked for. It waits for the
// note for noteHold at most; the delivery goes on beside the transfer, and a
// note that arrives after the change still explains it.
func (l *nodeLeadership) announceAhead(ctx context.Context, target uint64, note handoverNote) {
	hold := time.NewTimer(noteHold)
	defer hold.Stop()
	select {
	case <-l.announce(target, note):
	case <-hold.C:
	case <-ctx.Done():
	}
}

// requested notes a transfer to target that an upgrade or a membership
// change asks for: the member that asks for itself remembers it, a leader
// that sends the leadership away tells the target.
func (l *nodeLeadership) requested(ctx context.Context, self, target uint64) {
	if l == nil {
		return
	}
	if self != 0 && target == self {
		l.changes.mu.Lock()
		l.changes.askedAt = time.Now()
		l.changes.mu.Unlock()
		return
	}
	l.announceAhead(ctx, target, handoverNote{Code: messages.LeaderChangeOnRequest})
}

// awaitAnnounced returns once every note is delivered or given up; no note
// is sent after it.
func (l *nodeLeadership) awaitAnnounced() {
	if l != nil {
		l.changes.mu.Lock()
		l.changes.closed = true
		l.changes.mu.Unlock()
		l.changes.telling.Wait()
	}
}

// LeaderChanges answers why this member leads and exchanges the notes that
// say so. The zero value and nil know nothing and tell nobody.
type LeaderChanges struct {
	leadership *nodeLeadership
	// testTracker writes the records of NewLeaderChangesForTest.
	testTracker *roleTracker
}

func (c *LeaderChanges) node() *nodeLeadership {
	if c == nil {
		return nil
	}
	return c.leadership
}

// NewLeaderChangesForTest is what a member keeps after its database process
// wrote records, each a role record without its line prefix.
func NewLeaderChangesForTest(records ...string) *LeaderChanges {
	c := &LeaderChanges{leadership: newNodeLeadership(time.Now())}
	c.testTracker = newRoleTracker(func() *slog.Logger { return slog.New(slog.DiscardHandler) })
	c.testTracker.leadership = c.leadership
	c.RecordForTest(records...)
	return c
}

// RecordForTest has the database process write more records.
func (c *LeaderChanges) RecordForTest(records ...string) {
	for _, record := range records {
		c.testTracker.record(record)
	}
}

// Current is the change that made this member the leader. It asks nobody.
// Whether the member still leads is the caller's to know.
func (c *LeaderChanges) Current() (messages.LeaderChange, bool) {
	l := c.node()
	if l == nil {
		return messages.LeaderChange{}, false
	}
	return l.changes.current()
}

// TellThrough sets how a note reaches a member, or every other member when
// member is 0.
func (c *LeaderChanges) TellThrough(tell func(ctx context.Context, member uint64, note []byte) error) {
	if l := c.node(); l != nil {
		l.changes.mu.Lock()
		l.changes.tell = tell
		l.changes.mu.Unlock()
	}
}

// Noted takes the note another member sent. The latest term's stands, and
// the later one of a term.
func (c *LeaderChanges) Noted(raw []byte) error {
	var note handoverNote
	if err := json.Unmarshal(raw, &note); err != nil {
		return err
	}
	if note.Member == 0 || note.Term == 0 || note.Code == "" {
		return errors.New("a handover note names its member, term and code")
	}
	if l := c.node(); l != nil {
		l.changes.mu.Lock()
		defer l.changes.mu.Unlock()
		if note.Term >= l.changes.note.Term {
			l.changes.note, l.changes.noteAt = note, time.Now()
		}
	}
	return nil
}

// AnnounceStop tells the other members that this one is stopping as it was
// asked to: now when it leads, and whenever it wins the leadership during its
// stop. It does not wait: the database's Close does, before it hands the
// leadership over. A server that stops on its own failure does not call it.
func (c *LeaderChanges) AnnounceStop() {
	if l := c.node(); l != nil {
		l.changes.mu.Lock()
		l.changes.stopping = true
		l.changes.mu.Unlock()
		l.announce(0, handoverNote{Code: messages.ErrorClusterLeadershipHandedOver})
	}
}

// handOver tells target why and asks for the transfer to it. The note never
// holds the transfer back for longer than noteHold.
func (n HandoverNode) handOver(ctx context.Context, target uint64, note handoverNote) error {
	n.Changes.node().announceAhead(ctx, target, note)
	if n.Leads != nil && !n.Leads() {
		return errLeadershipMoved
	}
	return n.Transfer(ctx, target)
}
