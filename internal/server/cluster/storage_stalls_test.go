package cluster

import (
	"bytes"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

type stallsClock struct{ at time.Time }

func (c *stallsClock) now() time.Time          { return c.at }
func (c *stallsClock) advance(d time.Duration) { c.at = c.at.Add(d) }

func newTestStalls(t *testing.T) (*storageStalls, *stallsClock, *bytes.Buffer) {
	t.Helper()
	clock := &stallsClock{at: time.Date(2026, 12, 5, 9, 0, 30, 0, time.UTC)}
	var logs bytes.Buffer
	s := newStorageStalls(clock.now, func() *slog.Logger { return slog.New(slog.NewTextHandler(&logs, nil)) })
	return s, clock, &logs
}

func healthRecord(fields string) []roleField {
	return parseRoleRecord("at=1 event=health trigger=interval " + fields)
}

// The window fires on the third minute whose stall the tier does not cover
// (election timeout / 1.25), holds while one or two remain, and clears only
// once 15 minutes in a row had none, read by the clock with no records at all.
func TestStorageStallsFireOnThreeMinutesAndClearAfterFifteenQuiet(t *testing.T) {
	s, clock, logs := newTestStalls(t)
	over := healthRecord("election_timeout_ms=750 log_write_max_ms=1900 loop_late_max_ms=3")
	for minute := 1; minute <= 2; minute++ {
		s.observe(over, time.Time{})
		s.observe(over, time.Time{}) // a second record in the same minute is the same minute
		clock.advance(time.Minute)
	}
	if got := s.report(); got.Firing || got.OverMinutes != 2 {
		t.Fatalf("after two over minutes: %+v, want not firing", got)
	}
	s.observe(over, time.Time{})
	got := s.report()
	if !got.Firing || got.OverMinutes != 3 || got.LogWriteMax != 1900*time.Millisecond || got.ElectionTimeout != 750*time.Millisecond || got.WindowMinutes != 15 {
		t.Fatalf("third over minute: %+v, want firing with 3 minutes, 1900 ms, 750 ms", got)
	}
	since := got.Since
	// The window is the current minute and the 14 before it. Thirteen
	// minutes on, the first over minute has left it; one more and only the
	// third remains. The warning holds on one.
	clock.advance(13 * time.Minute)
	if got := s.report(); !got.Firing || got.OverMinutes != 2 {
		t.Fatalf("13 minutes on: %+v, want firing with 2", got)
	}
	clock.advance(time.Minute)
	if got := s.report(); !got.Firing || got.OverMinutes != 1 || !got.Since.Equal(since) {
		t.Fatalf("one over minute left: %+v, want still firing since %s", got, since)
	}
	// Still in the 14th quiet minute after the last over one.
	clock.advance(time.Minute - time.Second)
	if got := s.report(); !got.Firing {
		t.Fatalf("14th quiet minute: %+v, want still firing", got)
	}
	clock.advance(time.Second)
	if got := s.report(); got.Firing || got.OverMinutes != 0 {
		t.Fatalf("15th quiet minute: %+v, want cleared", got)
	}
	if n := strings.Count(logs.String(), "storage stalls"); n != 2 {
		t.Fatalf("logged %d state lines, want one when it fired and one when it cleared:\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "level=INFO") {
		t.Fatalf("want a warn line and an info line:\n%s", logs.String())
	}
}

// What counts: the member's own log writes and main loop past the election
// timeout / 1.25, judged by the timeout the record names. The gaps measure
// other members and do not count; a record without the fields is no evidence.
func TestStorageStallsCountOnlyThisMembersOwnStalls(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields string
		over   bool
	}{
		{"log write at the threshold", "election_timeout_ms=750 log_write_max_ms=600", false},
		{"log write past it", "election_timeout_ms=750 log_write_max_ms=601", true},
		{"main loop past it", "election_timeout_ms=750 loop_late_max_ms=1580", true},
		{"same write on a slower tier", "election_timeout_ms=2400 log_write_max_ms=1900", false},
		{"same write past the slower tier", "election_timeout_ms=2400 log_write_max_ms=1921", true},
		{"answer gaps only", "election_timeout_ms=750 ack_gap_max_ms=1557 leader_gap_max_ms=1583", false},
		{"no election timeout", "log_write_max_ms=1900", false},
		{"unparsable", "election_timeout_ms=750 log_write_max_ms=x", false},
	} {
		s, _, _ := newTestStalls(t)
		s.observe(healthRecord(tc.fields), time.Time{})
		if got := s.report().OverMinutes == 1; got != tc.over {
			t.Errorf("%s: over %v, want %v", tc.name, got, tc.over)
		}
	}
	s, _, _ := newTestStalls(t)
	s.observe(parseRoleRecord("at=1 event=slow_log_write ms=2000 election_timeout_ms=750"), time.Time{})
	if s.report().OverMinutes != 0 {
		t.Fatal("a slow_log_write counted; only health records do")
	}
}

// Every record reaches the window, whether the log budget files it or not.
func TestStorageStallsSeeRecordsTheLogBudgetLeavesOut(t *testing.T) {
	s, _, _ := newTestStalls(t)
	tracker := newRoleTracker(func() *slog.Logger { return slog.New(slog.DiscardHandler) })
	tracker.stalls = s
	for i := 0; i < roleRecordsPerMinute+5; i++ {
		tracker.record("event=loop_late late_ms=1")
	}
	tracker.record("at=1 event=health trigger=interval election_timeout_ms=750 log_write_max_ms=1900")
	if s.report().OverMinutes != 1 {
		t.Fatal("a health record past the log budget did not reach the window")
	}
}

func TestStorageStallsWarningNamesTheTierToGoTo(t *testing.T) {
	stalls := func(logWrite, loopLate string) *storageStalls {
		s, clock, _ := newTestStalls(t)
		for i := 0; i < 3; i++ {
			s.observe(healthRecord("election_timeout_ms=750 log_write_max_ms="+logWrite+" loop_late_max_ms="+loopLate), time.Time{})
			clock.advance(time.Minute)
		}
		clock.advance(-time.Minute)
		return s
	}
	running := storagetier.SlowStorage
	got := stalls("1900", "4").warning(running, running)
	if got == nil || got.Code != messages.ErrorClusterStallsExceedTier || got.SuggestedTier != "slow-storage@160ms" ||
		!reflect.DeepEqual(got.Steps, []storagetier.Tier{"slow-storage@160ms"}) || got.Threshold != 600*time.Millisecond || got.Tier != running {
		t.Fatalf("1.9 s: %+v", got)
	}
	got = stalls("700", "2252").warning(running, running)
	if got == nil || got.Code != messages.ErrorClusterStallsExceedTier || got.SuggestedTier != "slow-storage@190ms" ||
		!reflect.DeepEqual(got.Steps, []storagetier.Tier{"slow-storage@160ms", "slow-storage@190ms"}) || got.LoopLateMax != 2252*time.Millisecond {
		t.Fatalf("main loop 2.25 s: %+v", got)
	}
	got = stalls("1900", "4").warning(running, "slow-storage@190ms")
	if got == nil || got.Code != messages.ErrorClusterStallsTierRecorded || got.RecordedTier != "slow-storage@190ms" || got.Steps != nil {
		t.Fatalf("slower tier recorded: %+v", got)
	}
	got = stalls("2543", "4").warning(running, running)
	if got == nil || got.Code != messages.ErrorClusterStallsTooLongForAnyTier || got.SuggestedTier != "" || got.Limit != 2400*time.Millisecond {
		t.Fatalf("2.5 s: %+v", got)
	}
	s, _, _ := newTestStalls(t)
	if s.warning(running, running) != nil {
		t.Fatal("a warning with no evidence")
	}
}

// The tier the installation records is a file read; it is read only while
// the warning stands, never on a quiet member's healthz.
func TestStorageStallsReadTheRecordedTierOnlyWhileWarning(t *testing.T) {
	s, clock, _ := newTestStalls(t)
	reads := 0
	recorded := func() storagetier.Tier { reads++; return storagetier.SlowStorage }
	over := healthRecord("election_timeout_ms=750 log_write_max_ms=1900 loop_late_max_ms=3")
	for i := 0; i < 2; i++ {
		s.observe(over, time.Time{})
		if w := s.warningFor(storagetier.SlowStorage, recorded); w != nil || reads != 0 {
			t.Fatalf("over minute %d: %+v, recorded tier read %d times", i+1, w, reads)
		}
		clock.advance(time.Minute)
	}
	s.observe(over, time.Time{})
	if w := s.warningFor(storagetier.SlowStorage, recorded); w == nil || reads != 1 {
		t.Fatalf("firing: %+v, recorded tier read %d times", w, reads)
	}
}

// A move of the warning is logged once the window's lock is let go: the log
// handler here reads the window, which would wait forever under the lock.
func TestStorageStallsLogOutsideTheLock(t *testing.T) {
	clock := &stallsClock{at: time.Date(2026, 12, 5, 9, 0, 30, 0, time.UTC)}
	var s *storageStalls
	var logs bytes.Buffer
	s = newStorageStalls(clock.now, func() *slog.Logger {
		_ = s.report()
		return slog.New(slog.NewTextHandler(&logs, nil))
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range stallsFireMinutes {
			s.observe(healthRecord("election_timeout_ms=750 log_write_max_ms=1900 loop_late_max_ms=3"), time.Time{})
			clock.advance(time.Minute)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("logging the warning waited for the window's lock")
	}
	if !strings.Contains(logs.String(), "storage stalls past the storage tier") {
		t.Fatalf("no warning logged: %s", logs.String())
	}
}

// A database process's records within 90 s of its start do not count: a
// start replays the log, rejoins and may hold an election, and the database
// process's first interval record, a minute after the start, carries the
// longest stalls since it began (GWKS-790). A rolling upgrade that restarts
// the process three times makes no over minute, even with that record at
// 60.5 s; the records from 90 s on count as usual.
func TestStorageStallsLeaveOutTheRecordsOfAStart(t *testing.T) {
	s, clock, logs := newTestStalls(t)
	over := healthRecord("election_timeout_ms=750 log_write_max_ms=1900 loop_late_max_ms=1580")
	var started time.Time
	for start := 0; start < 3; start++ {
		started = s.startedAt()
		s.observe(over, started) // a role change at the start
		clock.advance(60500 * time.Millisecond)
		s.observe(over, started) // the first interval record, a little after a minute
		clock.advance(29 * time.Second)
		s.observe(over, started) // the last instant of the grace
		clock.advance(31 * time.Second)
	}
	if got := s.report(); got.Firing || got.OverMinutes != 0 || got.ElectionTimeout != 0 {
		t.Fatalf("after three starts with stalls inside each start's grace: %+v, want nothing counted", got)
	}
	// The last start's records from 90 s on count; a record of no known start
	// counts at once.
	for minute := 0; minute < 2; minute++ {
		s.observe(over, started)
		clock.advance(time.Minute)
	}
	s.observe(over, time.Time{})
	if got := s.report(); !got.Firing || got.OverMinutes != 3 || got.LogWriteMax != 1900*time.Millisecond || got.ElectionTimeout != 750*time.Millisecond {
		t.Fatalf("three over minutes after the grace: %+v, want firing", got)
	}
	if !strings.Contains(logs.String(), "storage stalls past the storage tier") {
		t.Fatalf("fired without its log line:\n%s", logs.String())
	}
}

// While the member waits for a cluster upgrade its records do not count, nor
// for 75 s after it last said so: a record of the first minute after the wait
// may still carry its stalls. The member says so while it waits, so nothing
// needs to clear it, and a wait whose end is never reported cannot hide later
// stalls (GWKS-790).
func TestStorageStallsLeaveOutAClusterUpgrade(t *testing.T) {
	s, clock, _ := newTestStalls(t)
	previous := processStorageStalls
	processStorageStalls = s
	t.Cleanup(func() { processStorageStalls = previous })
	over := healthRecord("election_timeout_ms=750 log_write_max_ms=1900 loop_late_max_ms=3")
	for second := 0; second < 240; second += 10 {
		StorageStallsAwaitUpgrade()
		if second%60 == 0 {
			s.observe(over, time.Time{})
		}
		clock.advance(10 * time.Second)
	}
	// The wait ended; nobody says so. Records up to 75 s after the last mark
	// are left out, the next ones count.
	clock.advance(64 * time.Second)
	s.observe(over, time.Time{}) // the last instant left out
	if got := s.report(); got.Firing || got.OverMinutes != 0 {
		t.Fatalf("over minutes while waiting for the upgrade and just after: %+v, want none counted", got)
	}
	clock.advance(time.Second)
	for minute := 0; minute < 3; minute++ {
		s.observe(over, time.Time{})
		clock.advance(time.Minute)
	}
	clock.advance(-time.Minute)
	if got := s.report(); !got.Firing || got.OverMinutes != 3 {
		t.Fatalf("over minutes after the wait: %+v, want firing on three", got)
	}
}

func TestADatabaseConfigFilesStallsIntoTheWindowItNamesElseTheProcessWindow(t *testing.T) {
	if got := (DatabaseConfig{}).stallWindow(); got != processStorageStalls {
		t.Fatalf("a configuration naming no window files into %p, want the process window %p", got, processStorageStalls)
	}
	own, _, _ := newTestStalls(t)
	if got := (DatabaseConfig{stalls: own}).stallWindow(); got != own {
		t.Fatalf("a configuration naming its window files into %p, want %p", got, own)
	}
	if got := singleDatabaseConfig("/d", "127.0.0.1:9001", "gpuworks.db", nil).stallWindow(); got != nil {
		t.Fatalf("single-member configuration files into %p, want nil (disabled)", got)
	}
}

// Under a staggered start a member may wait alone without quorum longer than
// stallsStartGrace before the cluster elects a leader and log replay begins.
// The startup exclusion must anchor to when the member first sees a leader,
// not burn out while waiting alone.
func TestStorageStallsAnchorStartGraceToFirstLeaderOnStaggeredStart(t *testing.T) {
	s, clock, _ := newTestStalls(t)
	var leaderStalls int
	s.watchLeaderStalls(func(StallPastElection) { leaderStalls++ })
	tracker := newRoleTracker(func() *slog.Logger { return slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)) })
	tracker.stalls = s
	tracker.started = s.noteProcessStart()
	over := "at=1 event=health trigger=interval election_timeout_ms=150 log_write_max_ms=1250 loop_late_max_ms=1235"

	// Alone without quorum for 2 minutes (past the 90 s start grace from launch).
	tracker.record("at=1 event=state old=UNAVAILABLE new=FOLLOWER term=5 id=1 address=a:9001")
	clock.advance(2 * time.Minute)
	tracker.record(over)
	if got := s.report(); got.OverMinutes != 0 || leaderStalls != 0 {
		t.Fatalf("record while alone before first leader counted: %+v leaderStalls=%d", got, leaderStalls)
	}

	// Quorum forms and this member becomes leader; replay stalls within 90 s
	// of seeing the first leader are still dropped.
	tracker.record("at=2 event=state old=FOLLOWER new=CANDIDATE term=6 id=1 address=a:9001")
	tracker.record("at=3 event=state old=CANDIDATE new=LEADER term=6 id=1 address=a:9001")
	clock.advance(5 * time.Second)
	tracker.record(over)
	clock.advance(84 * time.Second) // 89 s after first leader
	tracker.record(over)
	if got := s.report(); got.OverMinutes != 0 || leaderStalls != 0 {
		t.Fatalf("startup replay within 90 s of first leader counted: %+v leaderStalls=%d", got, leaderStalls)
	}

	// At 90 s after first leader, stalls count and trigger leaderStalls.
	clock.advance(time.Second)
	tracker.record(over)
	if got := s.report(); got.OverMinutes != 1 || leaderStalls != 1 {
		t.Fatalf("after 90 s from first leader: %+v leaderStalls=%d, want 1 over minute and 1 leader stall", got, leaderStalls)
	}
}

// A newly started member excludes its own records during stallsStartGrace and
// does not complete a countable post-grace interval until stallsCleanAfterStart
// after seeing its first leader; until then (and during upgrade grace) its
// peerStatus reports Unobserved so stall handover does not treat it as clean.
func TestStorageStallsPeerStatusMarksStartingAndUpgradingUnobserved(t *testing.T) {
	s, clock, _ := newTestStalls(t)
	if got := s.peerStatus(); got.Stalled || got.Unobserved {
		t.Fatalf("fresh window without started process: %+v, want observed clean", got)
	}
	s.noteProcessStart()
	if got := s.peerStatus(); !got.Unobserved || got.Stalled {
		t.Fatalf("before first leader: %+v, want unobserved", got)
	}
	clock.advance(time.Minute)
	s.noteFirstLeader()
	if got := s.peerStatus(); !got.Unobserved {
		t.Fatalf("at first leader: %+v, want unobserved", got)
	}
	// At 80 s (like the third staggered member when the leader hits its 2-minute tick): still unobserved.
	clock.advance(80 * time.Second)
	if got := s.peerStatus(); !got.Unobserved {
		t.Fatalf("80 s after first leader: %+v, want unobserved", got)
	}
	// Just before stallsCleanAfterStart (2m45s, covering 90s grace + up to 60s
	// ticker phase + 15s margin): still unobserved.
	clock.advance(stallsCleanAfterStart - 80*time.Second - time.Second)
	if got := s.peerStatus(); !got.Unobserved {
		t.Fatalf("just before stallsCleanAfterStart: %+v, want unobserved", got)
	}
	// Once stallsCleanAfterStart elapses, the peer is observed clean.
	clock.advance(time.Second)
	if got := s.peerStatus(); got.Unobserved || got.Stalled {
		t.Fatalf("after stallsCleanAfterStart: %+v, want observed clean", got)
	}
	// Upgrade grace also marks the member unobserved until upgradeGrace passes.
	s.awaitUpgrade()
	if got := s.peerStatus(); !got.Unobserved {
		t.Fatalf("during upgrade grace: %+v, want unobserved", got)
	}
	clock.advance(stallsUpgradeGrace)
	if got := s.peerStatus(); got.Unobserved {
		t.Fatalf("after upgrade grace: %+v, want observed", got)
	}
}
