//go:build linux && dqlite

package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/testenv/testport"
)

const majorityTestPassword = "gpuworks-test-password-2026"

// clusterServeMember is one member of a three-member control plane run as
// `gpuworks serve` processes on loopback addresses.
type clusterServeMember struct {
	name                         string
	data, http, enroll, database string
	server                       *exec.Cmd
	exited                       chan error
	log                          string
	// frozen is set while a test holds the server process stopped.
	frozen atomic.Bool
	// began is when the member's server process last started.
	began time.Time
	// env is added to the environment of the member's next starts.
	env []string
}

func newClusterServeMember(t *testing.T, name string) *clusterServeMember {
	t.Helper()
	data := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	return &clusterServeMember{name: name, data: data, http: testport.Address(t), enroll: testport.Address(t), database: testport.Address(t), log: filepath.Join(filepath.Dir(data), "server.log")}
}

func (m *clusterServeMember) cfg() app.Config {
	return app.Config{DataDir: m.data, DBPath: filepath.Join(m.data, "gpuworks.db")}
}

// start runs `gpuworks serve` on the member's data directory.
func (m *clusterServeMember) start(t *testing.T) {
	t.Helper()
	m.server = exec.Command(os.Args[0], "serve", "--data", m.data, "--db", filepath.Join(m.data, "gpuworks.db"), "--addr", m.http, "--log-file", m.log, "--recovery-enabled=false")
	m.server.Env = append(append(os.Environ(), serveStopChildEnv+"=1", "GPUWORKS_ADMIN_PASSWORD="+majorityTestPassword), m.env...)
	output, err := os.OpenFile(m.log+".out", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = output.Close() })
	m.server.Stdout, m.server.Stderr = output, output
	m.began = time.Now()
	if err := m.server.Start(); err != nil {
		t.Fatal(err)
	}
	m.exited = make(chan error, 1)
	server := m.server
	exited := m.exited
	go func() { exited <- server.Wait() }()
	t.Cleanup(func() {
		if server.ProcessState == nil {
			_ = server.Process.Kill()
			<-exited
		}
	})
}

// stop sends SIGTERM and waits at most within for the exit, returning the
// exit and how long it took.
func (m *clusterServeMember) stop(t *testing.T, within time.Duration) (error, time.Duration) {
	t.Helper()
	began := time.Now()
	if err := m.server.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-m.exited:
		// Put the exit back: running reads it to tell a stopped member.
		m.exited <- err
		return err, time.Since(began)
	case <-time.After(within):
		_ = m.server.Process.Signal(syscall.SIGQUIT)
		select {
		case <-m.exited:
		case <-time.After(5 * time.Second):
		}
		m.dump(t)
		t.Fatalf("%s did not exit within %s of SIGTERM", m.name, within)
		return nil, 0
	}
}

func (m *clusterServeMember) dump(t *testing.T) {
	t.Helper()
	logged, _ := os.ReadFile(m.log)
	output, _ := os.ReadFile(m.log + ".out")
	t.Logf("%s server log:\n%s\n%s output:\n%s", m.name, logged, m.name, output)
}

// setupLogLines is how much of each member's server log and output a
// failed cluster setup shows.
const setupLogLines = 200

// dumpTail logs the last lines of m's server log and process output, or
// says that it has none yet.
func (m *clusterServeMember) dumpTail(t *testing.T, lines int) {
	t.Helper()
	for _, f := range []struct{ what, path string }{{"server log", m.log}, {"output", m.log + ".out"}} {
		raw, err := os.ReadFile(f.path)
		if err != nil {
			t.Logf("%s %s: %v", m.name, f.what, err)
			continue
		}
		tail := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
		if len(tail) > lines {
			tail = tail[len(tail)-lines:]
		}
		t.Logf("%s %s, last %d lines:\n%s", m.name, f.what, len(tail), strings.Join(tail, "\n"))
	}
}

func (m *clusterServeMember) get(path string) (int, error) {
	client := &http.Client{Timeout: 3 * time.Second}
	response, err := client.Get("http://" + m.http + path)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	return response.StatusCode, nil
}

// await polls until ok holds, failing the test with the member's log after
// bound.
func (m *clusterServeMember) await(t *testing.T, what string, bound time.Duration, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(bound); ; {
		select {
		case err := <-m.exited:
			m.exited <- err
			m.dump(t)
			t.Fatalf("%s exited while waiting for %s: %v", m.name, what, err)
		default:
		}
		if ok() {
			return
		}
		if time.Now().After(deadline) {
			m.dump(t)
			t.Fatalf("%s: %s did not happen within %s", m.name, what, bound)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (m *clusterServeMember) awaitStatus(t *testing.T, path string, want int, bound time.Duration) {
	t.Helper()
	m.await(t, fmt.Sprintf("%s answering %d", path, want), bound, func() bool {
		status, err := m.get(path)
		return err == nil && status == want
	})
}

func (m *clusterServeMember) login(t *testing.T) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"username": "admin", "password": majorityTestPassword})
	response, err := http.Post("http://"+m.http+"/api/v1/auth/login", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var login struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(response.Body).Decode(&login); err != nil || response.StatusCode != http.StatusOK || login.Token == "" {
		t.Fatalf("login on %s: %d %v", m.name, response.StatusCode, err)
	}
	return login.Token
}

// invite asks the seed's enrollment endpoint for an invitation of joiner.
func (m *clusterServeMember) invite(t *testing.T, token string, joiner *clusterServeMember) dto.ClusterInvitationResponse {
	t.Helper()
	ca, err := os.ReadFile(filepath.Join(m.data, "cluster-enrollment", "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("cluster CA unavailable")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	body, _ := json.Marshal(map[string]any{"valid_for_seconds": 3600, "authorized_enrollment_origin": "https://" + joiner.enroll})
	request, _ := http.NewRequest(http.MethodPost, "https://"+m.enroll+"/api/v1/cluster/invitations", bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var invitation dto.ClusterInvitationResponse
	if err := json.NewDecoder(response.Body).Decode(&invitation); err != nil || response.StatusCode != http.StatusCreated {
		t.Fatalf("invitation for %s: %d %v", joiner.name, response.StatusCode, err)
	}
	return invitation
}

// join runs the join steps of `cluster-join` for m and returns the running
// session, which keeps the member's database node up until it serves.
func (m *clusterServeMember) join(t *testing.T, ctx context.Context, invitation dto.ClusterInvitationResponse) *app.ClusterRaftSession {
	t.Helper()
	token := filepath.Join(filepath.Dir(m.data), "invite.token")
	if err := os.WriteFile(token, []byte(invitation.Token), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := m.cfg()
	target := app.ClusterJoinTarget{ClusterID: invitation.ClusterID, CAFingerprint: invitation.CAFingerprint, Protocol: invitation.Protocol,
		EnrollmentURL: invitation.EnrollmentURL, EnrollmentOrigin: "https://" + m.enroll, EnrollmentListen: m.enroll, Address: m.database}
	steps := []struct {
		name string
		run  func() error
	}{
		{"prepare", func() error { _, err := app.PrepareClusterJoin(ctx, cfg, target); return err }},
		{"materials", func() error { _, err := app.ReceiveClusterMaterials(ctx, cfg, target, invitation.Token); return err }},
		{"transport policy", func() error { return app.ReceiveClusterTransportPolicy(ctx, cfg, target) }},
		{"catalog", func() error { return app.ReceiveClusterCatalog(ctx, cfg, target) }},
		{"transport", func() error { return app.VerifyClusterJoinTransport(ctx, cfg, target) }},
		{"origin", func() error { return app.RegisterClusterJoinOrigin(ctx, cfg, target) }},
	}
	for _, step := range steps {
		if err := step.run(); err != nil {
			t.Fatalf("%s join %s: %v", m.name, step.name, err)
		}
	}
	session, _, err := app.JoinCluster(ctx, cfg, target)
	if err != nil {
		t.Fatalf("%s join: %v", m.name, err)
	}
	return session
}

// requireServeDatabaseHelper skips without the database helper, and fails
// without it under GPUWORKS_TEST_STRICT=1.
func requireServeDatabaseHelper(t *testing.T) {
	t.Helper()
	if path := os.Getenv(cluster.HelperBinaryEnv); path != "" {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return
		}
	}
	if os.Getenv("GPUWORKS_TEST_STRICT") == "1" {
		t.Fatalf("%s must name the gpuworks-dqlite executable", cluster.HelperBinaryEnv)
	}
	t.Skipf("%s does not name the gpuworks-dqlite executable", cluster.HelperBinaryEnv)
}

// newThreeMemberServeCluster installs three members the way the cluster
// installation does (seed, invitations, joins, the seed's second start) and
// waits until each one serves business.
func newThreeMemberServeCluster(t *testing.T) []*clusterServeMember {
	t.Helper()
	return newThreeMemberServeClusterOnTier(t, storagetier.Standard)
}

// newThreeMemberServeClusterOnTier is newThreeMemberServeCluster with the
// cluster installed on tier: the seed records it, and the joiners take it
// from the cluster.
func newThreeMemberServeClusterOnTier(t *testing.T, tier storagetier.Tier) []*clusterServeMember {
	t.Helper()
	requireServeDatabaseHelper(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	members := []*clusterServeMember{newClusterServeMember(t, "seed"), newClusterServeMember(t, "second"), newClusterServeMember(t, "third")}
	// A setup that fails, at whichever step, shows what every member logged:
	// a join refused by the seed, or a member that never answers, is
	// explained by the other members' logs as often as by its own.
	defer func() {
		if t.Failed() {
			for _, m := range members {
				m.dumpTail(t, setupLogLines)
			}
		}
	}()
	seed := members[0]
	seed.start(t)
	seed.awaitStatus(t, "/healthz", http.StatusOK, 2*time.Minute)
	if err, _ := seed.stop(t, time.Minute); err != nil {
		seed.dump(t)
		t.Fatalf("the single member stopped with %v", err)
	}
	if _, err := app.InitializeEnrollmentWithTier(ctx, seed.cfg(), seed.enroll, "https://"+seed.enroll, tier); err != nil {
		t.Fatal(err)
	}
	if _, err := app.ActivateDatabaseAddress(ctx, seed.cfg(), seed.database); err != nil {
		t.Fatal(err)
	}
	seed.start(t)
	seed.awaitStatus(t, "/api/v1/readyz", http.StatusOK, 2*time.Minute)
	token := seed.login(t)
	var sessions []*app.ClusterRaftSession
	for _, joiner := range members[1:] {
		sessions = append(sessions, joiner.join(t, ctx, seed.invite(t, token, joiner)))
	}
	for i, joiner := range members[1:] {
		if err := sessions[i].Close(); err != nil {
			t.Fatalf("closing %s's join: %v", joiner.name, err)
		}
		joiner.start(t)
	}
	// The seed opened its database as a single member; it is a member like
	// the others from its next start.
	if err, _ := seed.stop(t, time.Minute); err != nil {
		seed.dump(t)
		t.Fatalf("the seed stopped with %v", err)
	}
	seed.start(t)
	for _, m := range members {
		m.awaitStatus(t, "/api/v1/readyz", http.StatusOK, 3*time.Minute)
	}
	return members
}

// stopBudget is the server unit's TimeoutStopSec less the helper's own stop
// wait: a requested stop must reach the helper's stop with time left for it.
const stopBudget = 15 * time.Second

// A member asked to stop after the other two are gone, so with no majority
// left, ends its own shutdown and exits 0 within the unit's stop
// budget, its database helper stopped by the server rather than killed
// (GWKS-710). It used to wait on replicated writes that cannot commit, exit
// 1 after 15.5 s, and leave the helper for systemd to SIGKILL.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags=dqlite,nosqlite3 ./internal/server/cli -count=1 -run '^TestServeStopWithoutAMajority'
func TestServeStopWithoutAMajorityExitsCleanly(t *testing.T) {
	stopLeaderWithoutAMajority(t, storagetier.Standard, newThreeMemberServeCluster(t))
}

// The same stop on a cluster installed on the slow-storage tier run at
// 160 ms, the timing of the hosts where it was found: the election timer
// is then 2.4 to 4.8 s, so each leader search the stop gives up costs
// seconds, not the standard tier's 150 to 300 ms. The member must still exit
// 0 within the unit's stop budget, with its business generation drained (the
// leadership term and every business worker ended) and its helper stopped on
// the interrupt. Before the stop's leader waits had one end for the whole
// stop, each write the drain made after the first one given up still asked
// for a leader for a full shortest election timer, one after the other, and
// the generation ran out of its 10 s bound: exit 1 after 15 s, the helper
// SIGKILLed.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags=dqlite,nosqlite3 ./internal/server/cli -count=1 -run '^TestServeStopWithoutAMajorityExitsCleanlyOnSlowStorage$'
func TestServeStopWithoutAMajorityExitsCleanlyOnSlowStorage(t *testing.T) {
	const tier storagetier.Tier = "slow-storage@160ms"
	stopLeaderWithoutAMajority(t, tier, newThreeMemberServeClusterOnTier(t, tier))
}

// stopCutMargin is how much later than its deadline, beyond
// cluster.StopCutLateness, the test accepts the first call the stop gave up:
// the signal's delivery and the stop's start before its deadline is set, a
// poll that a loaded runner schedules late, and the caller that logs the
// failure. One second is twenty polls and still well short of the stop's
// end, three seconds after the deadline, where a stop whose deadline cut
// nothing gives its calls up.
const stopCutMargin = time.Second

// logTimeResolution is the precision of the server log's timestamps
// (milliseconds): a line may carry a time up to that much before the moment
// it records.
const logTimeResolution = time.Millisecond

// stopLeaderWithoutAMajority stops the three members as the full stop on
// the hosts does, the leader last and alone, and requires its clean exit,
// with the calls that waited for a database leader given up at the stop's
// deadline (ADR 0112 decision 9).
func stopLeaderWithoutAMajority(t *testing.T, tier storagetier.Tier, members []*clusterServeMember) {
	t.Helper()
	// The member that leads the database is the one stopped last, as on the
	// hosts. Any member may lead once the three have formed (the seed's
	// second start can hand the leadership on), so the test finds it. One
	// follower stops in order; the other is lost abruptly, as a host that
	// fails is, and the leader is asked to stop once its database has
	// stepped down for want of a majority. Had the last two stopped in
	// order, the leader could hand over or drain while a majority still
	// existed and its stop would prove nothing (on code without the stop
	// deadline such a stop exits 0 in tens of milliseconds about half the
	// time).
	//
	// What the stop gives up is the calls of the workers every member runs
	// that wait for a leader when the stop begins: the scheduling activity's
	// last flush and the gateway's route table read the replicated database
	// as they stop, and the metering writer's final flushes try its final
	// token write, which marks it done (ADR 0103). Since the leader-only
	// workers end with the leadership term (GWKS-784), the step-down ends the
	// term, and the term's last writes end within its final-write limit. This
	// fixture has no agent, and no other worker every member runs makes a
	// replicated write at stop, so every write in the stop window other than
	// the final token write would be a term write (decision 9 of ADR 0112
	// gives up the every-member workers' stop writes too, and a fixture with
	// an agent would have more). The stop's summary counts the final token
	// writes apart, so the rest are the term's. On a tier where the term's
	// limit is shorter than the stop's deadline, then, no term write is left
	// for the stop to give up, and none may be; on a tier where it is longer,
	// a term write may still wait when the deadline comes and is given up
	// there. The final token write is given up at most once, on every tier,
	// because no leader exists at the stop: its BEGIN is never sent, so every
	// final flush that tries it fails as not sent, and once the stop gave it
	// up as not sent the writer makes no further final write in that stop.
	// That holds only for a not-sent write: after an unknown outcome or an
	// ordinary rollback the next final flush writes again.
	stopDeadline, termFinalWrite := app.MemberStopTiming(tier)
	last, followers := leaderWithTermRunning(t, members, 2*time.Minute)
	second, third := followers[0], followers[1]
	if err, took := second.stop(t, time.Minute); err != nil {
		second.dump(t)
		t.Fatalf("%s stopped with a majority left exited %v after %s", second.name, err, took)
	}
	if leader, leads := memberLeads(last); !leads {
		last.dump(t)
		t.Fatalf("%s no longer leads after a follower stopped in order (last seen leader %d)", last.name, leader)
	}
	before := logSize(t, last)
	if err := third.server.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-third.exited:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not exit on SIGKILL", third.name)
	}
	awaitSteppedDown(t, last, before, 30*time.Second)
	if status, err := last.get("/api/v1/readyz"); err != nil || status != http.StatusOK {
		t.Logf("readyz of the last member when it is stopped: %d %v", status, err)
	}
	stopFrom := logSize(t, last)
	stopAt := time.Now()
	err, took := last.stop(t, 40*time.Second)
	logged, _ := os.ReadFile(last.log)
	var exit *exec.ExitError
	if err != nil {
		last.dump(t)
		if errors.As(err, &exit) {
			t.Fatalf("the member stopped without a majority exited %d after %s, want 0", exit.ExitCode(), took)
		}
		t.Fatalf("the member stopped without a majority: %v after %s", err, took)
	}
	if took > stopBudget {
		t.Logf("server log:\n%s", logged)
		t.Fatalf("the member stopped without a majority took %s, want at most %s", took, stopBudget)
	}
	stopped := false
	for _, line := range strings.Split(string(logged), "\n") {
		if strings.Contains(line, `msg="database node stopped"`) && strings.Contains(line, "exit=interrupt") {
			stopped = true
		}
	}
	if !stopped {
		t.Fatalf("no record of the server stopping its database helper on the interrupt:\n%s", logged)
	}
	// The stop gave calls up for want of a leader, and the first of them at
	// its deadline: not before it (the deadline cut nothing early), and not
	// only at the stop's end or never (the deadline cut what waited). Without
	// that, a fast exit proves nothing about the deadline.
	summary, ok := stopSummary(string(logged[stopFrom:]))
	if !ok {
		t.Fatalf("the stop without a majority logged no summary of the calls it gave up:\n%s", logged)
	}
	if summary.readsNotSent == 0 {
		t.Fatalf("the stop without a majority gave no read up (%+v):\n%s", summary, logged)
	}
	first, ok := firstGivenUp(string(logged[stopFrom:]))
	if !ok {
		t.Fatalf("no call of the stop without a majority failed as given up at its deadline:\n%s", logged)
	}
	earliest := stopAt.Add(stopDeadline - logTimeResolution)
	latest := stopAt.Add(stopDeadline + cluster.StopCutLateness + stopCutMargin)
	if first.Before(earliest) || first.After(latest) {
		t.Fatalf("the stop gave its first call up %s after it began, want within [%s, %s]:\n%s",
			first.Sub(stopAt), stopDeadline, stopDeadline+cluster.StopCutLateness+stopCutMargin, logged)
	}
	// Writes: every write in this fixture's stop window other than the
	// final token write is a term write (no agent, and no other
	// every-member worker writes the replicated database at stop). Where
	// the term's final-write limit ends before the stop's deadline, the
	// term's writes were over before the deadline and none is left to give
	// up; where it does not, one may be, and is allowed. At most one final
	// token write is given up because no leader exists at this stop: BEGIN
	// is never sent, every final flush is not sent, and the writer makes no
	// further final write once one was not sent. After an unknown outcome or
	// an ordinary rollback the next final flush would write again.
	if termFinalWrite < stopDeadline && summary.otherWrites() != 0 {
		t.Fatalf("the stop gave term writes up (%+v) although the term's final writes (%s) end before the stop's deadline (%s):\n%s",
			summary, termFinalWrite, stopDeadline, logged)
	}
	if summary.finalUsageWrites() > 1 {
		t.Fatalf("the stop gave the final token write up %d times (%+v), want at most once:\n%s",
			summary.finalUsageWrites(), summary, logged)
	}
	t.Logf("the stop gave its first call up %s after it began; summary %+v", first.Sub(stopAt), summary)
	// Exit 0 already means the business generation drained in time; say so
	// in the log's own words, so a failure names the step that ran out.
	if strings.Contains(string(logged), "stop joined business generation") || strings.Contains(string(logged), "close server resources") {
		t.Fatalf("the business generation of the member stopped without a majority did not drain:\n%s", logged)
	}
	// The follower stopped in order while a majority existed gave nothing up.
	if orderly, _ := os.ReadFile(second.log); strings.Contains(string(orderly), "of the stopping member") || strings.Contains(string(orderly), "gave up database calls") {
		t.Fatalf("%s, stopped with a majority, gave up database calls:\n%s", second.name, orderly)
	}
	t.Logf("the member stopped without a majority exited 0 after %s", took)
}

// steppedDown is a role event that says a member's database lost its
// leadership for want of a majority: the leader stepping down, or its
// elections failing for want of votes. Both carry a reason, so the log's
// throttle keeps them apart from other role events.
var steppedDown = regexp.MustCompile(`msg="cluster database role event".* event=(step_down reason=no_majority_contact|election_retry reason=no_majority_of_votes)`)

// logSize is the length of m's log now.
func logSize(t *testing.T, m *clusterServeMember) int {
	t.Helper()
	logged, err := os.ReadFile(m.log)
	if err != nil {
		t.Fatal(err)
	}
	return len(logged)
}

// awaitSteppedDown waits until m's log, past its first from bytes, records
// that its database lost its leadership for want of a majority.
func awaitSteppedDown(t *testing.T, m *clusterServeMember, from int, bound time.Duration) {
	t.Helper()
	deadline := time.Now().Add(bound)
	for {
		logged, _ := os.ReadFile(m.log)
		if len(logged) > from && steppedDown.Match(logged[from:]) {
			return
		}
		if time.Now().After(deadline) {
			m.dump(t)
			t.Fatalf("%s recorded no step-down for want of a majority within %s", m.name, bound)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// leaderChange is a member's "cluster database leader changed" record: the
// leader it named and whether that is this member.
var leaderChange = regexp.MustCompile(`msg="cluster database leader changed".* new_leader=(\d+) .*this_member=(\d+) leads=(true|false)`)

// termStarted is the record of a member's leadership term starting its
// leader-only work.
var termStarted = regexp.MustCompile(`msg="(re)?starting controller on local database leader"`)

// memberLeads is the leader member m last recorded, and whether m is it.
func memberLeads(m *clusterServeMember) (uint64, bool) {
	logged, _ := os.ReadFile(m.log)
	matches := leaderChange.FindAllSubmatch(logged, -1)
	if len(matches) == 0 {
		return 0, false
	}
	last := matches[len(matches)-1]
	leader, _ := strconv.ParseUint(string(last[1]), 10, 64)
	return leader, string(last[3]) == "true"
}

// termRunning reports whether m's log shows its leadership term started
// after the last leader change it recorded.
func termRunning(m *clusterServeMember) bool {
	logged, _ := os.ReadFile(m.log)
	changes := leaderChange.FindAllIndex(logged, -1)
	starts := termStarted.FindAllIndex(logged, -1)
	return len(changes) > 0 && len(starts) > 0 && starts[len(starts)-1][0] > changes[len(changes)-1][0]
}

// leaderWithTermRunning waits until every member names the same leader, that
// member says it leads, and its log shows its leadership term started after
// it last saw a leader change; it returns that member and the other two.
func leaderWithTermRunning(t *testing.T, members []*clusterServeMember, bound time.Duration) (*clusterServeMember, []*clusterServeMember) {
	t.Helper()
	deadline := time.Now().Add(bound)
	for {
		var leader *clusterServeMember
		var followers []*clusterServeMember
		names := map[uint64]bool{}
		for _, m := range members {
			id, leads := memberLeads(m)
			names[id] = true
			if leads {
				leader = m
			} else {
				followers = append(followers, m)
			}
		}
		if leader != nil && len(followers) == 2 && len(names) == 1 && !names[0] && termRunning(leader) {
			t.Logf("%s leads the database with its leadership term running", leader.name)
			return leader, followers
		}
		if time.Now().After(deadline) {
			for _, m := range members {
				id, leads := memberLeads(m)
				t.Logf("%s names leader %d (leads %t, term running %t)", m.name, id, leads, termRunning(m))
			}
			t.Fatalf("no member led the database with its leadership term running within %s", bound)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
