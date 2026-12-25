//go:build linux && dqlite

package app_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/testenv"
	"gpuworks.ai/gpuworks/internal/testenv/testport"
)

func requireServedDatabaseHelper(t *testing.T) {
	t.Helper()
	path := os.Getenv("GPUWORKS_DQLITE_BIN")
	if info, err := os.Stat(path); path != "" && err == nil && info.Mode().IsRegular() {
		return
	}
	if os.Getenv("GPUWORKS_TEST_STRICT") == "1" {
		t.Fatal("GPUWORKS_DQLITE_BIN must name the gpuworks-dqlite executable")
	}
	t.Skip("GPUWORKS_DQLITE_BIN does not name the gpuworks-dqlite executable")
}

// servedMember is one member of a three-member control plane served in
// this process, as `gpuworks serve` serves it: an App on its own data
// directory, with its own database process, HTTP, enrollment and database
// addresses. The test reaches it only as a client does, over HTTP.
type servedMember struct {
	name             string
	cfg              app.Config
	enroll, database string
	log              string
	app              *app.App
	stopRun          context.CancelFunc
	done             chan error
	token            string
	// refused are the refusals this member answered with a 503, as
	// "<refusal header> <code>", in order; a test reads them to tell a lapse
	// that was retried from a refusal it must not see.
	refusedMu sync.Mutex
	refused   []string
}

// noteRefusal records a 503 answer of m.
func (m *servedMember) noteRefusal(response *http.Response, body []byte) {
	var answer struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(body, &answer)
	m.refusedMu.Lock()
	m.refused = append(m.refused, response.Header.Get(proto.RefusalHeader)+" "+answer.Code)
	m.refusedMu.Unlock()
}

// refusals returns the refusals m answered since the last call, and forgets
// them.
func (m *servedMember) refusals() []string {
	m.refusedMu.Lock()
	defer m.refusedMu.Unlock()
	out := m.refused
	m.refused = nil
	return out
}

// ports is the engine port range every member allocates from (any of them
// may lead), reserved for the test so no other process on the machine holds
// one of its ports.
func newServedMember(t *testing.T, name string, ports proto.PortRange) *servedMember {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	m := &servedMember{name: name, enroll: testport.Address(t), database: testport.Address(t), log: filepath.Join(filepath.Dir(dir), "server.log"),
		cfg: app.Config{DataDir: dir, DBPath: filepath.Join(dir, "gpuworks.db"), Addr: testport.Address(t), AdminUser: "admin", AdminPassword: testenv.AdminPassword, EnginePorts: ports}}
	t.Cleanup(func() {
		if t.Failed() {
			logged, _ := os.ReadFile(m.log)
			if len(logged) > 64<<10 {
				logged = logged[len(logged)-64<<10:]
			}
			t.Logf("%s server log (tail):\n%s", m.name, logged)
		}
	})
	return m
}

func (m *servedMember) base() string { return "http://" + m.cfg.Addr }

// seed makes m the first member, as the installation does: the database
// exists, then it gets the cluster's enrollment identity and its database
// address.
func (m *servedMember) seed(t *testing.T) {
	t.Helper()
	created, err := app.New(m.cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if err := created.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	if _, err := app.InitializeEnrollment(ctx, m.cfg, m.enroll, "https://"+m.enroll); err != nil {
		t.Fatal(err)
	}
	if _, err := app.ActivateDatabaseAddress(ctx, m.cfg, m.database); err != nil {
		t.Fatal(err)
	}
}

// start serves the member and returns once its business answers.
func (m *servedMember) start(t *testing.T) {
	t.Helper()
	m.run(t)
	m.awaitReady(t)
}

// run serves the member.
func (m *servedMember) run(t *testing.T) {
	t.Helper()
	file, err := os.OpenFile(m.log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	a, err := app.New(m.cfg, slog.New(slog.NewTextHandler(file, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatalf("%s: %v", m.name, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	m.app, m.stopRun, m.done, m.token = a, cancel, done, ""
	t.Cleanup(func() {
		if m.app == a {
			m.stop(t)
		}
	})
}

func (m *servedMember) awaitReady(t *testing.T) {
	t.Helper()
	servedEventually(t, m.name+" ready", 3*time.Minute, func() bool { return m.ready() == http.StatusOK })
}

func (m *servedMember) ready() int {
	response, err := (&http.Client{Timeout: 3 * time.Second}).Get(m.base() + "/api/v1/readyz")
	if err != nil {
		return 0
	}
	response.Body.Close()
	return response.StatusCode
}

// stop ends the member's process: Run returns, and Close releases its store
// and database process.
func (m *servedMember) stop(t *testing.T) {
	t.Helper()
	m.stopRun()
	select {
	case err := <-m.done:
		if err != nil {
			t.Errorf("%s stopped with %v", m.name, err)
		}
	case <-time.After(time.Minute):
		t.Fatalf("%s did not stop within a minute", m.name)
	}
	if err := m.app.Close(); err != nil {
		t.Fatalf("%s close: %v", m.name, err)
	}
	m.app = nil
}

func servedEventually(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(within); !ok(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within %s", what, within)
		}
	}
}

// login is the administrator's session on this member's current start.
func (m *servedMember) login(t *testing.T) string {
	t.Helper()
	if m.token != "" {
		return m.token
	}
	body, _ := json.Marshal(map[string]string{"username": "admin", "password": testenv.AdminPassword})
	// A member closed for a moment says when to ask again; the login is asked
	// again then, as the requests it authorizes are.
	response, err := m.retried(t, "login on "+m.name, func() (*http.Response, error) {
		return http.Post(m.base()+"/api/v1/auth/login", "application/json", bytes.NewReader(body))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	answer, _ := io.ReadAll(response.Body)
	var login struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(answer, &login); err != nil || response.StatusCode != http.StatusOK || login.Token == "" {
		t.Fatalf("login on %s: %d %v %s", m.name, response.StatusCode, err, answer)
	}
	m.token = login.Token
	return m.token
}

// call sends an administrator's request and returns the status and body.
// A closed member's answer that says when to ask again (503 with
// Retry-After) is asked again, for up to a minute, as a client does: on a
// loaded machine a member's business proof can lapse for a moment.
func (m *servedMember) call(t *testing.T, method, path string, body any) (int, []byte) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		status, retry, answer := m.callOnce(t, method, path, body)
		if status == http.StatusServiceUnavailable {
			// Every 503 is kept in the log, retried or not: one without
			// Retry-After is a candidate defect.
			t.Logf("%s %s on %s at %s: 503 Retry-After %q %s", method, path, m.name, time.Now().Format("15:04:05.000"), retry, answer)
		}
		if status != http.StatusServiceUnavailable || retry == "" || time.Now().After(deadline) {
			return status, answer
		}
		time.Sleep(time.Second)
	}
}

func (m *servedMember) callOnce(t *testing.T, method, path string, body any) (int, string, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	request, _ := http.NewRequest(method, m.base()+path, reader)
	request.Header.Set("Authorization", "Bearer "+m.login(t))
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := (&http.Client{Timeout: time.Minute}).Do(request)
	if err != nil {
		t.Fatalf("%s %s on %s: %v", method, path, m.name, err)
	}
	defer response.Body.Close()
	answer, _ := io.ReadAll(response.Body)
	if response.StatusCode == http.StatusServiceUnavailable {
		m.noteRefusal(response, answer)
	}
	return response.StatusCode, response.Header.Get("Retry-After"), answer
}

// must is call that requires a 2xx answer and decodes it into into.
func (m *servedMember) must(t *testing.T, method, path string, body, into any) {
	t.Helper()
	status, answer := m.call(t, method, path, body)
	if status/100 != 2 {
		t.Fatalf("%s %s on %s: %d %s", method, path, m.name, status, answer)
	}
	if into != nil {
		if err := json.Unmarshal(answer, into); err != nil {
			t.Fatalf("%s %s on %s: %v in %s", method, path, m.name, err, answer)
		}
	}
}

// join takes m into seed's cluster with the steps of `cluster-join`, from a
// fresh invitation, and returns the join's session, which keeps m's
// database node up until m serves.
func (m *servedMember) join(t *testing.T, seed *servedMember) *app.ClusterRaftSession {
	t.Helper()
	session, _ := m.joinObserved(t, seed)
	return session
}

// joinObserved is join that also returns what the join observed of m's role.
func (m *servedMember) joinObserved(t *testing.T, seed *servedMember) (*app.ClusterRaftSession, app.ClusterCatchUp) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	invitation := seed.invite(t, m)
	target := app.ClusterJoinTarget{ClusterID: invitation.ClusterID, CAFingerprint: invitation.CAFingerprint, Protocol: invitation.Protocol,
		EnrollmentURL: invitation.EnrollmentURL, EnrollmentOrigin: "https://" + m.enroll, EnrollmentListen: m.enroll, Address: m.database}
	for _, step := range []struct {
		name string
		run  func() error
	}{
		{"prepare", func() error { _, err := app.PrepareClusterJoin(ctx, m.cfg, target); return err }},
		{"materials", func() error { _, err := app.ReceiveClusterMaterials(ctx, m.cfg, target, invitation.Token); return err }},
		{"transport policy", func() error { return app.ReceiveClusterTransportPolicy(ctx, m.cfg, target) }},
		{"catalog", func() error { return app.ReceiveClusterCatalog(ctx, m.cfg, target) }},
		{"transport", func() error { return app.VerifyClusterJoinTransport(ctx, m.cfg, target) }},
		{"origin", func() error { return app.RegisterClusterJoinOrigin(ctx, m.cfg, target) }},
	} {
		if err := step.run(); err != nil {
			t.Fatalf("%s join %s: %v", m.name, step.name, err)
		}
	}
	session, observed, err := app.JoinCluster(ctx, m.cfg, target)
	if err != nil {
		t.Fatalf("%s join: %v", m.name, err)
	}
	return session, observed
}

// invite asks m's enrollment endpoint for an invitation of joiner.
func (m *servedMember) invite(t *testing.T, joiner *servedMember) dto.ClusterInvitationResponse {
	t.Helper()
	ca, err := os.ReadFile(filepath.Join(m.cfg.DataDir, "cluster-enrollment", "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("cluster CA unavailable")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}
	defer transport.CloseIdleConnections()
	body, _ := json.Marshal(map[string]any{"valid_for_seconds": 3600, "authorized_enrollment_origin": "https://" + joiner.enroll})
	request, _ := http.NewRequest(http.MethodPost, "https://"+m.enroll+"/api/v1/cluster/invitations", bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+m.login(t))
	request.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Transport: transport, Timeout: 10 * time.Second}).Do(request)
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

// formServedCluster forms three members the way the installation does
// (seed, two joins, the joined members' starts, the seed's second start).
// The joined members' business opens once the seed, which opened its
// database as a single member, has started again. It returns once the three
// are settled, so that a test may stop one of them.
func formServedCluster(t *testing.T, seed *servedMember, joiners ...*servedMember) {
	t.Helper()
	seed.start(t)
	var sessions []*app.ClusterRaftSession
	for _, joiner := range joiners {
		sessions = append(sessions, joiner.join(t, seed))
	}
	for i, joiner := range joiners {
		if err := sessions[i].Close(); err != nil {
			t.Fatalf("closing %s's join: %v", joiner.name, err)
		}
		joiner.run(t)
	}
	seed.stop(t)
	seed.start(t)
	members := append([]*servedMember{seed}, joiners...)
	for _, m := range members {
		m.awaitReady(t)
	}
	awaitSettled(t, members...)
}

// settledHold is how long awaitSettled wants the same good answers. It is
// longer than a member list waits for one database node (2 s): a node that
// stops answering after the first good list either fails a later one, or
// answers again before that one returns.
const settledHold = 3 * time.Second

// awaitSettled returns once running, the members a test left running, have a
// settled database: each is ready, and each lists all of them as voters whose
// database nodes answer, under one leader among them, without a break and
// without a change of leader for settledHold.
//
// A test needs it before it stops a voter and again before it judges or
// changes what is left. Ready is not enough: a member that restarted applies
// its whole log in one step, seconds during which readyz can answer 200 while
// its database node acknowledges nothing. Stopping another voter then takes
// the majority away, and the refusals and the election that follow say
// nothing about what the test does next.
//
// It signs in for itself and leaves the members' own sessions alone, so the
// test's first sign-in afterwards still happens on the members it left.
func awaitSettled(t *testing.T, running ...*servedMember) {
	t.Helper()
	var session, leader, last string
	var since time.Time
	names := make([]string, len(running))
	for i, m := range running {
		names[i] = m.name
	}
	defer func() {
		if t.Failed() {
			t.Logf("last reason %v were not settled: %s", names, last)
		}
	}()
	unsettled := func(why string) bool {
		if why != last {
			t.Logf("%s %v not settled: %s", time.Now().Format("15:04:05.000"), names, why)
		}
		last, leader = why, ""
		return false
	}
	servedEventually(t, fmt.Sprintf("a settled database on %v", names), 2*time.Minute, func() bool {
		if session == "" {
			var why string
			if session, why = running[0].trySignIn(); why != "" {
				return unsettled(why)
			}
		}
		agreed := ""
		for _, m := range running {
			if status := m.ready(); status != http.StatusOK {
				return unsettled(fmt.Sprintf("readyz on %s: %d", m.name, status))
			}
			list, why := m.tryClusterMembers(session)
			if why != "" {
				return unsettled(why)
			}
			leads := false
			for _, expected := range running {
				i := slices.IndexFunc(list.Members, func(listed dto.ClusterMember) bool { return listed.Address == expected.database })
				if i < 0 || list.Members[i].Role != "voter" || !list.Members[i].Answers {
					return unsettled(fmt.Sprintf("%s does not list %s as an answering voter: %+v", m.name, expected.name, list.Members))
				}
				leads = leads || list.Members[i].ID == list.Leader
			}
			if !leads || (agreed != "" && agreed != list.Leader) {
				return unsettled(fmt.Sprintf("%s names leader %q, another member %q", m.name, list.Leader, agreed))
			}
			agreed = list.Leader
		}
		if agreed != leader {
			leader, since = agreed, time.Now()
			return false
		}
		return time.Since(since) >= settledHold
	})
}

// trySignIn is one sign-in on m, outside the session login keeps: its token,
// or why there is none.
func (m *servedMember) trySignIn() (token, why string) {
	body, _ := json.Marshal(map[string]string{"username": "admin", "password": testenv.AdminPassword})
	response, err := (&http.Client{Timeout: 10 * time.Second}).Post(m.base()+"/api/v1/auth/login", "application/json", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Sprintf("sign-in on %s: %v", m.name, err)
	}
	defer response.Body.Close()
	answer, _ := io.ReadAll(response.Body)
	var signedIn struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(answer, &signedIn); err != nil || response.StatusCode != http.StatusOK || signedIn.Token == "" {
		return "", fmt.Sprintf("sign-in on %s: %d %s", m.name, response.StatusCode, answer)
	}
	return signedIn.Token, ""
}

// tryClusterMembers is one read of the member list on m's enrollment
// listener, or why it gave none.
func (m *servedMember) tryClusterMembers(session string) (list dto.ClusterMembersResponse, why string) {
	ca, err := os.ReadFile(filepath.Join(m.cfg.DataDir, "cluster-enrollment", "ca.pem"))
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return list, fmt.Sprintf("cluster CA of %s unavailable: %v", m.name, err)
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}
	defer transport.CloseIdleConnections()
	request, _ := http.NewRequest(http.MethodGet, "https://"+m.enroll+"/api/v1/cluster/members", nil)
	request.Header.Set("Authorization", "Bearer "+session)
	response, err := (&http.Client{Transport: transport, Timeout: 10 * time.Second}).Do(request)
	if err != nil {
		return list, fmt.Sprintf("members on %s: %v", m.name, err)
	}
	defer response.Body.Close()
	answer, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK || json.Unmarshal(answer, &list) != nil {
		return list, fmt.Sprintf("members on %s: %d %s", m.name, response.StatusCode, answer)
	}
	return list, ""
}
