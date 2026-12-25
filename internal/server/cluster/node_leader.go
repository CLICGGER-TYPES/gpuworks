package cluster

import (
	"slices"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

// NodeLeader is what this member's own database node says about its leader
// (ADR 0109 decision 14, ADR 0147 decisions 10.2 and 10.3): since when it has
// had none, whether that began with its stepping down for want of a majority's
// contact, and the leadership/identity edges used by the SQL client. A member
// answers readyz from it without asking anything.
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
	// Epoch advances on every leadership edge (a leader found, lost, or
	// changed). Waiting leader searches wake on it (ADR 0147 decision 10.2).
	Epoch uint64
	// IdentityEpoch advances only when the observed leader identity truly
	// changes from one member to another, never on same-leader observation
	// jitter. Connections pointing at the previous leader close only on it
	// (ADR 0147 decision 10.3).
	IdentityEpoch uint64
	// LeaderID and LeaderAddress identify the currently known leader when
	// Known is true (zero/empty when unknown).
	LeaderID      uint64
	LeaderAddress string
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

	// selfID and selfAddr identify this member's own database node.
	selfID   uint64
	selfAddr string
	// leaderID and leaderAddr identify the currently known leader (zero/empty
	// while unknown); lastLeaderID and lastLeaderAddr persist across unknown
	// spans so same-leader observation jitter (A -> unknown -> A) does not
	// advance identityEpoch.
	leaderID       uint64
	leaderAddr     string
	lastLeaderID   uint64
	lastLeaderAddr string
	epoch          uint64
	identityEpoch  uint64
	epochCh        chan struct{}
	queryWakeCh    chan struct{}
	onIdentity     []func(leaderID uint64, leaderAddr string, identityEpoch uint64)
	// changes is why this member leads (leader_change.go).
	changes leaderChanges
}

func newNodeLeadership(started time.Time) *nodeLeadership {
	return &nodeLeadership{
		since:       started,
		epochCh:     make(chan struct{}),
		queryWakeCh: make(chan struct{}, 1),
	}
}

// requestLeaderQuery nudges the local node-leader poller to query the helper
// promptly (e.g. after voluntary leadership transfer or step-down) instead of
// waiting for the next periodic poll interval (GWKS-931).
func (l *nodeLeadership) requestLeaderQuery() {
	if l == nil || l.queryWakeCh == nil {
		return
	}
	select {
	case l.queryWakeCh <- struct{}{}:
	default:
	}
}

// setSelf records this member's own database ID and address.
func (l *nodeLeadership) setSelf(id uint64, addr string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	if id != 0 {
		l.selfID = id
	}
	if addr != "" {
		l.selfAddr = addr
	}
	if l.selfLeads && l.since.IsZero() {
		if l.leaderID == 0 && l.selfID != 0 {
			l.leaderID = l.selfID
		}
		if l.leaderAddr == "" && l.selfAddr != "" {
			l.leaderAddr = l.selfAddr
		}
		if l.lastLeaderID == 0 && l.selfID != 0 {
			l.lastLeaderID = l.selfID
		}
		if l.lastLeaderAddr == "" && l.selfAddr != "" {
			l.lastLeaderAddr = l.selfAddr
		}
	}
	l.mu.Unlock()
}

func (l *nodeLeadership) advanceEpochLocked() {
	l.epoch++
	if l.epochCh != nil {
		close(l.epochCh)
		l.epochCh = make(chan struct{})
	}
}

func (l *nodeLeadership) noteLeaderIdentityLocked(id uint64, addr string) (changed bool, observers []func(uint64, string, uint64), newEpoch uint64) {
	if id == 0 && addr == "" {
		return false, nil, l.identityEpoch
	}
	if addr == "" && id != 0 {
		switch id {
		case l.selfID:
			addr = l.selfAddr
		case l.lastLeaderID:
			addr = l.lastLeaderAddr
		}
	}
	switch {
	case id != 0 && l.lastLeaderID != 0:
		changed = id != l.lastLeaderID
	case addr != "" && l.lastLeaderAddr != "":
		changed = addr != l.lastLeaderAddr
	}
	l.leaderID = id
	l.leaderAddr = addr
	if changed {
		// Never retain the old leader's ID or address when the identity moved
		// to a different member (including an address-only leader change).
		l.lastLeaderID = id
		l.lastLeaderAddr = addr
		l.identityEpoch++
		return true, slices.Clone(l.onIdentity), l.identityEpoch
	}
	if id != 0 {
		l.lastLeaderID = id
	}
	if addr != "" {
		l.lastLeaderAddr = addr
	}
	return false, nil, l.identityEpoch
}

func notifyIdentityObservers(observers []func(uint64, string, uint64), id uint64, addr string, epoch uint64) {
	for _, fn := range observers {
		fn(id, addr, epoch)
	}
}

// addIdentityObserver registers fn to be invoked whenever IdentityEpoch
// advances because the observed leader changed to a different member.
func (l *nodeLeadership) addIdentityObserver(fn func(leaderID uint64, leaderAddr string, identityEpoch uint64)) {
	if l == nil || fn == nil {
		return
	}
	l.mu.Lock()
	l.onIdentity = append(l.onIdentity, fn)
	l.mu.Unlock()
}

// stateAndWatch atomically returns the current NodeLeader snapshot and a
// channel closed on the next Epoch advance under a single lock, preventing
// lost wakeups across rapid lost -> found transitions.
func (l *nodeLeadership) stateAndWatch() (NodeLeader, <-chan struct{}) {
	if l == nil {
		return NodeLeader{Known: true}, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.epochCh == nil {
		l.epochCh = make(chan struct{})
	}
	return l.stateLocked(), l.epochCh
}

// epochWatch returns the current Epoch and a channel closed on the next Epoch
// advance. Returns (0, nil) for a nil nodeLeadership.
func (l *nodeLeadership) epochWatch() (uint64, <-chan struct{}) {
	st, ch := l.stateAndWatch()
	return st.Epoch, ch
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
	wasKnown := l.since.IsZero()
	l.selfLeads = false
	l.selfKnown = true
	l.selfTerm = ""
	l.lossSeq++
	l.leaderID = 0
	l.leaderAddr = ""
	if at.After(l.selfLostAt) {
		l.selfLostAt = at
	}
	if wasKnown {
		l.since = at
		l.noMajority = noMajority
		l.advanceEpochLocked()
		return
	}
	l.noMajority = l.noMajority || noMajority
}

func (l *nodeLeadership) foundLocked(at time.Time) bool {
	wasUnknown := !l.since.IsZero()
	l.since, l.noMajority = time.Time{}, false
	if at.After(l.foundAt) {
		l.foundAt = at
	}
	return wasUnknown
}

// found records that the node knew a leader at at.
func (l *nodeLeadership) found(at time.Time) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.foundLocked(at) {
		l.advanceEpochLocked()
	}
}

// foundSelf records that this member's own database node became leader at at
// in term (empty when unknown).
func (l *nodeLeadership) foundSelf(at time.Time, term string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	id, addr := l.selfID, l.selfAddr
	l.mu.Unlock()
	l.foundSelfIdentity(at, term, id, addr)
}

// foundSelfIdentity records that this member's own database node became leader
// at at in term with its identity (id, addr).
func (l *nodeLeadership) foundSelfIdentity(at time.Time, term string, id uint64, addr string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	if id != 0 {
		l.selfID = id
	} else {
		id = l.selfID
	}
	if addr != "" {
		l.selfAddr = addr
	} else {
		addr = l.selfAddr
	}
	wasUnknown := l.foundLocked(at)
	termChanged := l.selfLeads && term != "" && l.selfTerm != "" && term != l.selfTerm
	if termChanged {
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
	idChanged, observers, newEpoch := l.noteLeaderIdentityLocked(id, addr)
	finalAddr := l.leaderAddr
	if wasUnknown || termChanged || idChanged {
		l.advanceEpochLocked()
	}
	l.mu.Unlock()
	if idChanged {
		notifyIdentityObservers(observers, id, finalAddr, newEpoch)
	}
}

// foundOther records that this member's own database node follows another
// leader at at.
func (l *nodeLeadership) foundOther(at time.Time) {
	l.foundOtherIdentity(at, 0, "")
}

// foundOtherIdentity records that this member's own database node follows
// leader (id, addr) at at.
func (l *nodeLeadership) foundOtherIdentity(at time.Time, id uint64, addr string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	wasUnknown := l.foundLocked(at)
	wasSelf := l.selfLeads
	if l.selfLeads || !l.selfKnown {
		l.lossSeq++
	}
	l.selfLeads = false
	l.selfKnown = true
	l.selfTerm = ""
	if at.After(l.selfLostAt) {
		l.selfLostAt = at
	}
	idChanged, observers, newEpoch := l.noteLeaderIdentityLocked(id, addr)
	finalAddr := l.leaderAddr
	if wasUnknown || wasSelf || idChanged {
		l.advanceEpochLocked()
	}
	l.mu.Unlock()
	if idChanged {
		notifyIdentityObservers(observers, id, finalAddr, newEpoch)
	}
}

// answered applies one local query that began at began. A node that names a
// leader ends a span that began before the query; a voter's node that names
// none starts a span at began when no record has, unless a record found a
// leader after the query began. voter reports the node's role as the same
// query read it; known is false when the query could not read it.
func (l *nodeLeadership) answered(began time.Time, leader bool, voter, known bool) {
	var id uint64
	if leader {
		// Legacy caller without identity; keep leader=true semantics without
		// synthesizing a member ID.
		l.answeredNoIdentity(began, true, voter, known)
		return
	}
	l.answeredLeader(began, id, "", voter, known)
}

func (l *nodeLeadership) answeredNoIdentity(began time.Time, leader bool, voter, known bool) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if known {
		l.voter, l.voterKnown = voter, true
	}
	if leader && !l.since.IsZero() && began.After(l.since) {
		l.since, l.noMajority = time.Time{}, false
		l.foundAt = began
		l.advanceEpochLocked()
	}
}

// answeredLeader applies one local query that began at began and returned
// leader (leaderID, leaderAddr) — zero/empty when no leader is known.
func (l *nodeLeadership) answeredLeader(began time.Time, leaderID uint64, leaderAddr string, voter, known bool) {
	if l == nil {
		return
	}
	var idChanged bool
	var observers []func(uint64, string, uint64)
	var newEpoch uint64
	var finalAddr string

	l.mu.Lock()
	if known {
		l.voter, l.voterKnown = voter, true
	}
	switch {
	case leaderID != 0:
		if !l.since.IsZero() && began.After(l.since) {
			l.since, l.noMajority = time.Time{}, false
			l.foundAt = began
			idChanged, observers, newEpoch = l.noteLeaderIdentityLocked(leaderID, leaderAddr)
			finalAddr = l.leaderAddr
			l.advanceEpochLocked()
		} else if l.since.IsZero() && began.After(l.foundAt) {
			if leaderID != l.leaderID || (l.leaderAddr == "" && leaderAddr != "") {
				l.foundAt = began
				idChanged, observers, newEpoch = l.noteLeaderIdentityLocked(leaderID, leaderAddr)
				finalAddr = l.leaderAddr
				if idChanged {
					l.advanceEpochLocked()
				}
			}
		}
	case known && voter && l.since.IsZero() && began.After(l.foundAt):
		// A dropped record of a campaign or a step-down: the span starts
		// no earlier than this query. A step-down's reason is not visible
		// to a query, so it counts as an ordinary span.
		l.since = began
		l.leaderID = 0
		l.leaderAddr = ""
		l.advanceEpochLocked()
	}
	l.mu.Unlock()
	if idChanged {
		notifyIdentityObservers(observers, leaderID, finalAddr, newEpoch)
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
			l.learnedLeading(began)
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
	return l.stateLocked()
}

func (l *nodeLeadership) stateLocked() NodeLeader {
	return NodeLeader{
		Known:         l.since.IsZero(),
		Since:         l.since,
		NoMajority:    l.noMajority,
		NonVoter:      l.voterKnown && !l.voter,
		Epoch:         l.epoch,
		IdentityEpoch: l.identityEpoch,
		LeaderID:      l.leaderID,
		LeaderAddress: l.leaderAddr,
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
