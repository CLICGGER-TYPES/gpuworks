package cluster

import (
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

// trackedLeadership is a tracker whose records feed a node leadership that
// starts knowing no leader at the fixed start of at.
func trackedLeadership(t *testing.T) (*roleTracker, *nodeLeadership) {
	t.Helper()
	tracker, _ := trackerFor(t)
	tracker.leadership = newNodeLeadership(start)
	return tracker, tracker.leadership
}

var start = time.Unix(1700000000, 0)

func ms(n int64) time.Time { return start.Add(time.Duration(n) * time.Millisecond) }

// The node's own records say when it lost and found a leader, and whether it
// stepped down for want of a majority (ADR 0109 decision 14).
func TestNodeLeaderFollowsTheRoleRecords(t *testing.T) {
	const hold = 2 * time.Second
	for _, tc := range []struct {
		name    string
		records []string
		// want is the state after the records; lostAt the first time from
		// the span's start at which that state is lost (zero: never within a
		// minute).
		want   NodeLeader
		lostAt time.Time
	}{
		{"a process just started knows no leader", nil,
			NodeLeader{Since: start}, ms(2001)},
		{"a follower that hears its leader knows one", []string{
			at(100) + " event=following leader=1 leader_address=a term=2"},
			NodeLeader{Known: true, Epoch: 1, LeaderID: 1, LeaderAddress: "a"}, time.Time{}},
		{"a leader that steps down for want of a majority is lost at once", []string{
			at(0) + " event=state old=FOLLOWER new=LEADER term=2 id=1 address=a",
			at(5000) + " event=step_down reason=no_majority_contact term=2 contacts=1 voters=3",
			at(5000) + " event=state old=LEADER new=FOLLOWER term=2 id=1 address=a"},
			NodeLeader{Since: ms(5000), NoMajority: true, Epoch: 2}, ms(5000)},
		{"a leader that steps down for a higher term waits the hold", []string{
			at(0) + " event=state old=FOLLOWER new=LEADER term=2 id=1 address=a",
			at(5000) + " event=step_down reason=higher_term was=LEADER term=2 new_term=3 from=2"},
			NodeLeader{Since: ms(5000), Epoch: 2}, ms(7001)},
		{"a follower that campaigns waits the hold from its campaign", []string{
			at(100) + " event=following leader=1 leader_address=a term=2",
			at(4000) + " event=election_start reason=election_timeout term=2 leader=1 since_leader_contact_ms=3000 timeout_ms=2400",
			at(6400) + " event=election_retry reason=no_majority_of_votes term=3 timeout_ms=2400"},
			NodeLeader{Since: ms(4000), Epoch: 2}, ms(6001)},
		{"entering candidate state starts the loss span even if election_start was dropped", []string{
			at(100) + " event=following leader=1 leader_address=a term=2",
			at(4000) + " event=state old=FOLLOWER new=CANDIDATE term=2 id=2 address=b"},
			NodeLeader{Since: ms(4000), Epoch: 2}, ms(6001)},
		{"election_retry starts the loss span even if election_start and state were dropped", []string{
			at(100) + " event=following leader=1 leader_address=a term=2",
			at(4000) + " event=election_retry reason=no_majority_of_votes term=3 timeout_ms=2400"},
			NodeLeader{Since: ms(4000), Epoch: 2}, ms(6001)},
		{"a campaign that is won ends it", []string{
			at(100) + " event=following leader=1 leader_address=a term=2",
			at(4000) + " event=election_start reason=election_timeout term=2 leader=1",
			at(4500) + " event=state old=CANDIDATE new=LEADER term=3 id=2 address=b"},
			NodeLeader{Known: true, Epoch: 3, IdentityEpoch: 1, LeaderID: 2, LeaderAddress: "b"}, time.Time{}},
		{"a won election alone ends it", []string{
			at(100) + " event=following leader=1 leader_address=a term=2",
			at(4000) + " event=election_start reason=election_timeout term=2 leader=1",
			at(4500) + " event=election_won term=3 votes=2 voters=3"},
			NodeLeader{Known: true, Epoch: 3}, time.Time{}},
		{"a vote for another starts it", []string{
			at(100) + " event=following leader=1 leader_address=a term=2",
			at(3000) + " event=vote_reply candidate=3 granted=1 reason=ok pre_vote=0 disrupt_leader=0 request_term=3 term=3"},
			NodeLeader{Since: ms(3000), Epoch: 2}, ms(5001)},
		{"a pre-vote does not", []string{
			at(100) + " event=following leader=1 leader_address=a term=2",
			at(3000) + " event=vote_reply candidate=3 granted=1 reason=ok pre_vote=1 disrupt_leader=0 request_term=3 term=2"},
			NodeLeader{Known: true, Epoch: 1, LeaderID: 1, LeaderAddress: "a"}, time.Time{}},
		{"the earliest loss of a span stands, and a later step-down still marks it", []string{
			at(100) + " event=following leader=1 leader_address=a term=2",
			at(3000) + " event=term_bump term=2 new_term=3 from=3",
			at(4000) + " event=step_down reason=no_majority_contact term=3"},
			NodeLeader{Since: ms(3000), NoMajority: true, Epoch: 2}, ms(3000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker, leadership := trackedLeadership(t)
			for _, record := range tc.records {
				tracker.record(record)
			}
			got := leadership.state()
			if got != tc.want {
				t.Fatalf("state %+v, want %+v", got, tc.want)
			}
			// Scanned from the start of the span the records left.
			from := start
			if !got.Known {
				from = got.Since
			}
			var lostAt time.Time
			for now := from; now.Before(start.Add(time.Minute)); now = now.Add(time.Millisecond) {
				if got.Lost(now, hold) {
					lostAt = now
					break
				}
			}
			if !lostAt.Equal(tc.lostAt) {
				t.Fatalf("lost from %v, want %v", lostAt.Sub(start), tc.lostAt.Sub(start))
			}
		})
	}
}

// The local query stands in for records the process dropped; a record of
// the node's own outranks an answer to a query that began before it.
func TestNodeLeaderQueryAnswers(t *testing.T) {
	t.Run("a leader in the answer ends a span that began before the query", func(t *testing.T) {
		l := newNodeLeadership(start)
		l.answered(ms(100), true, true, true)
		if got := l.state(); !got.Known {
			t.Fatalf("state %+v", got)
		}
	})
	t.Run("an answer to a query begun before the loss does not end it", func(t *testing.T) {
		l := newNodeLeadership(start)
		l.found(ms(10))
		l.lost(ms(500), true)
		l.answered(ms(400), true, true, true)
		if got := l.state(); got.Known || !got.NoMajority {
			t.Fatalf("state %+v", got)
		}
	})
	t.Run("a voter's node that names no leader starts a span at the query", func(t *testing.T) {
		l := newNodeLeadership(start)
		l.found(ms(10))
		l.answered(ms(1000), false, true, true)
		if got := l.state(); got.Known || got.Since != ms(1000) || got.NoMajority {
			t.Fatalf("state %+v", got)
		}
		// A later answer without a leader keeps the span's start.
		l.answered(ms(1500), false, true, true)
		if got := l.state(); got.Since != ms(1000) {
			t.Fatalf("state %+v", got)
		}
	})
	t.Run("an answer to a query begun before the node found its leader does not start one", func(t *testing.T) {
		l := newNodeLeadership(start)
		l.found(ms(1000))
		l.answered(ms(900), false, true, true)
		if got := l.state(); !got.Known {
			t.Fatalf("state %+v", got)
		}
	})
	t.Run("a non-voter is never lost", func(t *testing.T) {
		l := newNodeLeadership(start)
		l.answered(ms(100), false, false, true)
		got := l.state()
		if !got.NonVoter || got.Known || got.Lost(start.Add(time.Hour), time.Second) {
			t.Fatalf("state %+v", got)
		}
		// Promoted to a voter, the same span counts.
		l.answered(ms(200), false, true, true)
		if got := l.state(); got.NonVoter || !got.Lost(start.Add(time.Hour), time.Second) {
			t.Fatalf("state %+v", got)
		}
	})
	t.Run("a query that could not read the role keeps the last one", func(t *testing.T) {
		l := newNodeLeadership(start)
		l.answered(ms(100), false, false, true)
		l.answered(ms(200), false, false, false)
		if got := l.state(); !got.NonVoter {
			t.Fatalf("state %+v", got)
		}
	})
	t.Run("a database without a node always knows a leader", func(t *testing.T) {
		var l *nodeLeadership
		l.lost(start, true)
		l.answered(start, false, true, true)
		if got := l.state(); !got.Known || got.Lost(start.Add(time.Hour), 0) {
			t.Fatalf("state %+v", got)
		}
		if got := (*Database)(nil).NodeLeader(); !got.Known {
			t.Fatalf("state %+v", got)
		}
	})
}

// The hold is one election timeout and never under 2 s (ADR 0109 decision 14).
func TestNodeLeaderHoldPerTier(t *testing.T) {
	for tier, want := range map[storagetier.Tier]time.Duration{
		storagetier.Standard:    2 * time.Second,
		storagetier.SlowStorage: 2 * time.Second,
		"slow-storage@160ms":    2400 * time.Millisecond,
		"slow-storage@200ms":    3 * time.Second,
	} {
		parsed, err := storagetier.Parse(string(tier))
		if err != nil {
			t.Fatal(err)
		}
		if got := NodeLeaderHold(parsed); got != want {
			t.Errorf("%s: hold %s, want %s", tier, got, want)
		}
	}
}

// LocalLeadership tracks whether this member's own database node currently
// leads and counts every leadership loss from role records and periodic local
// queries, so a lose-and-regain still advances LossSeq (ADR 0110 decision
// 12.6, GWKS-1012).
func TestLocalLeadershipFollowsRoleRecordsAndLocalQueries(t *testing.T) {
	t.Run("role records advance LossSeq on loss and keep it advanced on regain", func(t *testing.T) {
		tracker, leadership := trackedLeadership(t)
		if got := leadership.localState(); got != (LocalLeadership{}) {
			t.Fatalf("initial localState = %+v, want zero", got)
		}
		tracker.record(at(100) + " event=state old=FOLLOWER new=LEADER term=2 id=1 address=a")
		led := leadership.localState()
		if !led.Known || !led.Leading || led.LossSeq != 0 {
			t.Fatalf("after becoming leader: %+v", led)
		}
		// Stepping down for a higher term or losing majority advances LossSeq.
		tracker.record(at(200) + " event=step_down reason=higher_term was=LEADER term=2 new_term=3 from=2")
		tracker.record(at(201) + " event=state old=LEADER new=FOLLOWER term=3 id=1 address=a")
		tracker.record(at(205) + " event=following leader=2 leader_address=b term=3")
		lost := leadership.localState()
		if !lost.Known || lost.Leading || lost.LossSeq <= led.LossSeq {
			t.Fatalf("after losing leadership: %+v (was %+v)", lost, led)
		}
		// Regaining leadership restores Leading=true but keeps LossSeq > led.LossSeq.
		tracker.record(at(500) + " event=election_won term=4 votes=2 voters=3")
		tracker.record(at(501) + " event=state old=CANDIDATE new=LEADER term=4 id=1 address=a")
		regained := leadership.localState()
		if !regained.Known || !regained.Leading || regained.LossSeq != lost.LossSeq {
			t.Fatalf("after regaining leadership: %+v (lost was %+v)", regained, lost)
		}
		// A term change without an intervening loss record still advances LossSeq.
		tracker.record(at(900) + " event=state old=CANDIDATE new=LEADER term=5 id=1 address=a")
		jumped := leadership.localState()
		if !jumped.Leading || jumped.LossSeq <= regained.LossSeq {
			t.Fatalf("after term jump without loss record: %+v (was %+v)", jumped, regained)
		}
		// A dropped loss followed by following another leader advances LossSeq.
		tracker.record(at(1000) + " event=following leader=3 leader_address=c term=6")
		followed := leadership.localState()
		if followed.Leading || followed.LossSeq <= jumped.LossSeq {
			t.Fatalf("after following another leader: %+v (was %+v)", followed, jumped)
		}
	})

	t.Run("local query answers respect role record timestamps", func(t *testing.T) {
		l := newNodeLeadership(start)
		// First query reports self leading before any role record.
		l.answeredSelf(ms(100), true)
		if got := l.localState(); !got.Known || !got.Leading || got.LossSeq != 0 {
			t.Fatalf("after first self query: %+v", got)
		}
		// A stale query begun before selfLedAt returning not-self is ignored.
		l.answeredSelf(ms(50), false)
		if got := l.localState(); !got.Leading || got.LossSeq != 0 {
			t.Fatalf("stale not-self query overruled self: %+v", got)
		}
		// A fresh query begun after selfLedAt returning not-self records a loss.
		l.answeredSelf(ms(200), false)
		lost := l.localState()
		if !lost.Known || lost.Leading || lost.LossSeq != 1 {
			t.Fatalf("fresh not-self query: %+v", lost)
		}
		// A stale query begun before selfLostAt returning self is ignored.
		l.answeredSelf(ms(150), true)
		if got := l.localState(); got.Leading || got.LossSeq != 1 {
			t.Fatalf("stale self query overruled loss: %+v", got)
		}
		// A fresh query begun after selfLostAt returning self restores Leading,
		// keeping LossSeq advanced.
		l.answeredSelf(ms(300), true)
		if got := l.localState(); !got.Known || !got.Leading || got.LossSeq != 1 {
			t.Fatalf("fresh self query after loss: %+v", got)
		}
	})

	t.Run("clearing selfTerm on loss prevents a spurious LossSeq bump when answeredSelf precedes foundSelf", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			lose func(*nodeLeadership)
		}{
			{"lost", func(l *nodeLeadership) { l.lost(ms(200), false) }},
			{"foundOther", func(l *nodeLeadership) { l.foundOther(ms(200)) }},
			{"answeredSelf false", func(l *nodeLeadership) { l.answeredSelf(ms(200), false) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				l := newNodeLeadership(start)
				l.foundSelf(ms(100), "2")
				tc.lose(l)
				if got := l.localState(); got.Leading || got.LossSeq != 1 {
					t.Fatalf("after loss: %+v, want Leading=false LossSeq=1", got)
				}
				// Local query observes this member leading in the new term before
				// the role record for term 4 arrives.
				l.answeredSelf(ms(300), true)
				if got := l.localState(); !got.Leading || got.LossSeq != 1 {
					t.Fatalf("after answeredSelf(true): %+v, want Leading=true LossSeq=1", got)
				}
				l.foundSelf(ms(299), "4")
				if got := l.localState(); !got.Leading || got.LossSeq != 1 {
					t.Fatalf("after foundSelf(term 4): %+v, want Leading=true LossSeq=1 (no spurious second bump)", got)
				}
			})
		}
	})

	t.Run("a database without a node reports unknown local leadership", func(t *testing.T) {
		var l *nodeLeadership
		l.foundSelf(start, "1")
		l.foundOther(start)
		l.answeredSelf(start, false)
		if got := l.localState(); got != (LocalLeadership{}) {
			t.Fatalf("nil nodeLeadership = %+v, want zero", got)
		}
		if got := (*Database)(nil).LocalLeadership(); got != (LocalLeadership{}) {
			t.Fatalf("nil Database.LocalLeadership = %+v, want zero", got)
		}
	})
}

// NodeLeader.Epoch advances on every leadership edge (ADR 0147 decision 10.2),
// while NodeLeader.IdentityEpoch advances ONLY when the leader genuinely moves
// from one member to another, never on same-leader observation jitter (ADR 0147
// decision 10.3, GWKS-927).
func TestNodeLeaderEpochAndIdentityEpoch(t *testing.T) {
	t.Run("same-leader jitter advances Epoch without advancing IdentityEpoch", func(t *testing.T) {
		tracker, l := trackedLeadership(t)
		var observerCalls int
		l.addIdentityObserver(func(uint64, string, uint64) { observerCalls++ })

		tracker.record(at(10) + " event=state old=UNAVAILABLE new=FOLLOWER term=1 id=2 address=127.0.0.1:9002")
		tracker.record(at(20) + " event=following leader=1 leader_address=127.0.0.1:9001 term=1")
		st := l.state()
		if !st.Known || st.LeaderID != 1 || st.LeaderAddress != "127.0.0.1:9001" {
			t.Fatalf("first leader state = %+v", st)
		}
		if st.IdentityEpoch != 0 || observerCalls != 0 {
			t.Fatalf("first leader bumped IdentityEpoch=%d observers=%d, want 0", st.IdentityEpoch, observerCalls)
		}
		epoch1 := st.Epoch

		// Lose leader temporarily and return to the same leader (observation jitter).
		_, ch := l.epochWatch()
		tracker.record(at(100) + " event=election_start reason=timeout term=2")
		select {
		case <-ch:
		default:
			t.Fatal("epochWatch channel was not closed on leader loss")
		}
		st = l.state()
		if st.Known || st.Epoch <= epoch1 || st.IdentityEpoch != 0 {
			t.Fatalf("after loss state = %+v, want Known=false Epoch>%d IdentityEpoch=0", st, epoch1)
		}
		epoch2 := st.Epoch

		_, ch2 := l.epochWatch()
		tracker.record(at(150) + " event=following leader=1 leader_address=127.0.0.1:9001 term=2")
		select {
		case <-ch2:
		default:
			t.Fatal("epochWatch channel was not closed on leader regain")
		}
		st = l.state()
		if !st.Known || st.LeaderID != 1 || st.Epoch <= epoch2 || st.IdentityEpoch != 0 || observerCalls != 0 {
			t.Fatalf("same-leader regain = %+v observers=%d, want Epoch>%d IdentityEpoch=0 observers=0", st, observerCalls, epoch2)
		}
	})

	t.Run("genuine leader change advances IdentityEpoch and fires observers", func(t *testing.T) {
		tracker, l := trackedLeadership(t)
		var observedID uint64
		var observedAddr string
		var observedEpoch uint64
		l.addIdentityObserver(func(id uint64, addr string, ep uint64) {
			observedID, observedAddr, observedEpoch = id, addr, ep
		})

		tracker.record(at(10) + " event=state old=UNAVAILABLE new=FOLLOWER term=1 id=2 address=127.0.0.1:9002")
		tracker.record(at(20) + " event=following leader=1 leader_address=127.0.0.1:9001 term=1")
		tracker.record(at(100) + " event=election_start reason=timeout term=2")
		tracker.record(at(140) + " event=election_won term=2 votes=2 voters=3")
		tracker.record(at(141) + " event=state old=CANDIDATE new=LEADER term=2 id=2 address=127.0.0.1:9002")

		st := l.state()
		if !st.Known || st.LeaderID != 2 || st.LeaderAddress != "127.0.0.1:9002" {
			t.Fatalf("after election_won state = %+v", st)
		}
		if st.IdentityEpoch != 1 || observedID != 2 || observedAddr != "127.0.0.1:9002" || observedEpoch != 1 {
			t.Fatalf("identity observer = (%d, %q, %d) state.IdentityEpoch=%d, want (2, 127.0.0.1:9002, 1)", observedID, observedAddr, observedEpoch, st.IdentityEpoch)
		}
	})

	t.Run("local query observing a different leader after a dropped role record advances IdentityEpoch", func(t *testing.T) {
		l := newNodeLeadership(start)
		var observed []uint64
		l.addIdentityObserver(func(id uint64, _ string, _ uint64) { observed = append(observed, id) })

		l.foundOtherIdentity(ms(20), 1, "127.0.0.1:9001")
		// Stale query begun before foundAt is ignored.
		l.answeredLeader(ms(10), 3, "127.0.0.1:9003", true, true)
		if got := l.state(); got.IdentityEpoch != 0 || got.LeaderID != 1 {
			t.Fatalf("stale query moved leader: %+v", got)
		}
		// Fresh query begun after foundAt observing leader 3 advances IdentityEpoch.
		l.answeredLeader(ms(50), 3, "127.0.0.1:9003", true, true)
		if got := l.state(); got.IdentityEpoch != 1 || got.LeaderID != 3 || got.LeaderAddress != "127.0.0.1:9003" || len(observed) != 1 || observed[0] != 3 {
			t.Fatalf("fresh query leader change = %+v observed=%v", got, observed)
		}
	})

	t.Run("address-only leader change clears previous lastLeaderID", func(t *testing.T) {
		l := newNodeLeadership(start)
		l.foundOtherIdentity(ms(10), 1, "127.0.0.1:9001")
		// Address-only change to another host (id=0): must advance IdentityEpoch
		// and clear lastLeaderID so returning to id=1 later is not mistaken for same-leader.
		l.foundOtherIdentity(ms(20), 0, "127.0.0.1:9002")
		if got := l.state(); got.IdentityEpoch != 1 || got.LeaderID != 0 || got.LeaderAddress != "127.0.0.1:9002" {
			t.Fatalf("after address-only change = %+v", got)
		}
		l.foundOtherIdentity(ms(30), 1, "127.0.0.1:9001")
		if got := l.state(); got.IdentityEpoch != 2 || got.LeaderID != 1 || got.LeaderAddress != "127.0.0.1:9001" {
			t.Fatalf("returning to old leader after address-only change = %+v, want IdentityEpoch=2", got)
		}
	})
}
