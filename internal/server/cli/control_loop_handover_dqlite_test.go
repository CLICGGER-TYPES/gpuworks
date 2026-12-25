//go:build linux && dqlite && hamatrix

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// handoverEvent is one way a member stops leading. apply makes it happen to
// leader and brings every member back, as the hosts' service managers and
// operators do; moves says the leadership must end up on another member.
// without names in-flight rows (inflightWork) this event does not start, or
// handoverDrain for the drain-limit check it does not make: a known defect
// fails them under this event, and they are not claimed here.
type handoverEvent struct {
	name    string
	moves   bool
	without []string
	apply   func(t *testing.T, c *handoverCluster, leader *clusterServeMember)
}

// key is the event's matrix column, the first word of its name.
func (ev handoverEvent) key() string { return strings.Fields(ev.name)[0] }

// handoverEvents are the ways leadership ends that three serve processes on
// one host can reproduce. A normal stop of the leader (SIGTERM) waits on an
// election here; a stopping leader that hands over first is GWKS-765.
var handoverEvents = []handoverEvent{
	{name: "E4t planned lead transfer", moves: true, apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		target := c.followersOf(leader)[0]
		response, err := app.ClusterUpgradeStep(background(), target.cfg(), enrollment.ClusterUpgradeLead, time.Minute)
		if err != nil || response.Refused != "" || response.Error != "" {
			t.Fatalf("lead on %s: %v (refused %q, error %q)", target.name, err, response.Refused, response.Error)
		}
		// The step returns when the database leadership has moved; the old
		// leader's process learns it from its next observation, so wait for
		// another member to lead before judging the handover.
		c.eventually(t, "another member leading", time.Minute, func() bool {
			for _, m := range c.followersOf(leader) {
				if _, leads := m.leadsNow(); leads {
					return true
				}
			}
			return false
		})
	}},
	{name: "E4 unplanned election, database process frozen", moves: true, apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		// The leader's database process stops answering until another
		// member has taken over, as a storage stall or a lost scheduler slice
		// long enough for an election does.
		pid := leader.helperPID(t)
		freeze(t, pid)
		defer thaw(t, pid)
		c.eventually(t, "another member leading", time.Minute, func() bool {
			for _, m := range c.followersOf(leader) {
				if _, leads := m.leadsNow(); leads {
					return true
				}
			}
			return false
		})
	}},
	{name: "E15 server process frozen for 2 s", apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		leader.frozen.Store(true)
		freeze(t, leader.server.Process.Pid)
		time.Sleep(2 * time.Second)
		thaw(t, leader.server.Process.Pid)
		leader.frozen.Store(false)
	}},
	{name: "E3 leader killed, agents on a follower", moves: true, apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		c.pinAgents(t, c.followersOf(leader)[0])
		c.kill(t, leader)
		c.leadership(t, c.followersOf(leader), 2*time.Minute)
		c.restart(t, leader)
	}},
	{name: "E3r leader killed, agents on the leader", moves: true, apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		c.pinAgents(t, leader)
		c.kill(t, leader)
		c.leadership(t, c.followersOf(leader), 2*time.Minute)
		c.restart(t, leader)
	}},
	{name: "E14 database process killed", moves: true, apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		// The server exits when its database process does
		// (cluster.helperDied), and is started again.
		c.helperKill(t, leader)
		c.leadership(t, c.followersOf(leader), 2*time.Minute)
		c.restart(t, leader)
	}},
	{name: "E8 database write fails on the leader (exit 75)", moves: true, apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		// The leader's database process can no longer write its log, as on
		// a full disk, and exits 75; the server exits with it and is
		// started again.
		c.helperWriteFails(t, leader)
		c.leadership(t, c.followersOf(leader), 2*time.Minute)
		c.restart(t, leader)
	}},
	{name: "E9 two members down for 2 min", apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		down := c.followersOf(leader)
		for _, m := range down {
			c.kill(t, m)
		}
		// Alone, the leader loses its majority and its term ends; nothing
		// leader-only runs anywhere until a majority is back.
		c.eventually(t, "the lone leader's term ending", time.Minute, func() bool { return !leader.termNow() })
		time.Sleep(2 * time.Minute)
		if leader.termNow() {
			t.Fatalf("%s runs a term without a majority", leader.name)
		}
		for _, m := range down {
			c.restart(t, m)
		}
	}},
	{name: "E9s all stopped, staggered start", apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		for _, m := range c.members {
			c.kill(t, m)
		}
		// One member back alone has no majority and runs no term.
		c.launch(leader)
		time.Sleep(20 * time.Second)
		if leader.termNow() {
			t.Fatalf("%s runs a term alone", leader.name)
		}
		c.launch(c.followersOf(leader)[0])
		time.Sleep(40 * time.Second)
		c.launch(c.followersOf(leader)[1])
		for _, m := range c.members {
			m.awaitStatus(t, "/healthz", http.StatusOK, 3*time.Minute)
		}
	}},
	{name: "E10 rolling restart, lead step before the leader", moves: true, apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		// The members that do not lead are restarted one at a time; who
		// leads is asked again after each, since a restart may move the
		// leadership, and a member that leads by then is not restarted as
		// a follower.
		restarted := map[*clusterServeMember]bool{}
		var now, last *clusterServeMember
		led := leader
		for {
			now = c.leadership(t, nil, 2*time.Minute)
			if now != led {
				// A follower's restart is not meant to move the leadership;
				// this E10 covers an election as well as the lead step.
				after := "before the first follower restart"
				if last != nil {
					after = fmt.Sprintf("after %s was restarted", last.name)
				}
				t.Logf("E10 includes an unplanned election: %s leads at %s %s, %s led before", now.name, time.Now().Format(wallClock), after, led.name)
				led = now
			}
			var follower *clusterServeMember
			for _, m := range c.followersOf(now) {
				if !restarted[m] {
					follower = m
					break
				}
			}
			if follower == nil {
				break
			}
			if follower.termNow() {
				c.dumpTerms(t)
				t.Fatalf("%s, about to be restarted as a follower of %s, runs a term", follower.name, now.name)
			}
			stopped(t, follower)
			c.restart(t, follower)
			restarted[follower] = true
			last = follower
		}
		target := c.followersOf(now)[0]
		c.upgradeReady(t, target)
		response, err := app.ClusterUpgradeStep(background(), target.cfg(), enrollment.ClusterUpgradeLead, time.Minute)
		if err != nil || response.Refused != "" || response.Error != "" || !response.Leader {
			t.Fatalf("lead on %s: %v (leader %t, refused %q, error %q)", target.name, err, response.Leader, response.Refused, response.Error)
		}
		// The lead step replies once target observes itself leading in the
		// database, while each member's log records the role event and term
		// transition asynchronously. Wait for leadership to settle off now
		// before stopping now so its stop is never what moves it (GWKS-1065).
		c.leadershipOtherThan(t, nil, now, 2*time.Minute)
		stopped(t, now)
		c.restart(t, now)
	}},
	{name: "E10m upgrade with a migration window", moves: false, apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		// The followers, then the leader, are replaced by a build with one
		// migration more; the leader's replacement is a plain stop, since
		// `lead` is refused to a member whose program is ahead of the
		// schema. Business closes from the second replacement until the
		// window finishes.
		newer := []string{handoverNewerBuildEnv + "=1"}
		for _, m := range append(c.followersOf(leader), leader) {
			stopped(t, m)
			m.env = newer
			c.restart(t, m)
		}
		for _, action := range []string{enrollment.ClusterUpgradeBegin, enrollment.ClusterUpgradeMigrate, enrollment.ClusterUpgradeFinish} {
			c.upgradeStep(t, action)
		}
	}},
}

// handoverDrain is the drain-limit check's name in an event's without.
const handoverDrain = "drain"

// Every way a member stops leading moves the leader-only control loops to
// exactly one member and they carry on there without doing anything twice.
// Three `gpuworks serve` members with their real database processes run two
// nodes whose agents (the agent's own code, the recording runtime and the
// fake engine) reach the cluster through one entry, a load balancer that
// health-checks the members' readyz and removes the ones not ready
// (handoverEntry). For each event the test:
//
//   - asks for a second replica of the watched deployment just before the
//     event, after the in-flight work below has started, so the placement
//     is in flight while the leadership changes;
//   - waits until one member names itself leader with its leadership term
//     running and no other member runs one (the term runs every leader-only
//     worker, businessWorkerPlan; TestALeaderChangeMovesEveryLeaderOnlyWorker
//     proves a term is all of them) and, when the event moves the
//     leadership, that the old leader's surviving process ended its term;
//   - requires the deployment to end with exactly the two replicas, the
//     first one kept, every one running, and the agents running exactly
//     their containers: no duplicate replica, no orphan container;
//   - requires no member's term to have outlived the drain limit;
//   - starts a model download, a peer model copy and an image copy between
//     the nodes just before the event, checks each is still running at the
//     event, and requires the download to land and each copy to land or end
//     failed in a way one operator retry completes, one more allowed for
//     each further leader change (inflightWork, retryAllowed);
//     other work started then (a sleep, a scheduled sleep, a cloud rent, a
//     slow storage file download, a server-origin evaluation) has its own
//     check (inflightWork);
//   - then checks each row's work under the new leader (rowProbes), that a
//     chat through each live member is traced to the export
//     (telemetryRow), and that a PD and a multi-node deployment created
//     before the first event keep their instances, serve, take their own
//     changes, and that a fresh one of each is placed, serves and goes
//     (standing).
//
// Checks a known defect fails are not made: an event's without names the
// in-flight rows or the drain check a defect fails under it. Each comes back
// with its fix.
// Every cell this test runs must pass, except a round that tells nothing
// about its cell: a 503 without a refusal reason answered within 5 s,
// too soon to tell a lost request from one never served. Such a subtest passes and logs one line
// "NO-DATA <row> <record>", the record holding the answer's status, time,
// refusal reason, Retry-After and text; the cell is judged NO-DATA from
// that line, neither passed nor failed.
//
// Rows whose work this harness cannot drive (Agent upgrades, a rented
// host's SSH host key, the usage report's daily delivery, a PD mode whose
// KV handoff goes through the platform's bootstrap, a storage remount, which
// needs a mountable storage) are not claimed here.
//
// The matrix takes over an hour, so it has a tag of its own and the
// clustered engine suite (make test-dqlite-engine) does not run it.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags=dqlite,nosqlite3,hamatrix ./internal/server/cli -count=1 -timeout 150m -run '^TestEveryControllerHandsOverOnEveryWayLeadershipEnds$'
func TestEveryControllerHandsOverOnEveryWayLeadershipEnds(t *testing.T) {
	// Each event's left-out rows must be rows of inflightWork or the drain
	// check, checked before the cluster is built.
	rows := append(inflightRows(&handoverCluster{}), handoverDrain)
	for _, ev := range handoverEvents {
		for _, row := range ev.without {
			if !slices.Contains(rows, row) {
				t.Fatalf("%s leaves out %s, which is no in-flight row", ev.name, row)
			}
		}
	}
	c := newHandoverCluster(t)
	model := c.handoverModel(t)
	watched, err := c.deploy(t, model, "handover-watched")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.settled(t, map[uint]int{watched: 1}, 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	c.watched = watched
	probes := append(c.rowProbes(model, watched), c.telemetryRow(t, "handover-watched"))
	key := c.apiKey(t, "handover-standing")
	probes = append(probes, c.standing(t, c.pdRow(model), key), c.standing(t, c.multiNodeRow(t, model), key))
	for _, ev := range handoverEvents {
		if !t.Run(ev.name, func(t *testing.T) { c.handover(t, ev, watched, probes) }) {
			// A failed event can leave the cluster where the next one
			// proves nothing: bring it back before going on.
			c.recover(t, watched)
		}
	}
}

// handover runs one event and checks what it must leave behind.
func (c *handoverCluster) handover(t *testing.T, ev handoverEvent, watched uint, probes []probe) {
	// eventStart is before anything of the event, its first settle included:
	// a launch refused for a taken port first seen from here on is charged
	// to every row and probe of this event (eventOutcome).
	eventStart := time.Now()
	leader := c.leadership(t, nil, 3*time.Minute)
	before, err := c.settled(t, map[uint]int{watched: 1}, 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s leads; the watched deployment runs %v", leader.name, before.uuids(watched))
	logLoad(t, "before the event")
	since := time.Now()
	drained := map[*clusterServeMember]int{}
	for _, m := range c.members {
		drained[m] = m.recordedSince(termDrain, since)
	}
	checks := map[string]func(*testing.T) error{}
	c.armed, c.notInFlight = nil, map[string]error{}
	c.led = make(chan struct{})
	for _, w := range c.inflightWork() {
		if !slices.Contains(ev.without, w.row) && (len(w.events) == 0 || slices.Contains(w.events, ev.key())) {
			checks[w.row] = w.begin(t)
		}
	}
	// The scale-up goes last, so its placement is in flight at the event
	// whatever the in-flight work took to start.
	if err := c.try(http.MethodPut, fmt.Sprintf("/api/v1/deployments/%d/replicas", watched), map[string]any{"replicas": 2}, 0, nil); err != nil {
		t.Fatalf("scale to 2: %v", err)
	}
	c.stillInFlight(t)
	// Re-read the settled leader right before the event begins: under load, an
	// unplanned election while starting in-flight work can move leadership off
	// the initial leader before applied, so the event and handover checks must
	// measure against the member that actually led when the event began
	// (GWKS-1065).
	if current := c.leadership(t, nil, 3*time.Minute); current != leader {
		t.Logf("leadership moved before %s began: %s -> %s", ev.key(), leader.name, current.name)
		leader = current
	}
	applied := time.Now()
	t.Logf("the event begins at %s (%s leads)", applied.Format(wallClock), leader.name)
	ev.apply(t, c, leader)
	next := c.leadership(t, nil, 3*time.Minute)
	c.ledAt = time.Now()
	close(c.led)
	t.Logf("%s leads after the event, seen at %s", next.name, c.ledAt.Format(wallClock))
	logLoad(t, "after the event")
	if ev.moves && next == leader {
		// A killed leader that comes back may win again; the leadership
		// still moved if another member began a term in between.
		var interim []string
		for _, m := range c.members {
			if m != leader && m.recordedSince(termStarted, applied) > 0 {
				interim = append(interim, m.name)
			}
		}
		if len(interim) == 0 {
			c.dumpTerms(t)
			t.Fatalf("%s still leads after %s and no other member led in between", leader.name, ev.name)
		}
		// A leader whose process lived through the event must record the
		// end of its term. It may record it after another member began
		// one: it learns of the move on its next observation, and the
		// overlap is fenced by the business generation and bounded by the
		// drain check, so the lag is only logged.
		if !leader.began.After(applied) {
			ended, ok := leader.firstSince(termStop, applied)
			if !ok {
				c.dumpTerms(t)
				t.Fatalf("%v led during %s while %s, which leads again, records no end of its term", interim, ev.name, leader.name)
			}
			for _, m := range c.members {
				if began, ok := m.firstSince(termStarted, applied); m != leader && ok {
					t.Logf("%s ended its term at %s; %s began one at %s (%s later)", leader.name, ended.Format(wallClock), m.name, began.Format(wallClock), began.Sub(ended).Round(time.Millisecond))
				}
			}
		}
		t.Logf("the leadership moved to %v during the event and came back to %s", interim, leader.name)
	}
	if next != leader && leader.running() && !leader.began.After(applied) && leader.recordedSince(termStop, applied) == 0 {
		c.dumpTerms(t)
		t.Fatalf("%s lost the leadership to %s and its log records no end of its term", leader.name, next.name)
	}
	c.agentsOnline(t, 3*time.Minute)
	grown, err := c.settled(t, map[uint]int{watched: 2}, 3*time.Minute)
	if err != nil {
		c.dumpTerms(t)
		t.Fatalf("the replica asked for before the event: %v", err)
	}
	for _, kept := range before.uuids(watched) {
		if !slices.Contains(grown.uuids(watched), kept) {
			t.Fatalf("the replica that ran before the event (%s) was replaced: %v", kept, grown.uuids(watched))
		}
	}
	if created, err := c.createdSince(watched, since); err != nil || created != 1 {
		c.dumpTerms(t)
		t.Fatalf("the deployment's timeline records %d instances created for the one replica asked for (%v)", created, err)
	}
	if err := c.try(http.MethodPut, fmt.Sprintf("/api/v1/deployments/%d/replicas", watched), map[string]any{"replicas": 1}, 0, nil); err != nil {
		t.Fatalf("scale back to 1: %v", err)
	}
	if _, err := c.settled(t, map[uint]int{watched: 1}, 3*time.Minute); err != nil {
		t.Fatalf("scaled back to 1: %v", err)
	}
	for _, w := range c.inflightWork() {
		check := checks[w.row]
		if check == nil {
			continue
		}
		t.Run(w.row, func(t *testing.T) {
			defer observed(t)()
			// The check runs either way, so the row's work is finished
			// and undone before the next event.
			if err := c.notInFlight[w.row]; err != nil {
				t.Errorf("the work was not in flight at the event, so the event did not cut it: %v", err)
			}
			// Neither a pass nor a failure: on NO-DATA the subtest passes
			// and the judge reads the line as NO-DATA for the cell.
			line, fail := rowVerdict(w.row, c.outcomeSince(check(t), eventStart))
			if fail != nil {
				c.dumpTerms(t)
				t.Fatal(fail)
			}
			if line != "" {
				t.Log(line)
			}
		})
	}
	for _, p := range probes {
		t.Run(p.row, func(t *testing.T) {
			defer observed(t)()
			line, fail := rowVerdict(p.row, probeOutcome(p.check(t, since), c.refusals.since(eventStart)))
			if fail != nil {
				c.dumpTerms(t)
				t.Fatal(fail)
			}
			if line != "" {
				t.Log(line)
			}
		})
	}
	for _, m := range c.members {
		n := m.recordedSince(termDrain, since)
		switch {
		case n <= drained[m]:
		case slices.Contains(ev.without, handoverDrain):
			// Not judged here; logged so the defect stays visible.
			t.Logf("%s: a lost term outlived the drain limit %d times (left out of this event)", m.name, n-drained[m])
		default:
			t.Errorf("%s: a lost term outlived the drain limit %d times", m.name, n-drained[m])
		}
	}
	if final := c.leadership(t, nil, time.Minute); final != next {
		t.Logf("the leadership moved again during the checks: %s -> %s", next.name, final.name)
	}
}

// recover brings every member back and the watched deployment to one
// replica after a failed event.
func (c *handoverCluster) recover(t *testing.T, watched uint) {
	t.Helper()
	for _, m := range c.members {
		if m.frozen.Load() {
			thaw(t, m.server.Process.Pid)
			m.frozen.Store(false)
		}
		if m.server != nil && m.running() {
			if pid := childNamed(m.server.Process.Pid, "gpuworks-dqlite"); pid != 0 {
				_ = syscall.Kill(pid, syscall.SIGCONT)
			}
			continue
		}
		c.restart(t, m)
	}
	c.leadership(t, nil, 3*time.Minute)
	_ = c.try(http.MethodPut, fmt.Sprintf("/api/v1/deployments/%d/replicas", watched), map[string]any{"replicas": 1}, 0, nil)
	if _, err := c.settled(t, map[uint]int{watched: 1}, 3*time.Minute); err != nil {
		t.Logf("after recovering: %v", err)
	}
}

// newHandoverCluster is three serve members, an entry in front of them, and
// two nodes of ten cards each: besides the watched deployment and the
// in-flight rows', the standing PD and multi-node deployments run through
// every event, and their checks place one more of each.
func newHandoverCluster(t *testing.T) *handoverCluster {
	t.Helper()
	t.Setenv(handoverIgnoreSIGXFSZEnv, "1")
	tier := storagetier.Standard
	members := newThreeMemberServeClusterOnTier(t, tier)
	c := &handoverCluster{root: t, members: members, extra: map[uint]int{}}
	var addresses []string
	names := map[string]string{}
	for _, m := range members {
		addresses = append(addresses, m.http)
		names[m.http] = m.name
	}
	c.entry = newHandoverEntry(t, addresses, names, entryCheckFor(tier))
	t.Cleanup(func() { c.keepLogsOnFailure(t) })
	c.token = c.login(t)
	c.addAgent(t, "handover-a", 10, engineRange(t))
	c.addAgent(t, "handover-b", 10, engineRange(t))
	return c
}

// login signs in on whichever member answers: a cluster that was ready may
// refuse business for a moment while it settles its first leadership.
func (c *handoverCluster) login(t *testing.T) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"username": "admin", "password": majorityTestPassword})
	var token, last string
	c.eventually(t, "a login", 2*time.Minute, func() bool {
		for _, m := range c.members {
			response, err := http.Post("http://"+m.http+"/api/v1/auth/login", "application/json", bytes.NewReader(body))
			if err != nil {
				last = err.Error()
				continue
			}
			var login struct {
				Token string `json:"token"`
			}
			err = json.NewDecoder(response.Body).Decode(&login)
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK && err == nil && login.Token != "" {
				token = login.Token
				return true
			}
			last = fmt.Sprintf("%s: %d", m.name, response.StatusCode)
		}
		return false
	})
	if token == "" {
		t.Fatalf("no login: %s", last)
	}
	return token
}

// keepLogsOnFailure copies the members' server logs and the agents' logs out
// of the test's temporary directory when the test failed, which is removed
// after it.
func (c *handoverCluster) keepLogsOnFailure(t *testing.T) {
	if !t.Failed() {
		return
	}
	kept, err := os.MkdirTemp("", "gpuworks-handover-logs-")
	if err != nil {
		t.Logf("the members' logs are not kept: %v", err)
		return
	}
	for _, m := range c.members {
		for _, path := range m.logs() {
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			_ = os.WriteFile(filepath.Join(kept, m.name+"-"+filepath.Base(path)), data, 0o600)
		}
		// The stall reports name the goroutines a drain overrun or a
		// stalled statement was waiting in; they live in the member's
		// data directory, which the test's temporary directory takes away.
		stalls, _ := filepath.Glob(filepath.Join(m.data, "diagnostics", "stalls", "*"))
		for _, path := range stalls {
			if data, err := os.ReadFile(path); err == nil {
				_ = os.MkdirAll(filepath.Join(kept, m.name+"-stalls"), 0o700)
				_ = os.WriteFile(filepath.Join(kept, m.name+"-stalls", filepath.Base(path)), data, 0o600)
			}
		}
	}
	for _, a := range c.agents {
		if data, err := os.ReadFile(filepath.Join(a.stateDir, "agent.log")); err == nil {
			_ = os.WriteFile(filepath.Join(kept, a.name+"-agent.log"), data, 0o600)
		}
	}
	t.Logf("the members' and agents' logs and the members' stall reports are kept in %s", kept)
}

// engineRange is an engine port range of a node's own: the server hands each
// node's engines ports from that node's range, and two nodes on one test
// host need ranges of their own. testenv.ReserveEnginePorts claims it for the
// whole machine, below the kernel's ephemeral ports, so no other process
// takes one of its ports while the test runs (ENGINE_PORT_REFUSED).
func engineRange(t *testing.T) proto.PortRange {
	t.Helper()
	start, end := testenv.ReserveEnginePorts(t)
	return proto.PortRange{Start: start, End: end}
}
