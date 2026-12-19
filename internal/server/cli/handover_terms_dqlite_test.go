//go:build linux && dqlite && hamatrix

package cli

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// thisRun is the part of m's log its current server process wrote.
func (m *clusterServeMember) thisRun() []byte {
	logged, _ := os.ReadFile(m.log)
	from := 0
	for _, line := range bytes.SplitAfter(logged, []byte("\n")) {
		match := logTime.FindSubmatch(line)
		if match != nil {
			if at, err := time.Parse(time.RFC3339Nano, string(match[1])); err == nil && !at.Before(m.began.Add(-time.Second)) {
				return logged[from:]
			}
		}
		from += len(line)
	}
	return nil
}

// leadsNow is the leader m's current process last recorded, and whether m
// is it; 0 before it recorded any.
func (m *clusterServeMember) leadsNow() (uint64, bool) {
	matches := leaderChange.FindAllSubmatch(m.thisRun(), -1)
	if len(matches) == 0 {
		return 0, false
	}
	last := matches[len(matches)-1]
	leader, _ := strconv.ParseUint(string(last[1]), 10, 64)
	return leader, string(last[3]) == "true"
}

// termNow reports whether m's current process runs a leadership term: its
// last term record is a start.
func (m *clusterServeMember) termNow() bool {
	run := m.thisRun()
	starts := termStarted.FindAllIndex(run, -1)
	stops := termStop.FindAllIndex(run, -1)
	if len(starts) == 0 {
		return false
	}
	return len(stops) == 0 || starts[len(starts)-1][0] > stops[len(stops)-1][0]
}

// recordedSince counts the lines of m's logs after since that match re.
func (m *clusterServeMember) recordedSince(re *regexp.Regexp, since time.Time) int {
	n := 0
	for _, path := range m.logs() {
		logged, _ := os.ReadFile(path)
		for _, line := range bytes.Split(logged, []byte("\n")) {
			if !re.Match(line) {
				continue
			}
			match := logTime.FindSubmatch(line)
			if match == nil {
				continue
			}
			if at, err := time.Parse(time.RFC3339Nano, string(match[1])); err == nil && at.After(since) {
				n++
			}
		}
	}
	return n
}

// firstSince is the time of the first line of m's logs after since that
// matches re; ok is false when none does.
func (m *clusterServeMember) firstSince(re *regexp.Regexp, since time.Time) (first time.Time, ok bool) {
	for _, path := range m.logs() {
		logged, _ := os.ReadFile(path)
		for _, line := range bytes.Split(logged, []byte("\n")) {
			if !re.Match(line) {
				continue
			}
			match := logTime.FindSubmatch(line)
			if match == nil {
				continue
			}
			at, err := time.Parse(time.RFC3339Nano, string(match[1]))
			if err == nil && at.After(since) && (!ok || at.Before(first)) {
				first, ok = at, true
			}
		}
	}
	return first, ok
}

// settledLeader returns the one leader the members in among (every member when
// nil) agree on, with its term running and no other member running a term, or
// nil when leadership is not settled on one member yet.
func (c *handoverCluster) settledLeader(among []*clusterServeMember) *clusterServeMember {
	if among == nil {
		among = c.members
	}
	var leader *clusterServeMember
	var named uint64
	terms := 0
	for _, m := range among {
		if !m.running() || m.frozen.Load() {
			return nil
		}
		id, leads := m.leadsNow()
		if id == 0 || named != 0 && id != named {
			return nil
		}
		named = id
		if leads {
			if leader != nil {
				return nil
			}
			leader = m
		}
		if m.termNow() {
			terms++
		}
	}
	if leader != nil && terms == 1 && leader.termNow() {
		return leader
	}
	return nil
}

// leadership waits until the members in among (every member when nil) are
// running, name one leader, that one leads with its term running and no
// other runs a term; it returns the leader.
func (c *handoverCluster) leadership(t *testing.T, among []*clusterServeMember, bound time.Duration) *clusterServeMember {
	t.Helper()
	var leader *clusterServeMember
	c.eventually(t, "one leader with its term running", bound, func() bool {
		leader = c.settledLeader(among)
		return leader != nil
	})
	return leader
}

// leadershipOtherThan waits until leadership settles on a member other than
// previous: every member in among (all members when nil) names that leader,
// its term is running, and no other member (including previous) runs a term
// (GWKS-1065).
func (c *handoverCluster) leadershipOtherThan(t *testing.T, among []*clusterServeMember, previous *clusterServeMember, bound time.Duration) *clusterServeMember {
	t.Helper()
	var leader *clusterServeMember
	c.eventually(t, "leadership settled off "+previous.name, bound, func() bool {
		leader = c.settledLeader(among)
		return leader != nil && leader != previous
	})
	return leader
}

// leaderChangedSince reports whether any member recorded a change of the
// database leader after since.
func (c *handoverCluster) leaderChangedSince(since time.Time) bool {
	for _, m := range c.members {
		if m.recordedSince(leaderChange, since) > 0 {
			return true
		}
	}
	return false
}

// latestTermStart returns the latest leadership term start time recorded by
// any member after since, or the zero time when none is recorded.
func (c *handoverCluster) latestTermStart(since time.Time) time.Time {
	var latest time.Time
	for _, m := range c.members {
		for _, rec := range m.terms() {
			if rec.start && rec.at.After(since) && rec.at.After(latest) {
				latest = rec.at
			}
		}
	}
	return latest
}

// followersOf is every member but leader.
func (c *handoverCluster) followersOf(leader *clusterServeMember) []*clusterServeMember {
	var out []*clusterServeMember
	for _, m := range c.members {
		if m != leader {
			out = append(out, m)
		}
	}
	return out
}

// kill ends m's server with SIGKILL, as a host that fails does; its database
// process follows it (Pdeathsig). The entry drops the connections it
// forwarded to m, as the peer of a vanished host eventually sees them end.
func (c *handoverCluster) kill(t *testing.T, m *clusterServeMember) {
	t.Helper()
	if !m.running() {
		t.Fatalf("%s is not running before it is killed", m.name)
	}
	if err := m.server.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	m.awaitExit(t, 30*time.Second)
	c.entry.cut(m.http)
}

// awaitExit waits for m's server process to exit.
func (m *clusterServeMember) awaitExit(t *testing.T, bound time.Duration) error {
	t.Helper()
	select {
	case err := <-m.exited:
		m.exited <- err
		return err
	case <-time.After(bound):
		t.Fatalf("%s did not exit within %s", m.name, bound)
		return nil
	}
}

// restart starts m again after it exited, as its service manager does.
func (c *handoverCluster) restart(t *testing.T, m *clusterServeMember) {
	t.Helper()
	c.launch(m)
	m.awaitStatus(t, "/healthz", 200, 3*time.Minute)
}

// launch starts m's server process for the rest of the cluster's test.
func (c *handoverCluster) launch(m *clusterServeMember) { m.start(c.root) }

// pinAgents makes the agents' next connections go to first (then the
// others) and ends the ones they hold, so every agent session is held by
// first; it waits until each node is online again. It fails rather than let
// the sessions land elsewhere: first must be in the entry's pool before the
// cut, and afterwards every agent's control connection must go to first.
func (c *handoverCluster) pinAgents(t *testing.T, first *clusterServeMember) {
	t.Helper()
	c.eventually(t, "the entry puts "+first.name+" in its pool", 2*time.Minute, func() bool { return c.entry.isUp(first.http) })
	order := []string{first.http}
	for _, m := range c.members {
		if m != first {
			order = append(order, m.http)
		}
	}
	c.entry.prefer(order)
	for _, m := range c.members {
		c.entry.cut(m.http)
	}
	c.agentsOnline(t, 2*time.Minute)
	c.eventually(t, "every agent's control connection on "+first.name, 2*time.Minute, func() bool {
		held := c.entry.controlConnections()
		return len(held) == 1 && held[first.http] == len(c.agents)
	}, func() error {
		where := map[string]int{}
		for address, n := range c.entry.controlConnections() {
			where[c.entry.name(address)] = n
		}
		return fmt.Errorf("%d agents, control connections per member %v", len(c.agents), where)
	})
}

// agentsOnline waits until every node is online.
func (c *handoverCluster) agentsOnline(t *testing.T, bound time.Duration) {
	t.Helper()
	for _, a := range c.agents {
		var last error
		c.eventually(t, a.name+" online", bound, func() bool {
			var node struct {
				State string `json:"state"`
			}
			if last = c.try(http.MethodGet, "/api/v1/nodes/"+a.uuid, nil, http.StatusOK, &node); last != nil {
				return false
			}
			last = fmt.Errorf("node %s is %q", a.uuid, node.State)
			return node.State == "online"
		}, func() error { return last })
	}
}

// helperKill ends m's database process with SIGKILL. A server whose
// database process exits while it depends on it exits too
// (cluster.helperDied); its service manager starts it again.
func (c *handoverCluster) helperKill(t *testing.T, m *clusterServeMember) {
	t.Helper()
	if err := syscall.Kill(m.helperPID(t), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	m.awaitExit(t, 30*time.Second)
	c.entry.cut(m.http)
}

// helperWriteFails makes m's database process unable to write its log, as
// a full disk does: its file size limit drops below its log's write
// offset, so its next append fails. The Raft node stops itself, the process exits with
// cluster.HelperExitLocalWriteFailed, and the server, which depends on it,
// exits too (cluster.helperDied), its log naming the code. Only this
// process is limited; the one started after it is not.
//
// A write past RLIMIT_FSIZE raises SIGXFSZ unless ignored, which a full disk
// does not. newHandoverCluster runs serve children with
// handoverIgnoreSIGXFSZEnv=1 so they ignore SIGXFSZ (SIG_IGN) before spawning
// the database helper; Linux preserves SIG_IGN across execve and Go's runtime
// forwards SIGXFSZ on C threads as a no-op, so the write returns EFBIG and
// reaches exit 75 (GWKS-1066). If a signal still ends the database process
// (for example, if a caller forgot the env var), the event did not happen:
// the member is started again and the event fails as "E8 did not happen",
// which is not a verdict on any cell.
func (c *handoverCluster) helperWriteFails(t *testing.T, m *clusterServeMember) {
	t.Helper()
	// 128 KiB leaves room for the WAL index, a small memfd a full data disk
	// never touches; the Raft log's open segment is written past it.
	// The server writes the database process's end to its stderr, kept
	// in m.log+".out" across its runs; only what this run adds is read.
	out := m.log + ".out"
	var outFrom int64
	if info, err := os.Stat(out); err == nil {
		outFrom = info.Size()
	}
	limit := unix.Rlimit{Cur: 128 << 10, Max: 128 << 10}
	if err := unix.Prlimit(m.helperPID(t), unix.RLIMIT_FSIZE, &limit, nil); err != nil {
		t.Fatalf("limit %s's database process's file size: %v", m.name, err)
	}
	exit := m.awaitExit(t, 2*time.Minute)
	c.entry.cut(m.http)
	logged := m.thisRun()
	if helperStoppedFull.Match(logged) {
		return
	}
	stderr, _ := os.ReadFile(out)
	if int64(len(stderr)) >= outFrom {
		stderr = stderr[outFrom:]
	}
	// Classified before the restart, whose own failure would end the
	// test first; started again either way, so the events after this one
	// find three members.
	sig := helperSignalled.FindSubmatch(stderr)
	if sig != nil {
		t.Logf("E8 did not happen (trigger invalid, not a verdict): %s's database process ended by %s; starting it again", m.name, sig[1])
	}
	c.restart(t, m)
	if sig != nil {
		t.Fatalf("E8 did not happen (trigger invalid, not a verdict): %s exited (%v), its database process ended by %s", m.name, exit, sig[1])
	}
	t.Fatalf("%s exited (%v), but its log does not say its database process stopped with %s", m.name, exit, messages.ErrorClusterDatabaseLocalWriteFailed)
}

// helperSignalled is the line the server writes to its stderr for a
// database process a signal ended (cluster.helperDied).
var helperSignalled = regexp.MustCompile(`dqlite helper exited unexpectedly: signal: ([^\n]+)`)

// helperStoppedFull is the server's record of a database process that
// stopped because writing its log failed.
var helperStoppedFull = regexp.MustCompile(`msg="dqlite helper stopped" code=` + messages.ErrorClusterDatabaseLocalWriteFailed)

// stopped stops m with SIGTERM within a minute.
func stopped(t *testing.T, m *clusterServeMember) {
	t.Helper()
	if err, took := m.stop(t, time.Minute); err != nil {
		t.Fatalf("%s stopped with %v after %s", m.name, err, took)
	}
}

func background() context.Context { return context.Background() }

// upgradeReady waits until m answers the upgrade status without an error
// and ready, as an upgrade tool does before asking it for a step: a member
// just started again may not reach the database leader yet, and its
// stepper answers that as an error.
func (c *handoverCluster) upgradeReady(t *testing.T, m *clusterServeMember) {
	t.Helper()
	var last string
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		status, err := app.ClusterUpgradeStep(background(), m.cfg(), enrollment.ClusterUpgradeStatus, time.Minute)
		switch {
		case err != nil:
			last = err.Error()
		case status.Error != "" || !status.Ready:
			last = fmt.Sprintf("error %q, ready %v", status.Error, status.Ready)
		default:
			return
		}
	}
	t.Fatalf("%s did not answer the upgrade status ready within 2 minutes: %s", m.name, last)
}

// upgradeStep runs one step of a cluster upgrade on the database leader,
// asking every member until the leader takes it; a step refused because a
// member has not reported its new migration list yet is asked again.
func (c *handoverCluster) upgradeStep(t *testing.T, action string) {
	t.Helper()
	var last string
	for deadline := time.Now().Add(3 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		for _, m := range c.members {
			response, err := app.ClusterUpgradeStep(background(), m.cfg(), action, time.Minute)
			if err != nil {
				last = fmt.Sprintf("%s on %s: %v", action, m.name, err)
				continue
			}
			if !response.Leader {
				continue
			}
			if response.Refused != "" || response.Error != "" {
				last = fmt.Sprintf("%s on %s: refused %q, error %q (phase %s)", action, m.name, response.Refused, response.Error, response.Phase)
				continue
			}
			t.Logf("%s on %s: phase %s, applied %d+%d of %d+%d", action, m.name, response.Phase, response.Applied, response.AppliedExtensions, response.Known, response.KnownExtensions)
			return
		}
	}
	t.Fatalf("the upgrade step %s did not run within 3 minutes: %s", action, last)
}

// logLoad logs the host's load averages, so a run whose timing a load spike
// spoiled can be told from its own log. A missing /proc/loadavg logs
// nothing.
// wallClock is how the matrix logs a moment, to match against the members'
// logs and stall reports.
const wallClock = "15:04:05.000"

// observed logs when a row's check began and returns what logs when it
// ended: the interval the row was judged over, to set against the members'
// stalls.
func observed(t *testing.T) func() {
	t.Helper()
	began := time.Now()
	return func() { t.Logf("checked from %s to %s", began.Format(wallClock), time.Now().Format(wallClock)) }
}

func logLoad(t *testing.T, when string) {
	t.Helper()
	if raw, err := os.ReadFile("/proc/loadavg"); err == nil {
		t.Logf("host load %s (%s): %s", when, time.Now().Format(wallClock), strings.Join(strings.Fields(string(raw))[:3], " "))
	}
}
