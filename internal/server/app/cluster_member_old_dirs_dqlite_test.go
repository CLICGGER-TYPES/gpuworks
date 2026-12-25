//go:build linux && dqlite

package app_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/clustermembers"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// enrollmentCall sends an administrator's request to m's enrollment
// listener, as the cluster commands do, and returns the status and body.
func (m *servedMember) enrollmentCall(t *testing.T, method, path string, body any) (int, []byte) {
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
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	request, _ := http.NewRequest(method, "https://"+m.enroll+path, reader)
	request.Header.Set("Authorization", "Bearer "+m.login(t))
	request.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Transport: transport, Timeout: 2 * time.Minute}).Do(request)
	if err != nil {
		t.Fatalf("%s %s on %s: %v", method, path, m.name, err)
	}
	defer response.Body.Close()
	answer, _ := io.ReadAll(response.Body)
	return response.StatusCode, answer
}

// clusterMembers is the member list m's enrollment listener answers.
func (m *servedMember) clusterMembers(t *testing.T) dto.ClusterMembersResponse {
	t.Helper()
	status, answer := m.enrollmentCall(t, http.MethodGet, "/api/v1/cluster/members", nil)
	var list dto.ClusterMembersResponse
	if status != http.StatusOK || json.Unmarshal(answer, &list) != nil {
		t.Fatalf("members on %s: %d %s", m.name, status, answer)
	}
	return list
}

// keyOf is the key the member list names other by.
func keyOf(t *testing.T, list dto.ClusterMembersResponse, other *servedMember) string {
	t.Helper()
	for _, member := range list.Members {
		if member.Address == other.database {
			if member.Admission != clustermembers.AdmissionActive {
				t.Fatalf("%s's admission is %s", other.name, member.Admission)
			}
			return member.KeyFingerprint
		}
	}
	t.Fatalf("%s is not in the member list %+v", other.name, list.Members)
	return ""
}

// replaceThroughRoute replaces old with a member that joins as name, through
// the management route on via's enrollment listener, and serves the new
// member. It returns the new member and the route's answer.
func replaceThroughRoute(t *testing.T, via, old *servedMember, name string, ports proto.PortRange) (*servedMember, dto.ClusterMembershipChangeResponse) {
	t.Helper()
	replacement := newServedMember(t, name, ports)
	session := replacement.join(t, via)
	if err := session.Close(); err != nil {
		t.Fatalf("closing %s's join: %v", name, err)
	}
	replacement.run(t)
	replacement.awaitReady(t)
	list := via.clusterMembers(t)
	request := dto.ClusterMemberReplaceRequest{KeyFingerprint: keyOf(t, list, old), ReplacementKeyFingerprint: keyOf(t, list, replacement)}
	asked := time.Now()
	status, answer := via.enrollmentCall(t, http.MethodPost, "/api/v1/cluster/members/replace", request)
	var result dto.ClusterMembershipChangeResponse
	if status != http.StatusOK || json.Unmarshal(answer, &result) != nil {
		t.Fatalf("replace %s with %s: %d %s", old.name, name, status, answer)
	}
	t.Logf("replaced %s with %s in %s: steps %v, revocation undelivered %v, members %+v", old.name, name, time.Since(asked).Round(time.Millisecond), result.Steps, result.RevocationUndelivered, result.Members.Members)
	// The database adjusts roles on its own: when a voter stops answering
	// it may already have promoted the replacement in that voter's place and
	// demoted the stopped one before the route ran. Either way the old
	// member is gone, the replacement votes, and every member that answers
	// votes; only a member that does not answer may be listed as a spare
	// until it starts again.
	voters := 0
	for _, m := range result.Members.Members {
		switch {
		case m.Role == "voter":
			voters++
		case m.Answers:
			t.Fatalf("after replacing %s, %s answers but is %s: %+v", old.name, m.Address, m.Role, result.Members)
		}
	}
	if slices.ContainsFunc(result.Members.Members, func(m dto.ClusterMember) bool { return m.Address == old.database }) ||
		!slices.ContainsFunc(result.Members.Members, func(m dto.ClusterMember) bool { return m.Address == replacement.database && m.Role == "voter" }) ||
		len(result.Members.Members) != 3 || result.Members.Voters != voters || voters < 2 {
		t.Fatalf("after replacing %s the membership is %+v", old.name, result.Members)
	}
	// The same request again finds every step taken.
	status, answer = via.enrollmentCall(t, http.MethodPost, "/api/v1/cluster/members/replace", request)
	var again dto.ClusterMembershipChangeResponse
	if status != http.StatusOK || json.Unmarshal(answer, &again) != nil || again.Steps == nil || len(again.Steps) != 0 {
		t.Fatalf("replacing %s again: %d %s", old.name, status, answer)
	}
	return replacement, result
}

// policyOf is the transport policy m's database process reads.
func policyOf(t *testing.T, m *servedMember) identity.TransportPolicy {
	t.Helper()
	path, _, err := app.ClusterTransportPolicyPath(m.cfg)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := identity.LoadTransportPolicy(path)
	if err != nil {
		t.Fatalf("%s's transport policy: %v", m.name, err)
	}
	return policy
}

// handshakeAs opens a new connection to m's database listener with old's
// member certificate and asks who leads; m is expected to present key. On
// old's side every key old ever knew, and key, are allowed, so a refusal
// can only be m's.
func handshakeAs(t *testing.T, old, m *servedMember, key string) error {
	t.Helper()
	read := func(name string) []byte {
		raw, err := os.ReadFile(filepath.Join(old.cfg.DataDir, "cluster-enrollment", name))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	policy := policyOf(t, old)
	policy.AllowedKeys = append(append(slices.Clone(policy.AllowedKeys), policy.RevokedKeys...), key)
	slices.Sort(policy.AllowedKeys)
	policy.AllowedKeys, policy.RevokedKeys = slices.Compact(policy.AllowedKeys), []string{}
	trust, err := identity.NewTrust(read("ca.pem"), policy.ClusterID, policy.CAFingerprint, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	return cluster.ProbeMember(ctx, m.database, key, trust, read("server.pem"), read("server.key"), policy)
}

// refreshFailures counts the refresh failures m logged after offset bytes
// of its log.
func refreshFailures(t *testing.T, m *servedMember, offset int64) int {
	t.Helper()
	logged, err := os.ReadFile(m.log)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Count(logged[min(offset, int64(len(logged))):], []byte("transport authorization refresh failed"))
}

func logSize(m *servedMember) int64 {
	info, err := os.Stat(m.log)
	if err != nil {
		return 0
	}
	return info.Size()
}

// GWKS-453, GWKS-1009: replacing a member that is online, through the
// management route, while another member is down. The replacement joins
// as a spare beside three voters, the route promotes it, the old member
// leaves the database and its admission is revoked. The route answers
// once every running member confirmed that its transport refuses the old
// key, and names the member that is down. A new handshake with the old
// key is then refused by every running member, the member that was down
// refuses it once it started, no member's refresh fails, a member joins
// after the revocation, and the remaining members keep serving.
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags dqlite,nosqlite3 -count=1 -timeout 40m -run '^TestAnOnlineMemberIsReplacedThroughTheRoute$' ./internal/server/app
func TestAnOnlineMemberIsReplacedThroughTheRoute(t *testing.T) {
	requireServedDatabaseHelper(t)
	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	start, end := testenv.ReserveEnginePorts(t)
	ports := proto.PortRange{Start: start, End: end}
	first, second, third := newServedMember(t, "first", ports), newServedMember(t, "second", ports), newServedMember(t, "third", ports)
	first.seed(t)
	formServedCluster(t, first, second, third)

	// The serving member does not remove itself.
	list := first.clusterMembers(t)
	if list.Voters != 3 || list.AnsweringVoters != 3 || len(list.Members) != 3 {
		t.Fatalf("formed cluster lists %+v", list)
	}
	firstKey, secondKey, thirdKey := keyOf(t, list, first), keyOf(t, list, second), keyOf(t, list, third)
	status, answer := first.enrollmentCall(t, http.MethodPost, "/api/v1/cluster/members/remove", dto.ClusterMemberRemoveRequest{KeyFingerprint: firstKey})
	if status != http.StatusConflict || !bytes.Contains(answer, []byte(`"CLUSTER_MEMBER_REMOVAL_SELF"`)) {
		t.Fatalf("self removal: %d %s", status, answer)
	}
	// A removal down to two members is refused without force.
	status, answer = first.enrollmentCall(t, http.MethodPost, "/api/v1/cluster/members/remove", dto.ClusterMemberRemoveRequest{KeyFingerprint: thirdKey})
	if status != http.StatusConflict || !bytes.Contains(answer, []byte(`"CLUSTER_MEMBER_REMOVAL_TOO_FEW_MEMBERS"`)) {
		t.Fatalf("removal to two members: %d %s", status, answer)
	}
	// The old member's key opens a connection before it is revoked.
	if err := handshakeAs(t, third, first, firstKey); err != nil {
		t.Fatalf("a handshake with the third member's key before its revocation: %v", err)
	}

	second.stop(t)
	awaitSettled(t, first, third)
	offsets := map[*servedMember]int64{first: logSize(first)}
	watch := watchReadiness(first)
	fourth, result := replaceThroughRoute(t, first, third, "fourth", ports)
	answered := time.Now()
	unready := watch.end()
	// The route promotes the replacement unless the database already did,
	// in place of the stopped second member (see replaceThroughRoute).
	if !slices.Equal(result.Steps, []string{clustermembers.StepReplacementPromoted, clustermembers.StepLeftMembership, clustermembers.StepAdmissionRevoked}) &&
		!slices.Equal(result.Steps, []string{clustermembers.StepLeftMembership, clustermembers.StepAdmissionRevoked}) {
		t.Fatalf("online replacement took steps %v", result.Steps)
	}
	secondID := ""
	for _, m := range list.Members {
		if m.KeyFingerprint == secondKey {
			secondID = m.ID
		}
	}
	if !slices.Equal(result.RevocationUndelivered, []string{secondID}) {
		t.Fatalf("revocation undelivered on %v, want only the second member's %s", result.RevocationUndelivered, secondID)
	}
	for name, spell := range unready {
		if spell > 10*time.Second {
			t.Errorf("%s was not ready for %s without a break during the replacement (refusals %v)", name, spell, watch.refusals)
		}
	}
	// Every running member refuses the old key now: the route answered
	// after each confirmed, within clustermembers.DeliveryBound of the
	// revocation.
	fourthKey := keyOf(t, fourth.clusterMembers(t), fourth)
	for m, key := range map[*servedMember]string{first: firstKey, fourth: fourthKey} {
		policy := policyOf(t, m)
		if !slices.Contains(policy.RevokedKeys, thirdKey) || slices.Contains(policy.AllowedKeys, thirdKey) || !slices.Contains(policy.AllowedKeys, fourthKey) {
			t.Fatalf("%s's transport policy after the replacement: %+v", m.name, policy)
		}
		err := handshakeAs(t, third, m, key)
		if err == nil {
			t.Fatalf("%s accepted a new handshake with the revoked key", m.name)
		}
		t.Logf("%s refused a new handshake with the revoked key %s after the route answered: %v", m.name, time.Since(answered).Round(time.Millisecond), err)
	}
	third.stop(t)

	// The member that was down catches up when it starts: it refuses the
	// old key and confirms, and so the same request no longer names it.
	offsets[second] = logSize(second)
	second.start(t)
	servedEventually(t, "the second member's policy has the revocation", clustermembers.DeliveryBound, func() bool {
		return slices.Contains(policyOf(t, second).RevokedKeys, thirdKey)
	})
	if err := handshakeAs(t, third, second, secondKey); err == nil {
		t.Fatal("the restarted member accepted a new handshake with the revoked key")
	} else {
		t.Logf("second, restarted, refused a new handshake with the revoked key: %v", err)
	}
	request := dto.ClusterMemberReplaceRequest{KeyFingerprint: thirdKey, ReplacementKeyFingerprint: fourthKey}
	status, answer = first.enrollmentCall(t, http.MethodPost, "/api/v1/cluster/members/replace", request)
	var again dto.ClusterMembershipChangeResponse
	if status != http.StatusOK || json.Unmarshal(answer, &again) != nil || len(again.Steps) != 0 || again.RevocationUndelivered == nil || len(again.RevocationUndelivered) != 0 {
		t.Fatalf("replacement asked again after the second member started: %d %s", status, answer)
	}
	servedEventually(t, "three voters that answer after the replacement", time.Minute, func() bool {
		list := fourth.clusterMembers(t)
		return list.Voters == 3 && list.AnsweringVoters == 3 && len(list.Members) == 3
	})

	// A member joins after the revocation.
	fifth := newServedMember(t, "fifth", ports)
	session := fifth.join(t, first)
	if err := session.Close(); err != nil {
		t.Fatalf("closing fifth's join: %v", err)
	}
	fifth.run(t)
	fifth.awaitReady(t)
	for _, m := range []*servedMember{first, second, fourth} {
		m.awaitReady(t)
	}
	// No refresh failed after the revocation, on any member that ran
	// through it or started after it.
	offsets[fourth] = 0
	for m, offset := range offsets {
		if n := refreshFailures(t, m, offset); n != 0 {
			t.Errorf("%s logged %d transport authorization refresh failures after the revocation", m.name, n)
		}
	}
}

// startOnOldData serves m on its data directory as it was when m was
// replaced. A start that fails is a refusal too; the returned stop ends
// whatever started.
func startOnOldData(t *testing.T, m *servedMember) (started bool, stop func()) {
	t.Helper()
	file, err := os.OpenFile(m.log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	a, err := app.New(m.cfg, slog.New(slog.NewTextHandler(file, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Logf("%s does not start on its old data: %v", m.name, err)
		return false, func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	return true, func() {
		cancel()
		select {
		case err := <-done:
			t.Logf("%s on its old data stopped with %v", m.name, err)
		case <-time.After(time.Minute):
			t.Errorf("%s on its old data did not stop within a minute", m.name)
		}
		_ = a.Close()
	}
}

// GWKS-997: after two members are replaced one after the other, their two
// old data directories come back together. Each kept the voting
// configuration it last saw, and each still trusts the other's key, so the
// question is whether the two can elect a leader between them and serve
// the data from before the replacements. The member replaced second saw
// the first one leave: it does not count the first one as a voter, and its
// log is newer, so it does not vote for the first one either
// (app.RetiredByVoteRule, docs/adr/0137, decision 17). Neither old member
// may open business. The directories are the members' own, as they left
// them; a copy or a VM snapshot is outside this guarantee (GWKS-1010).
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags dqlite,nosqlite3 -count=1 -timeout 40m -run '^TestTwoReplacedMembersOldDataDoesNotServe$' ./internal/server/app
func TestTwoReplacedMembersOldDataDoesNotServe(t *testing.T) {
	requireServedDatabaseHelper(t)
	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	start, end := testenv.ReserveEnginePorts(t)
	ports := proto.PortRange{Start: start, End: end}
	first, second, third := newServedMember(t, "first", ports), newServedMember(t, "second", ports), newServedMember(t, "third", ports)
	first.seed(t)
	formServedCluster(t, first, second, third)

	// Replace the third member with a fourth, then the second with a
	// fifth. Each replaced member is stopped first and its data directory
	// kept as it was, which is the worst case: a stopped member never sees
	// its own demotion and removal.
	third.stop(t)
	awaitSettled(t, first, second)
	fourth, result := replaceThroughRoute(t, first, third, "fourth", ports)
	if len(result.RevocationUndelivered) != 0 {
		t.Fatalf("the running members did not confirm the third member's revocation: %v", result.RevocationUndelivered)
	}
	// The fourth member has just started; it has to vote before the second
	// may go.
	awaitSettled(t, first, second, fourth)
	second.stop(t)
	awaitSettled(t, first, fourth)
	// The second replacement joins a member after a revocation.
	fifth, result := replaceThroughRoute(t, first, second, "fifth", ports)
	if len(result.RevocationUndelivered) != 0 {
		t.Fatalf("the running members did not confirm the second member's revocation: %v", result.RevocationUndelivered)
	}

	first.stop(t)
	fourth.stop(t)
	fifth.stop(t)

	secondStarted, stopSecond := startOnOldData(t, second)
	thirdStarted, stopThird := startOnOldData(t, third)
	defer stopThird()
	defer stopSecond()
	if !secondStarted && !thirdStarted {
		return
	}
	// Two old members that can elect between them do so within seconds; a
	// restore's old members served after 27 s (GWKS-933). Watch well past
	// that.
	statuses := map[string]map[int]int{second.name: {}, third.name: {}}
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(time.Second) {
		for _, m := range []*servedMember{second, third} {
			status, refusal := readyAnswer(m)
			statuses[m.name][status]++
			if status == http.StatusOK {
				t.Fatalf("%s serves on the data it had when it was replaced (readyz 200, refusal %q)", m.name, refusal)
			}
		}
	}
	t.Logf("readyz answers of the old members over 90 s: %v", statuses)
	for _, m := range []*servedMember{second, third} {
		logged, _ := os.ReadFile(m.log)
		if len(logged) > 16<<10 {
			logged = logged[len(logged)-16<<10:]
		}
		t.Logf("%s server log on its old data (tail):\n%s", m.name, logged)
	}
}
