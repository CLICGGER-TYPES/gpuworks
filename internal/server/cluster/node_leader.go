package cluster

import (
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

// NodeLeader is what this member's own database node says about its leader
// (ADR 0109 decision 14): since when it has had none, and whether that began
// with its stepping down for want of a majority's contact. A member answers
// readyz from it without asking anything.
type NodeLeader struct {
	// Known is false while the node knows no leader.
	Known bool
	// Since is when the node stopped knowing one; zero while it knows one.
	Since time.Time
	// NoMajority says the span began, or came to include, a step-down for
	// lack of a majority's contact.
	NoMajority bool
	// NonVoter says the node's own configuration names it a stand-by or a
	// spare: it never campaigns or leads, and the node answers such a member
	// no leader whatever it follows.
	NonVoter bool
}

// LocalLeadership is what this member's own database node says about whether
// it leads right now, and how many times it has stopped leading (or changed
// leadership terms) since the database process started (ADR 0110 decision
// 12.6, GWKS-1012). It is a pure in-memory read from the node's role records
// and periodic local queries.
type LocalLeadership struct {
	// Known is true once a role record or local query has reported whether
	// this member's own database node leads.
	Known bool
	// Leading is true while this member's own database node believes itself
	// to be the leader.
	Leading bool
	// LossSeq increments whenever this member's own database node stops
	// leading (step-down, state leaving LEADER, higher term, election,
	// voting for another, following another leader, a new leader term after
	// a dropped loss record, or a fresh local query reporting another or no
	// leader). A caller that noted LossSeq before a lose-and-regain still
	// sees it changed.
	LossSeq uint64
}

// nodeLeadership keeps a NodeLeader from two producers: the node's role
// records, which say when it lost and found a leader, and a periodic local
// query of the node, which stands in for records the database process
// dropped. A record is the node's own account and its time is when the
// event happened; a query answer counts only when it began after the last
// record it would overrule.
type nodeLeadership struct {
	mu sync.Mutex
	// since is when the node stopped knowing a leader; zero while it knows
	// one. It starts at the process start: a node knows no leader then.
	since      time.Time
	noMajority bool
	// foundAt is when a record or a query last found a leader.
	foundAt time.Time
	// voter is what the last query read of the node's own role; known is
	// false until a query has read it.
	voter, voterKnown bool

	// selfLeads tracks whether this member's own database node currently
	// leads (LocalLeadership).
	selfLeads  bool
	selfKnown  bool
	selfLedAt  time.Time
	selfLostAt time.Time
	selfTerm   string
	lossSeq    uint64
}

func newNodeLeadership(started time.Time) *nodeLeadership {
	return &nodeLeadership{since: started}
}

// lost records that the node stopped knowing a leader at at. The earliest
// time of a span stands; a step-down for lack of a majority marks it
// whenever it comes.
func (l *nodeLeadership) lost(at time.Time, noMajority bool) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.selfLeads = false
	l.selfKnown = true
	l.selfTerm = ""
	l.lossSeq++
	if at.After(l.selfLostAt) {
		l.selfLostAt = at
	}
	if l.since.IsZero() {
		l.since = at
		l.noMajority = noMajority
		return
	}
	l.noMajority = l.noMajority || noMajority
}

func (l *nodeLeadership) foundLocked(at time.Time) {
	l.since, l.noMajority = time.Time{}, false
	if at.After(l.foundAt) {
		l.foundAt = at
	}
}

// found records that the node knew a leader at at.
func (l *nodeLeadership) found(at time.Time) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.foundLocked(at)
}

// foundSelf records that this member's own database node became leader at at
// in term (empty when unknown).
func (l *nodeLeadership) foundSelf(at time.Time, term string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.foundLocked(at)
	if l.selfLeads && term != "" && l.selfTerm != "" && term != l.selfTerm {
		// A new Raft term without an intervening loss record means
		// leadership changed hands while a role record was dropped.
		l.lossSeq++
	}
	l.selfLeads = true
	l.selfKnown = true
	if term != "" {
		l.selfTerm = term
	}
	if at.After(l.selfLedAt) {
		l.selfLedAt = at
	}
}

// foundOther records that this member's own database node follows another
// leader at at.
func (l *nodeLeadership) foundOther(at time.Time) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.foundLocked(at)
	if l.selfLeads || !l.selfKnown {
		l.lossSeq++
	}
	l.selfLeads = false
	l.selfKnown = true
	l.selfTerm = ""
	if at.After(l.selfLostAt) {
		l.selfLostAt = at
	}
}

// answered applies one local query that began at began. A node that names a
// leader ends a span that began before the query; a voter's node that names
// none starts a span at began when no record has, unless a record found a
// leader after the query began. voter reports the node's role as the same
// query read it; known is false when the query could not read it.
func (l *nodeLeadership) answered(began time.Time, leader bool, voter, known bool) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if known {
		l.voter, l.voterKnown = voter, true
	}
	switch {
	case leader:
		if !l.since.IsZero() && began.After(l.since) {
			l.since, l.noMajority = time.Time{}, false
			l.foundAt = began
		}
	case known && voter && l.since.IsZero() && began.After(l.foundAt):
		// A dropped record of a campaign or a step-down: the span starts
		// no earlier than this query. A step-down's reason is not visible
		// to a query, so it counts as an ordinary span.
		l.since = began
	}
}

// answeredSelf applies whether the local query that began at began named
// this member itself as the database leader. A query answer counts only when
// it began after the last role record it would overrule.
func (l *nodeLeadership) answeredSelf(began time.Time, selfLeader bool) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if selfLeader {
		if !l.selfKnown || (!l.selfLeads && began.After(l.selfLostAt)) {
			l.selfLeads = true
			l.selfKnown = true
		}
		if l.selfLeads && began.After(l.selfLedAt) {
			l.selfLedAt = began
		}
		return
	}
	if !l.selfKnown || (l.selfLeads && began.After(l.selfLedAt)) {
		l.lossSeq++
		l.selfLeads = false
		l.selfKnown = true
		l.selfTerm = ""
	}
	if !l.selfLeads && began.After(l.selfLostAt) {
		l.selfLostAt = began
	}
}

// state is the current NodeLeader.
func (l *nodeLeadership) state() NodeLeader {
	if l == nil {
		return NodeLeader{Known: true}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return NodeLeader{
		Known:      l.since.IsZero(),
		Since:      l.since,
		NoMajority: l.noMajority,
		NonVoter:   l.voterKnown && !l.voter,
	}
}

// localState is the current LocalLeadership.
func (l *nodeLeadership) localState() LocalLeadership {
	if l == nil {
		return LocalLeadership{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return LocalLeadership{
		Known:   l.selfKnown,
		Leading: l.selfLeads,
		LossSeq: l.lossSeq,
	}
}

// NodeLeaderHold is how long a member's node may know no leader before its
// readyz answers 503 (ADR 0109 decision 14): one election timeout of the
// tier, and no less than 2 s, so that an election that succeeds in one round
// does not take the member out of the entry.
func NodeLeaderHold(tier storagetier.Tier) time.Duration {
	return max(tier.ElectionTimeout(), 2*time.Second)
}

// Lost reports whether a member should answer readyz 503 no_known_leader at
// now: its node stepped down for want of a majority and knows no leader
// since, or has known none for longer than hold. A node that is not a voter
// never campaigns or leads, so it is never lost.
func (n NodeLeader) Lost(now time.Time, hold time.Duration) bool {
	if n.Known || n.NonVoter {
		return false
	}
	return n.NoMajority || now.Sub(n.Since) > hold
}
