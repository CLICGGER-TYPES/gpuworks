//go:build linux && dqlite

package cluster

import (
	"bytes"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The supervisor files the role records of every database process it starts
// into one window: a process started again in place keeps the evidence its
// predecessor left, and the warning stands across it.
func TestStorageStallsWindowOutlivesARestartedDatabaseProcess(t *testing.T) {
	s, clock, _ := newTestStalls(t)
	over := roleLinePrefix + "at=1 event=health trigger=interval election_timeout_ms=750 log_write_max_ms=1900 loop_late_max_ms=3\n"

	first := &cappedStderr{stalls: s}
	if _, err := first.Write([]byte(over)); err != nil {
		t.Fatal(err)
	}
	clock.advance(time.Minute)
	if _, err := first.Write([]byte(over)); err != nil {
		t.Fatal(err)
	}
	// The process exits and the supervisor starts another: a new stderr.
	clock.advance(time.Minute)
	second := &cappedStderr{stalls: s}
	if _, err := second.Write([]byte(over)); err != nil {
		t.Fatal(err)
	}
	if got := s.report(); !got.Firing || got.OverMinutes != 3 {
		t.Fatalf("after a restart in place: %+v, want the third over minute to fire", got)
	}
	if first.String() != "" || second.String() != "" {
		t.Fatalf("role records reached the startup diagnostics: %q %q", first.String(), second.String())
	}
}

// A database process started without a window of its own files into the one
// window of this server process, the one healthz and the listener read.
func TestStorageStallsDefaultToTheProcessWindow(t *testing.T) {
	notes := &cappedStderr{}
	if _, err := notes.Write([]byte("starting\n")); err != nil {
		t.Fatal(err)
	}
	if notes.lines.tracker.stalls != processStorageStalls {
		t.Fatal("a database process without a window of its own did not file into the process window")
	}
}

// Tests start several members in one process. Each database process files its
// health records into the window it was given, through its own standard
// error, and neither member's evidence reaches the other's window or the
// process window.
func TestTwoMembersInOneProcessKeepTheirOwnWindows(t *testing.T) {
	fakeHelper(t, `case "$*" in
*9001*) printf 'gpuworks-raft: at=1 event=health trigger=interval election_timeout_ms=750 log_write_max_ms=1900 loop_late_max_ms=3\n' >&2; echo '{"id":1,"address":"127.0.0.1:9001","protocol":1}' ;;
*) printf 'gpuworks-raft: at=1 event=health trigger=interval election_timeout_ms=1500 log_write_max_ms=2000 loop_late_max_ms=2\n' >&2; echo '{"id":2,"address":"127.0.0.1:9002","protocol":1}' ;;
esac
exec 1>&-; exec sleep 60`)
	process := emptyProcessStalls(t)
	first, _, _ := newTestStalls(t)
	second, _, _ := newTestStalls(t)
	// Where the records go, not whether a start's first minute counts.
	first.startGrace, second.startGrace = 0, 0
	for _, member := range []struct {
		address string
		stalls  *storageStalls
	}{{"127.0.0.1:9001", first}, {"127.0.0.1:9002", second}} {
		process, _, err := startHelperUntilReadyAs(t.Context(), []string{"--dir", t.TempDir(), "--address", member.address}, nil, member.stalls)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = process.stop(0) })
	}
	// Each window holds exactly its own member's over minute: its election
	// timeout and its longest log write, and nothing of the other's.
	deadline := time.Now().Add(5 * time.Second)
	for {
		a, b := first.report(), second.report()
		if a.ElectionTimeout != 0 && b.ElectionTimeout != 0 {
			if a.OverMinutes != 1 || a.ElectionTimeout != 750*time.Millisecond || a.LogWriteMax != 1900*time.Millisecond || a.LoopLateMax != 3*time.Millisecond {
				t.Fatalf("first member's window: %+v, want only its own record", a)
			}
			if b.OverMinutes != 1 || b.ElectionTimeout != 1500*time.Millisecond || b.LogWriteMax != 2000*time.Millisecond || b.LoopLateMax != 2*time.Millisecond {
				t.Fatalf("second member's window: %+v, want only its own record", b)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("windows did not receive their members' records: first %+v, second %+v", a, b)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := process.report(); got.ElectionTimeout != 0 || got.OverMinutes != 0 {
		t.Fatalf("members with windows of their own reached the process window: %+v", got)
	}
}

// StartDatabase hands the window its configuration names to the database
// process it starts. The process here reports another address, so the start
// fails and stops it; its records are filed by then.
func TestStartDatabaseFilesIntoTheWindowItsConfigurationNames(t *testing.T) {
	fakeHelper(t, `printf 'gpuworks-raft: at=1 event=health trigger=interval election_timeout_ms=750 log_write_max_ms=1900 loop_late_max_ms=3\n' >&2
echo '{"id":7,"address":"127.0.0.1:9777","protocol":1}'; exec 1>&-; exec sleep 60`)
	process := emptyProcessStalls(t)
	own, _, _ := newTestStalls(t)
	own.startGrace = 0
	cfg := DatabaseConfig{Dir: filepath.Join(t.TempDir(), "raft"), Address: "127.0.0.1:9001", Name: "gpuworks.db", stalls: own}
	if _, err := StartDatabase(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "differs from configured address") {
		t.Fatalf("err=%v", err)
	}
	if got := own.report(); got.OverMinutes != 1 || got.ElectionTimeout != 750*time.Millisecond || got.LogWriteMax != 1900*time.Millisecond {
		t.Fatalf("named window: %+v, want the process's record", got)
	}
	if got := process.report(); got.ElectionTimeout != 0 || got.OverMinutes != 0 {
		t.Fatalf("a process with a window of its own reached the process window: %+v", got)
	}
}

// emptyProcessStalls puts an empty process window on a fixed clock in place
// for one test, so that "nothing reached it" does not depend on what earlier
// tests left there or on a minute passing between two reads.
func emptyProcessStalls(t *testing.T) *storageStalls {
	t.Helper()
	previous := processStorageStalls
	process, _, _ := newTestStalls(t)
	processStorageStalls = process
	t.Cleanup(func() { processStorageStalls = previous })
	return process
}

// Starting a database process hands its tracker the instant it started, so
// that the window leaves out the records of the start (GWKS-790); the start of
// another process in place is a new instant.
func TestStartingADatabaseProcessMarksItsStart(t *testing.T) {
	fakeHelper(t, `printf 'gpuworks-raft: at=1 event=health trigger=interval election_timeout_ms=750 log_write_max_ms=1900 loop_late_max_ms=3\n' >&2
echo '{"id":1,"address":"127.0.0.1:9001","protocol":1}'; exec 1>&-; exec sleep 60`)
	own, clock, _ := newTestStalls(t)
	for start := 0; start < 2; start++ {
		clock.advance(5 * time.Minute)
		process, _, err := startHelperUntilReadyAs(t.Context(), []string{"--dir", t.TempDir(), "--address", "127.0.0.1:9001"}, nil, own)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = process.stop(0) })
		notes, ok := process.cmd.Stderr.(*cappedStderr)
		if !ok || !notes.started.Equal(clock.now()) {
			t.Fatalf("start %d: the process's stderr is %T started %v, want started at %v", start, process.cmd.Stderr, notes.started, clock.now())
		}
		// Stopping waits for the process's standard error to be copied, so
		// its records are read on this start's clock and the copier is done
		// with the clock before the next advance.
		if err := process.stop(5 * time.Second); err != nil {
			t.Fatalf("start %d: stop: %v", start, err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		if got := own.report(); got.OverMinutes != 0 || got.ElectionTimeout != 0 {
			t.Fatalf("a start's own record counted: %+v", got)
		}
	}
}

// A single-member database opened through OpenSingleDatabase* has no peers to
// lose leadership to or roll storage tiers across; three over-threshold minutes
// must neither fire the process stall window nor emit a WARN log (GWKS-791).
func TestSingleMemberDatabaseStallsEmitNoWarn(t *testing.T) {
	clock := &stallsClock{at: time.Date(2026, 12, 5, 9, 0, 30, 0, time.UTC)}
	var logs bytes.Buffer
	process := newStorageStalls(clock.now, func() *slog.Logger {
		return slog.New(slog.NewTextHandler(&logs, nil))
	})
	process.startGrace = 0
	previous := processStorageStalls
	processStorageStalls = process
	t.Cleanup(func() { processStorageStalls = previous })

	over := roleLinePrefix + "at=1 event=health trigger=interval election_timeout_ms=150 log_write_max_ms=1900 loop_late_max_ms=3\n"
	notes := &cappedStderr{noStalls: true}
	for range 3 {
		if _, err := notes.Write([]byte(over)); err != nil {
			t.Fatal(err)
		}
		clock.advance(time.Minute)
	}
	if got := process.report(); got.Firing || got.OverMinutes != 0 {
		t.Fatalf("single-member stderr fired process stall window: %+v", got)
	}
	if strings.Contains(logs.String(), "level=WARN") || strings.Contains(logs.String(), "storage stalls past the storage tier") {
		t.Fatalf("single-member stalls emitted WARN:\n%s", logs.String())
	}

	// End-to-end through StartDatabase with singleDatabaseConfig: helper emits
	// an over-threshold health record and the process window stays untouched.
	fakeHelper(t, `printf 'gpuworks-raft: at=1 event=health trigger=interval election_timeout_ms=150 log_write_max_ms=1900 loop_late_max_ms=3\n' >&2
echo '{"id":7,"address":"127.0.0.1:9777","protocol":1}'; exec 1>&-; exec sleep 60`)
	cfg := singleDatabaseConfig(filepath.Join(t.TempDir(), "raft"), "127.0.0.1:9001", "gpuworks.db", nil)
	if _, err := StartDatabase(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "differs from configured address") {
		t.Fatalf("err=%v", err)
	}
	if got := process.report(); got.Firing || got.OverMinutes != 0 {
		t.Fatalf("single-member StartDatabase reached process stall window: %+v", got)
	}
	if strings.Contains(logs.String(), "level=WARN") {
		t.Fatalf("single-member StartDatabase emitted WARN:\n%s", logs.String())
	}
}
