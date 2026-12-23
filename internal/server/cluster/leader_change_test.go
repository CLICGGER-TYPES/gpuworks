package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// changeMember is one member as the change of leader sees it: the tracker of
// its database process' role records, and what it keeps from them.
type changeMember struct {
	id      uint64
	tracker *roleTracker
	changes *LeaderChanges
	// down members take no note, as one that stopped; old ones answer the
	// route's 404, as a program that does not know the note.
	down, old bool
}

// changeCluster is three members whose notes reach each other as the member
// route delivers them: the raw note, or an error.
type changeCluster struct {
	t       *testing.T
	base    time.Time
	members map[uint64]*changeMember
}

func changeAddr(id uint64) string { return fmt.Sprintf("192.0.2.%d:9443", id) }

func newChangeCluster(t *testing.T) *changeCluster {
	t.Helper()
	c := &changeCluster{t: t, base: time.Now(), members: map[uint64]*changeMember{}}
	for id := uint64(1); id <= 3; id++ {
		tracker := newRoleTracker(func() *slog.Logger { return slog.New(slog.DiscardHandler) })
		tracker.leadership = newNodeLeadership(c.base)
		m := &changeMember{id: id, tracker: tracker, changes: &LeaderChanges{leadership: tracker.leadership}}
		c.members[id] = m
		m.changes.TellThrough(func(_ context.Context, member uint64, note []byte) error {
			var errs []error
			for peer, to := range c.members {
				switch {
				case peer == id || (member != 0 && member != peer):
				case to.down:
					errs = append(errs, errors.New("connection refused"))
				case to.old:
					errs = append(errs, errors.New("no answerer for module"))
				default:
					errs = append(errs, to.changes.Noted(note))
				}
			}
			return errors.Join(errs...)
		})
		c.record(id, 0, "event=state old=UNAVAILABLE new=FOLLOWER term=1 id=%d address=%s", id, changeAddr(id))
	}
	return c
}

func (c *changeCluster) record(id uint64, ms int64, format string, args ...any) {
	c.members[id].tracker.record(fmt.Sprintf("at=%d ", c.base.Add(time.Duration(ms)*time.Millisecond).UnixNano()) + fmt.Sprintf(format, args...))
}

// follow has member id follow leader in term.
func (c *changeCluster) follow(id, leader, term uint64, ms int64) {
	c.record(id, ms, "event=following leader=%d leader_address=%s term=%d", leader, changeAddr(leader), term)
}

// win has member id lead from term on.
func (c *changeCluster) win(id, term uint64, ms int64) {
	c.record(id, ms, "event=election_won term=%d votes=2 voters=3", term)
	c.record(id, ms, "event=state old=CANDIDATE new=LEADER term=%d id=%d address=%s", term, id, changeAddr(id))
}

func (c *changeCluster) stepDown(id, by, term uint64, ms int64) {
	c.record(id, ms, "event=step_down reason=higher_term was=LEADER term=%d new_term=%d from=%d", term, term+1, by)
	c.record(id, ms, "event=state old=LEADER new=FOLLOWER term=%d id=%d address=%s", term+1, id, changeAddr(id))
}

// transfer moves the leadership from one member to another as the database
// does on request.
func (c *changeCluster) transfer(from, to, term uint64, ms int64) {
	c.record(from, ms, "event=transfer_start to=%d", to)
	c.record(to, ms+5, "event=election_start reason=transfer_requested term=%d from=%d", term, from)
	c.stepDown(from, to, term, ms+8)
	c.win(to, term+1, ms+10)
	for id := range c.members {
		if id != to {
			c.follow(id, to, term+1, ms+12)
		}
	}
}

// timeout has member id elect itself after silence from leader.
func (c *changeCluster) timeout(id, leader, term uint64, ms int64) {
	c.record(id, ms, "event=election_start reason=election_timeout term=%d leader=%d since_leader_contact_ms=1630 timeout_ms=1500", term, leader)
	c.win(id, term+1, ms+20)
}

// led has member 1 lead term 5 and the others follow it.
func (c *changeCluster) led() {
	c.win(1, 5, 100)
	c.follow(2, 1, 5, 110)
	c.follow(3, 1, 5, 110)
}

func (c *changeCluster) node(id uint64, transfer func(context.Context, uint64) error) HandoverNode {
	m := c.members[id]
	return HandoverNode{Self: id, Changes: m.changes, Transfer: transfer,
		Leads:  func() bool { return m.tracker.leadership.localState().Leading },
		Leader: func(context.Context) (uint64, error) { return m.tracker.leadership.state().LeaderID, nil },
		Voters: func(context.Context) ([]uint64, error) { return []uint64{1, 2, 3}, nil }}
}

// delivered waits for the notes on their way.
func (c *changeCluster) delivered() {
	for _, m := range c.members {
		m.tracker.leadership.changes.telling.Wait()
	}
}

func (c *changeCluster) want(id uint64, code string, params map[string]any, notice bool) {
	c.t.Helper()
	c.delivered()
	got, ok := c.members[id].changes.Current()
	if !ok || got.Code != code || got.Notice() != notice || !reflect.DeepEqual(got.Params(), params) {
		c.t.Fatalf("member %d: change %s %v notice=%v ok=%v, want %s %v notice=%v", id, got.Code, got.Params(), got.Notice(), ok, code, params, notice)
	}
	if got.At.Before(c.base) || got.Fallback() == "" {
		c.t.Fatalf("change at %v, text %q", got.At, got.Fallback())
	}
}

func (c *changeCluster) wantUnknown(id uint64) {
	c.t.Helper()
	c.want(id, messages.LeaderChangeUnknown, map[string]any{"from": "192.0.2.1", "to": changeHost(id)}, true)
}

// database is member id's database node, whose leader 1 grants a transfer.
func (c *changeCluster) database(id uint64) *Database {
	return &Database{ID: id, leadership: c.members[id].tracker.leadership,
		transfer: func(_ context.Context, to uint64) error { c.transfer(1, to, 5, 1000); return nil }}
}

func changeHost(id uint64) string { return fmt.Sprintf("192.0.2.%d", id) }

// The first leader a member sees since its database process started is no
// change: a cluster that starts, or a member that is alone.
func TestLeaderChangeIsNothingForAFirstTerm(t *testing.T) {
	c := newChangeCluster(t)
	c.timeout(1, 0, 4, 100)
	if got, ok := c.members[1].changes.Current(); ok {
		t.Fatalf("a first term is a change: %+v", got)
	}
	c.follow(2, 1, 5, 110)
	if got, ok := c.members[2].changes.Current(); ok {
		t.Fatalf("a follower answers a change: %+v", got)
	}
	var none *LeaderChanges
	none.AnnounceStop()
	none.TellThrough(nil)
	if _, ok := none.Current(); ok {
		t.Fatal("a store without a cluster node answers a change")
	}
}

// A leader that hands over after its own stall tells the member it chose
// first, through the handover that runs in production.
func TestLeaderChangeAfterAStallSaysWhatStalled(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stall StallPastElection
		kind  string
		ms    int64
	}{
		{"log write", StallPastElection{LogWrite: 2400 * time.Millisecond, LoopLate: 1600 * time.Millisecond, ElectionTimeout: 1500 * time.Millisecond}, messages.LeaderStallLogWrite, 2400},
		{"main loop", StallPastElection{LogWrite: 20 * time.Millisecond, LoopLate: 1900 * time.Millisecond, ElectionTimeout: 1500 * time.Millisecond}, messages.LeaderStallLoopLate, 1900},
		{"server process", StallPastElection{ProcessStall: 3 * time.Second, ElectionTimeout: 1500 * time.Millisecond}, messages.LeaderStallProcess, 3000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newChangeCluster(t)
			c.led()
			node := c.node(1, func(_ context.Context, to uint64) error { c.transfer(1, to, 5, 1000); return nil })
			h, _, logs := newTestHandover(t, node, func(context.Context, uint64) (PeerStalls, error) { return PeerStalls{}, nil })
			if !h.attempt(t.Context(), tc.stall) {
				t.Fatalf("no handover: %s", logs)
			}
			c.want(2, messages.ErrorClusterLeadershipHandedOverAfterStall, map[string]any{"from": "192.0.2.1", "to": "192.0.2.2",
				"stall": tc.kind, "stall_ms": tc.ms, "election_timeout_ms": int64(1500)}, true)
		})
	}
}

func TestLeaderChangeForStorage(t *testing.T) {
	c := newChangeCluster(t)
	c.led()
	node := c.node(1, func(_ context.Context, to uint64) error { c.transfer(1, to, 5, 1000); return nil })
	if err := node.handOver(t.Context(), 3, storageNote(headroomAt(HeadroomCritical, 50))); err != nil {
		t.Fatal(err)
	}
	c.want(3, messages.ErrorClusterLeadershipHandedOverForStorage, map[string]any{"from": "192.0.2.1", "to": "192.0.2.3",
		"available_bytes": int64(50 << 20), "required_bytes": int64(144 << 20)}, true)
}

// A planned change is known as one and raises no notice: a stop, whichever
// member the database picks and even when its transfer fails, and a
// transfer an upgrade or a membership change asks for.
func TestLeaderChangePlanned(t *testing.T) {
	stopped := func(c *changeCluster) {
		c.led()
		c.members[1].changes.AnnounceStop()
		c.delivered()
	}
	t.Run("stop, long drain", func(t *testing.T) {
		c := newChangeCluster(t)
		stopped(c)
		c.transfer(1, 3, 5, 90_000)
		c.want(3, messages.ErrorClusterLeadershipHandedOver, map[string]any{"from": "192.0.2.1", "to": "192.0.2.3"}, false)
	})
	t.Run("stop without a transfer", func(t *testing.T) {
		c := newChangeCluster(t)
		stopped(c)
		c.timeout(2, 1, 5, 3000)
		c.want(2, messages.ErrorClusterLeadershipHandedOver, map[string]any{"from": "192.0.2.1", "to": "192.0.2.2"}, false)
	})
	t.Run("a follower's stop says nothing", func(t *testing.T) {
		c := newChangeCluster(t)
		c.led()
		c.members[3].changes.AnnounceStop()
		c.timeout(2, 1, 5, 3000)
		c.want(2, messages.LeaderChangeSilentLeader, map[string]any{"from": "192.0.2.1", "to": "192.0.2.2", "silent_ms": int64(1630), "election_timeout_ms": int64(1500)}, true)
	})
	t.Run("a follower that wins the leadership during its stop", func(t *testing.T) {
		c := newChangeCluster(t)
		c.led()
		c.members[2].changes.AnnounceStop()
		node := c.node(1, func(_ context.Context, to uint64) error { c.transfer(1, to, 5, 1000); return nil })
		if err := node.handOver(t.Context(), 2, stallNote(leaderStall)); err != nil {
			t.Fatal(err)
		}
		c.delivered()
		c.transfer(2, 3, 6, 40_000)
		c.want(3, messages.ErrorClusterLeadershipHandedOver, map[string]any{"from": "192.0.2.2", "to": "192.0.2.3"}, false)
	})
	t.Run("a leader that loses the leadership and wins it back during its stop", func(t *testing.T) {
		c := newChangeCluster(t)
		stopped(c)
		c.transfer(1, 2, 5, 1000)
		c.transfer(2, 1, 6, 5000)
		c.delivered()
		c.transfer(1, 3, 7, 40_000)
		c.want(3, messages.ErrorClusterLeadershipHandedOver, map[string]any{"from": "192.0.2.1", "to": "192.0.2.3"}, false)
	})
	want := map[string]any{"from": "192.0.2.1", "to": "192.0.2.2"}
	t.Run("the leader is asked to send it away", func(t *testing.T) {
		c := newChangeCluster(t)
		c.led()
		if err := c.database(1).MembershipNode().Transfer(t.Context(), 2); err != nil {
			t.Fatal(err)
		}
		c.want(2, messages.LeaderChangeOnRequest, want, false)
	})
	t.Run("a member asks for it, from a leader that knows no notes", func(t *testing.T) {
		c := newChangeCluster(t)
		c.led()
		c.members[1].changes.TellThrough(nil)
		if err := c.database(2).Transfer(t.Context(), 2); err != nil {
			t.Fatal(err)
		}
		c.want(2, messages.LeaderChangeOnRequest, want, false)
	})
}

// A member that heard nothing from its leader knows that itself, whether the
// leader is down or only unreachable, and keeps the first record's numbers
// through the rounds that follow.
func TestLeaderChangeAfterSilence(t *testing.T) {
	c := newChangeCluster(t)
	c.led()
	c.members[1].down = true
	c.record(2, 3000, "event=election_start reason=election_timeout term=5 leader=1 since_leader_contact_ms=1630 timeout_ms=1500")
	c.record(2, 4600, "event=election_retry reason=no_majority_of_votes term=6 timeout_ms=1580")
	c.record(2, 6300, "event=election_start reason=election_timeout term=6 leader=0 since_leader_contact_ms=4900 timeout_ms=1510")
	c.win(2, 7, 6400)
	c.want(2, messages.LeaderChangeSilentLeader, map[string]any{"from": "192.0.2.1", "to": "192.0.2.2", "silent_ms": int64(1630), "election_timeout_ms": int64(1500)}, true)
}

// Without the leader's word the reason stays unknown: an older program, a
// note that did not arrive, one from another term, one long past, a code
// this program does not know, and records the database process dropped.
func TestLeaderChangeUnknownIsNotGuessed(t *testing.T) {
	note := func(n handoverNote) []byte {
		raw, err := json.Marshal(n)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	stall := stallNote(leaderStall)
	stall.Member, stall.Term = 1, 5
	for _, tc := range []struct {
		name string
		do   func(c *changeCluster)
	}{
		{"an older leader sends no note", func(c *changeCluster) { c.transfer(1, 2, 5, 1000) }},
		{"the note did not arrive", func(c *changeCluster) {
			c.members[2].old = true
			node := c.node(1, func(_ context.Context, to uint64) error { c.transfer(1, to, 5, 1000); return nil })
			if err := node.handOver(t.Context(), 2, stallNote(leaderStall)); err != nil {
				t.Fatalf("a note that fails must not stop the handover: %v", err)
			}
		}},
		{"a note of an earlier term", func(c *changeCluster) {
			n := stall
			n.Term = 4
			_ = c.members[2].changes.Noted(note(n))
			c.transfer(1, 2, 5, 1000)
		}},
		{"a note of another member", func(c *changeCluster) {
			n := stall
			n.Member = 3
			_ = c.members[2].changes.Noted(note(n))
			c.transfer(1, 2, 5, 1000)
		}},
		{"a note long past", func(c *changeCluster) {
			_ = c.members[2].changes.Noted(note(stall))
			c.transfer(1, 2, 5, 60_000)
		}},
		{"a newer program's code", func(c *changeCluster) {
			n := stall
			n.Code = "CLUSTER_LEADERSHIP_HANDED_OVER_LATER"
			_ = c.members[2].changes.Noted(note(n))
			c.transfer(1, 2, 5, 1000)
		}},
		{"the campaign's record was dropped", func(c *changeCluster) {
			_ = c.members[2].changes.Noted(note(stall))
			c.win(2, 6, 1000)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newChangeCluster(t)
			c.led()
			tc.do(c)
			c.wantUnknown(2)
		})
	}
	t.Run("only a query showed the leadership", func(t *testing.T) {
		c := newChangeCluster(t)
		c.led()
		c.members[2].tracker.leadership.answeredSelf(c.base.Add(time.Minute), true)
		c.want(2, messages.LeaderChangeUnknown, map[string]any{"to": "192.0.2.2"}, true)
	})
}

// A stall whose transfer failed is not the reason of a later election.
func TestLeaderChangeFailedHandoverIsNotTheReasonOfALaterElection(t *testing.T) {
	c := newChangeCluster(t)
	c.led()
	refused := errors.New("refused")
	if err := c.node(1, func(context.Context, uint64) error { return refused }).handOver(t.Context(), 2, stallNote(leaderStall)); !errors.Is(err, refused) {
		t.Fatal(err)
	}
	c.timeout(2, 1, 5, 5000)
	c.want(2, messages.LeaderChangeSilentLeader, map[string]any{"from": "192.0.2.1", "to": "192.0.2.2", "silent_ms": int64(1630), "election_timeout_ms": int64(1500)}, true)
}

// Nor is it the reason of a transfer the target asks for itself afterwards;
// a note newer than the request is.
func TestLeaderChangeRequestAndNoteTheLaterOneStands(t *testing.T) {
	refused := errors.New("refused")
	stallTo2 := func(c *changeCluster, transfer func(context.Context, uint64) error) error {
		defer c.delivered()
		return c.node(1, transfer).handOver(t.Context(), 2, stallNote(leaderStall))
	}
	t.Run("refused handover, then a request", func(t *testing.T) {
		c := newChangeCluster(t)
		c.led()
		if err := stallTo2(c, func(context.Context, uint64) error { return refused }); !errors.Is(err, refused) {
			t.Fatal(err)
		}
		if err := c.database(2).Transfer(t.Context(), 2); err != nil {
			t.Fatal(err)
		}
		c.want(2, messages.LeaderChangeOnRequest, map[string]any{"from": "192.0.2.1", "to": "192.0.2.2"}, false)
	})
	t.Run("refused request, then a handover", func(t *testing.T) {
		c := newChangeCluster(t)
		c.led()
		db := c.database(2)
		db.transfer = func(context.Context, uint64) error { return refused }
		if err := db.Transfer(t.Context(), 2); !errors.Is(err, refused) {
			t.Fatal(err)
		}
		if err := stallTo2(c, func(_ context.Context, to uint64) error { c.transfer(1, to, 5, 1000); return nil }); err != nil {
			t.Fatal(err)
		}
		c.want(2, messages.ErrorClusterLeadershipHandedOverAfterStall, map[string]any{"from": "192.0.2.1", "to": "192.0.2.2",
			"stall": messages.LeaderStallLogWrite, "stall_ms": int64(3000), "election_timeout_ms": int64(2400)}, true)
	})
}

// A target that takes the note slowly, or never, does not hold the transfer
// back: the stalled leader still leads until it. A note that arrives after
// the change explains it all the same.
func TestHandOverDoesNotWaitForASlowNote(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answers time.Duration // 0: never
	}{{"never", 0}, {"after the change", 700 * time.Millisecond}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newChangeCluster(t)
				c.led()
				var gaveUp time.Duration
				began := time.Now()
				c.members[1].changes.TellThrough(func(ctx context.Context, _ uint64, note []byte) error {
					if tc.answers > 0 {
						time.Sleep(tc.answers)
						return c.members[2].changes.Noted(note)
					}
					<-ctx.Done()
					gaveUp = time.Since(began)
					return ctx.Err()
				})
				asked := time.Duration(-1)
				err := c.node(1, func(ctx context.Context, to uint64) error {
					asked = time.Since(began)
					c.transfer(1, to, 5, 200)
					return ctx.Err()
				}).handOver(t.Context(), 2, stallNote(leaderStall))
				if err != nil || asked != noteHold {
					t.Fatalf("transfer asked for after %v, want %v; err = %v", asked, noteHold, err)
				}
				if tc.answers == 0 {
					c.wantUnknown(2)
					if gaveUp != noteWait {
						t.Fatalf("the note was given up after %v, want %v", gaveUp, noteWait)
					}
					return
				}
				c.want(2, messages.ErrorClusterLeadershipHandedOverAfterStall, map[string]any{"from": "192.0.2.1", "to": "192.0.2.2",
					"stall": messages.LeaderStallLogWrite, "stall_ms": int64(3000), "election_timeout_ms": int64(2400)}, true)
			})
		})
	}
}

// Close waits for a note on its way, and none starts after it.
func TestNoNoteIsSentOnceTheDatabaseCloses(t *testing.T) {
	c := newChangeCluster(t)
	c.led()
	sent := 0
	c.members[1].changes.TellThrough(func(context.Context, uint64, []byte) error {
		time.Sleep(20 * time.Millisecond)
		sent++
		return nil
	})
	c.members[1].changes.AnnounceStop()
	c.members[1].tracker.leadership.awaitAnnounced()
	if sent != 1 {
		t.Fatalf("notes sent before Close goes on: %d", sent)
	}
	c.members[1].changes.AnnounceStop()
	c.delivered()
	if sent != 1 {
		t.Fatal("a note was sent after Close waited for them")
	}
}

// Two changes within a second keep their own reasons: 1 hands over to 2 for
// a stall, 2 back to 1 for storage, and then 1 loses it to 3 by silence.
func TestLeaderChangeTwoQuickChanges(t *testing.T) {
	c := newChangeCluster(t)
	c.led()
	if err := c.node(1, func(_ context.Context, to uint64) error { c.transfer(1, to, 5, 1000); return nil }).handOver(t.Context(), 2, stallNote(leaderStall)); err != nil {
		t.Fatal(err)
	}
	if err := c.node(2, func(_ context.Context, to uint64) error { c.transfer(2, to, 6, 1400); return nil }).handOver(t.Context(), 1, storageNote(headroomAt(HeadroomCritical, 50))); err != nil {
		t.Fatal(err)
	}
	c.want(1, messages.ErrorClusterLeadershipHandedOverForStorage, map[string]any{"from": "192.0.2.2", "to": "192.0.2.1",
		"available_bytes": int64(50 << 20), "required_bytes": int64(144 << 20)}, true)
	// An older leader's word that arrives late does not replace it.
	late := stallNote(leaderStall)
	late.Member, late.Term = 3, 4
	raw, _ := json.Marshal(late)
	if err := c.members[1].changes.Noted(raw); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.members[1].changes.Current(); got.Code != messages.ErrorClusterLeadershipHandedOverForStorage {
		t.Fatalf("after a late note: %+v", got)
	}
	// 2 leads again at once with no word from 1: its first note is not reused.
	c.members[1].changes.TellThrough(nil)
	c.transfer(1, 2, 7, 1700)
	c.wantUnknown(2)
}

// The same member that lost the leadership and won it back says so.
func TestLeaderChangeRegained(t *testing.T) {
	c := newChangeCluster(t)
	c.led()
	c.record(1, 2000, "event=step_down reason=no_majority_contact term=5 contacts=1 voters=3")
	c.record(1, 2000, "event=state old=LEADER new=FOLLOWER term=5 id=1 address=%s", changeAddr(1))
	c.timeout(1, 0, 6, 4000)
	c.want(1, messages.LeaderChangeRegained, map[string]any{"from": "192.0.2.1", "to": "192.0.2.1"}, true)
}

// The leadership may move while the target is told: the transfer then would
// take it off another member.
func TestHandOverGivesUpWhenTheLeadershipMovedMeanwhile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newChangeCluster(t)
		c.led()
		c.members[1].changes.TellThrough(func(context.Context, uint64, []byte) error { c.stepDown(1, 3, 5, 900); return nil })
		err := c.node(1, func(context.Context, uint64) error { t.Fatal("transferred"); return nil }).handOver(t.Context(), 2, stallNote(leaderStall))
		if !errors.Is(err, errLeadershipMoved) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestHandoverNoteWire(t *testing.T) {
	c := newChangeCluster(t)
	c.led()
	var sent []string
	c.members[1].changes.TellThrough(func(_ context.Context, _ uint64, note []byte) error { sent = append(sent, string(note)); return nil })
	l := c.members[1].tracker.leadership
	<-l.announce(2, stallNote(StallPastElection{LogWrite: 2400 * time.Millisecond, ElectionTimeout: 1500 * time.Millisecond}))
	<-l.announce(2, storageNote(StorageHeadroom{AvailableBytes: 1, RequiredBytes: 2}))
	<-l.announce(0, handoverNote{Code: messages.ErrorClusterLeadershipHandedOver})
	want := []string{
		`{"member":1,"term":5,"code":"CLUSTER_LEADERSHIP_HANDED_OVER_AFTER_STALL","stall":"log_write","stall_ms":2400,"election_timeout_ms":1500}`,
		`{"member":1,"term":5,"code":"CLUSTER_LEADERSHIP_HANDED_OVER_FOR_STORAGE","available_bytes":1,"required_bytes":2}`,
		`{"member":1,"term":5,"code":"CLUSTER_LEADERSHIP_HANDED_OVER"}`,
	}
	if !reflect.DeepEqual(sent, want) {
		t.Fatalf("notes %v, want %v", sent, want)
	}
	for _, bad := range []string{``, `not json`, `{}`, `{"member":1,"code":"X"}`, `{"term":5,"code":"X"}`, `{"member":1,"term":5}`} {
		if err := c.members[2].changes.Noted([]byte(bad)); err == nil {
			t.Fatalf("note %q taken", bad)
		}
	}
}

// Members on one host are told apart by port, and one without an address by
// its id.
func TestLeaderChangeNamesMembers(t *testing.T) {
	for _, tc := range []struct {
		fromAddr, toAddr, from, to string
	}{
		{"192.0.2.1:9443", "[2001:db8::2]:9443", "192.0.2.1", "2001:db8::2"},
		{"192.0.2.1:9443", "192.0.2.1:9444", "192.0.2.1:9443", "192.0.2.1:9444"},
		{"", "192.0.2.2:9443", "1", "192.0.2.2"},
	} {
		from, to := memberNames(&leaderTakeover{from: 1, self: 2, fromAddr: tc.fromAddr, selfAddr: tc.toAddr})
		if from != tc.from || to != tc.to {
			t.Fatalf("%q %q named %q %q", tc.fromAddr, tc.toAddr, from, to)
		}
	}
}
