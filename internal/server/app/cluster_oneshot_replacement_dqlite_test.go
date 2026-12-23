//go:build linux && dqlite

package app_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/clustermembers"
	"gpuworks.ai/gpuworks/internal/testenv"
)

func (m *servedMember) inviteReplacement(t *testing.T, joiner *servedMember, replacesKey string) dto.ClusterInvitationResponse {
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
	payload := map[string]any{
		"valid_for_seconds":            3600,
		"authorized_enrollment_origin": "https://" + joiner.enroll,
		"replaces_key_fingerprint":     replacesKey,
	}
	body, _ := json.Marshal(payload)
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
		t.Fatalf("replacement invitation for %s: %d %v", joiner.name, response.StatusCode, err)
	}
	if invitation.ReplacesKeyFingerprint != replacesKey {
		t.Fatalf("replacement invitation echoed %q, want %q", invitation.ReplacesKeyFingerprint, replacesKey)
	}
	return invitation
}

func (m *servedMember) joinReplacementObserved(t *testing.T, via *servedMember, replacesKey string) (*app.ClusterRaftSession, app.ClusterCatchUp) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	invitation := via.inviteReplacement(t, m, replacesKey)
	target := app.ClusterJoinTarget{
		ClusterID:        invitation.ClusterID,
		CAFingerprint:    invitation.CAFingerprint,
		Protocol:         invitation.Protocol,
		EnrollmentURL:    invitation.EnrollmentURL,
		EnrollmentOrigin: "https://" + m.enroll,
		EnrollmentListen: m.enroll,
		Address:          m.database,
	}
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
			t.Fatalf("%s replacement join %s: %v", m.name, step.name, err)
		}
	}
	session, observed, err := app.JoinCluster(ctx, m.cfg, target)
	if err != nil {
		t.Fatalf("%s replacement join: %v", m.name, err)
	}
	return session, observed
}

// uploadBatchFile uploads content through m's HTTP API as a batch input and
// returns the file's id. It uses a small reserve_free_bytes so that the
// upload is not refused with 507 on a nearly full host.
func (m *servedMember) uploadBatchFile(t *testing.T, content string) string {
	t.Helper()
	m.must(t, http.MethodPatch, "/api/v1/storages/settings", map[string]any{"reserve_free_bytes": 1024}, nil)
	var createdKey struct {
		Key string `json:"key"`
	}
	m.must(t, http.MethodPost, "/api/v1/apikeys", map[string]any{"name": "baseline-test"}, &createdKey)
	if createdKey.Key == "" {
		t.Fatal("expected non-empty API key")
	}
	var uploadBuf bytes.Buffer
	form := multipart.NewWriter(&uploadBuf)
	if err := form.WriteField("purpose", "batch"); err != nil {
		t.Fatal(err)
	}
	part, err := form.CreateFormFile("file", "baseline.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(part, strings.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	uploadReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, m.base()+"/v1/files", &uploadBuf)
	if err != nil {
		t.Fatal(err)
	}
	uploadReq.Header.Set("Authorization", "Bearer "+createdKey.Key)
	uploadReq.Header.Set("Content-Type", form.FormDataContentType())
	uploadResp, err := http.DefaultClient.Do(uploadReq)
	if err != nil {
		t.Fatalf("upload batch file: %v", err)
	}
	uploadRaw, _ := io.ReadAll(uploadResp.Body)
	uploadResp.Body.Close()
	if uploadResp.StatusCode != http.StatusOK && uploadResp.StatusCode != http.StatusCreated {
		t.Fatalf("upload batch file status=%d body=%s", uploadResp.StatusCode, uploadRaw)
	}
	var uploadedFile struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(uploadRaw, &uploadedFile); err != nil || uploadedFile.ID == "" {
		t.Fatalf("decode uploaded batch file=%s err=%v", uploadRaw, err)
	}
	return uploadedFile.ID
}

// leaderAmong is the one of members that leads the database, with its key and
// the others.
func leaderAmong(t *testing.T, members ...*servedMember) (leader *servedMember, key string, others []*servedMember) {
	t.Helper()
	list := members[0].clusterMembers(t)
	for _, m := range list.Members {
		if list.Leader == "" || m.ID != list.Leader {
			continue
		}
		for _, candidate := range members {
			if candidate.database == m.Address {
				leader, key = candidate, m.KeyFingerprint
			}
		}
	}
	if leader == nil || key == "" {
		t.Fatalf("could not identify the current Raft leader %q in %+v", list.Leader, list.Members)
	}
	for _, candidate := range members {
		if candidate != leader {
			others = append(others, candidate)
		}
	}
	return leader, key, others
}

// GWKS-1087 (ADR 0137 decisions 19, 21, 22): replacing a permanently dead voter
// with a one-shot replacement invitation imports baseline before entering Raft,
// demotes the dead voter before the joiner starts Raft, removes and revokes the
// dead voter inside JoinCluster, and keeps both surviving members serving with
// zero readiness drops throughout.
func TestOneShotReplacementOfDeadVoterWithBaselineAndOpenBusiness(t *testing.T) {
	requireServedDatabaseHelper(t)
	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	start, end := testenv.ReserveEnginePorts(t)
	ports := proto.PortRange{Start: start, End: end}
	first, second, third := newServedMember(t, "first", ports), newServedMember(t, "second", ports), newServedMember(t, "third", ports)
	first.seed(t)
	formServedCluster(t, first, second, third)

	// Plant a real data-tier batch file through the live HTTP API before third
	// dies so fourth must import it via /_cluster/baseline BEFORE entering Raft.
	batchContent := `{"custom_id":"baseline-1","method":"POST","url":"/v1/chat/completions","body":{"model":"m","messages":[{"role":"user","content":"hi"}]}}` + "\n"
	uploadedID := first.uploadBatchFile(t, batchContent)

	list := first.clusterMembers(t)
	thirdKey := keyOf(t, list, third)

	third.stop(t)
	if err := os.RemoveAll(third.cfg.DataDir); err != nil {
		t.Fatalf("remove dead voter data dir: %v", err)
	}
	servedEventually(t, "surviving members ready after third stops", 2*time.Minute, func() bool {
		return first.ready() == http.StatusOK && second.ready() == http.StatusOK
	})

	watch := watchReadiness(first, second)
	fourth := newServedMember(t, "fourth", ports)
	session, observed := fourth.joinReplacementObserved(t, first, thirdKey)
	watch.end()
	changes, unready := watch.history()
	t.Logf("one-shot dead-voter replacement observed %+v; readyz changes:\n%s", observed, readinessLines(changes))

	// Verify the planted data-tier batch file was imported on fourth during
	// pre-Raft baseline BEFORE fourth.run(t) even starts!
	fourthBatchPath := filepath.Join(fourth.cfg.DataDir, "batch-files", uploadedID)
	gotBatchBytes, err := os.ReadFile(fourthBatchPath)
	if err != nil || string(gotBatchBytes) != batchContent {
		t.Fatalf("expected planted baseline batch file at %s before fourth.run: got=%q err=%v", fourthBatchPath, string(gotBatchBytes), err)
	}

	if observed.Role != "voter" || observed.Voters != 3 || !observed.FaultTolerant || !observed.MaterialsReady {
		t.Fatalf("dead-voter replacement observed %+v, want voter in 3-voter fault-tolerant set with materials", observed)
	}
	if len(unready) != 0 {
		t.Errorf("surviving members stopped being ready during dead-voter replacement:\n%s", strings.Join(unready, "\n"))
	}

	if err := session.Close(); err != nil {
		t.Fatalf("closing fourth join session: %v", err)
	}
	fourth.run(t)
	fourth.awaitReady(t)

	servedEventually(t, "three answering voters after dead-voter one-shot replacement", time.Minute, func() bool {
		after := first.clusterMembers(t)
		return len(after.Members) == 3 && after.Voters == 3 && after.AnsweringVoters == 3 &&
			!slices.ContainsFunc(after.Members, func(m dto.ClusterMember) bool { return m.Address == third.database }) &&
			slices.ContainsFunc(after.Members, func(m dto.ClusterMember) bool { return m.Address == fourth.database && m.Role == "voter" })
	})
	for _, m := range []*servedMember{first, second, fourth} {
		servedEventually(t, m.name+" revoked dead third key", clustermembers.DeliveryBound, func() bool {
			return slices.Contains(policyOf(t, m).RevokedKeys, thirdKey)
		})
		m.awaitReady(t)
	}
}

// The member that dies is the leader that took an upload just before. The
// survivors hold only copies it pushed to them, and the join reaches them before
// their next periodic derivation knows the file's row; the joining member still
// reads the file from them, because a holder derives the set again before it
// refuses a digest it does not know (ADR 0148 decision 1). Without that the
// join ends with MATERIAL_READ_FORBIDDEN.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_DQLITE_CLIENT=upstream go test -tags dqlite,nosqlite3 -count=1 -run TestReplacementJoinsAfterTheLeaderThatTookAnUploadDies ./internal/server/app
func TestReplacementJoinsAfterTheLeaderThatTookAnUploadDies(t *testing.T) {
	requireServedDatabaseHelper(t)
	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	start, end := testenv.ReserveEnginePorts(t)
	ports := proto.PortRange{Start: start, End: end}
	first, second, third := newServedMember(t, "first", ports), newServedMember(t, "second", ports), newServedMember(t, "third", ports)
	first.seed(t)
	formServedCluster(t, first, second, third)

	leader, leaderKey, survivors := leaderAmong(t, first, second, third)
	t.Logf("the leader %s takes an upload and dies", leader.name)
	content := `{"custom_id":"last-upload","method":"POST","url":"/v1/chat/completions","body":{"model":"m","messages":[{"role":"user","content":"hi"}]}}` + "\n"
	id := leader.uploadBatchFile(t, content)
	leader.stop(t)
	servedEventually(t, "surviving members ready after the leader stops", 2*time.Minute, func() bool {
		return survivors[0].ready() == http.StatusOK && survivors[1].ready() == http.StatusOK
	})

	fourth := newServedMember(t, "fourth", ports)
	session, observed := fourth.joinReplacementObserved(t, survivors[0], leaderKey)
	defer func() {
		if err := session.Close(); err != nil {
			t.Errorf("closing fourth's join session: %v", err)
		}
	}()
	if observed.Role != "voter" || observed.Voters != 3 || !observed.MaterialsReady {
		t.Errorf("the replacement observed %+v, want a voter of three with its materials", observed)
	}
	got, err := os.ReadFile(filepath.Join(fourth.cfg.DataDir, "batch-files", id))
	if err != nil || string(got) != content {
		t.Fatalf("the uploaded file on the replacement: %q %v, want the uploaded bytes", got, err)
	}
}

// GWKS-1087 (ADR 0137 decisions 22, 24): replacing the current Raft leader with
// a one-shot replacement invitation steps leadership down to another existing
// answering voter before removing and revoking the old leader.
func TestOneShotReplacementOfOnlineLeaderStepsDownAndCompletes(t *testing.T) {
	requireServedDatabaseHelper(t)
	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	start, end := testenv.ReserveEnginePorts(t)
	ports := proto.PortRange{Start: start, End: end}
	first, second, third := newServedMember(t, "first", ports), newServedMember(t, "second", ports), newServedMember(t, "third", ports)
	first.seed(t)
	formServedCluster(t, first, second, third)

	leader, leaderKey, survivors := leaderAmong(t, first, second, third)
	via, other := survivors[0], survivors[1]
	t.Logf("replacing current leader %s (%s) via %s", leader.name, leader.database, via.name)

	watch := watchReadiness(via, other)
	fourth := newServedMember(t, "fourth", ports)
	session, observed := fourth.joinReplacementObserved(t, via, leaderKey)
	longest := watch.end()
	changes, _ := watch.history()
	t.Logf("one-shot online-leader replacement observed %+v; readyz changes:\n%s", observed, readinessLines(changes))

	if observed.Role != "voter" || observed.Voters != 3 || !observed.FaultTolerant || !observed.MaterialsReady {
		t.Fatalf("online-leader replacement observed %+v, want voter in 3-voter fault-tolerant set with materials", observed)
	}
	for name, spell := range longest {
		if spell > 10*time.Second {
			t.Errorf("surviving member %s was unready for %s during online-leader replacement", name, spell)
		}
	}
	leader.stop(t)
	if err := session.Close(); err != nil {
		t.Fatalf("closing fourth join session: %v", err)
	}
	fourth.run(t)
	fourth.awaitReady(t)

	servedEventually(t, "three answering voters after online-leader replacement", time.Minute, func() bool {
		after := via.clusterMembers(t)
		return len(after.Members) == 3 && after.Voters == 3 && after.AnsweringVoters == 3 &&
			!slices.ContainsFunc(after.Members, func(m dto.ClusterMember) bool { return m.Address == leader.database }) &&
			slices.ContainsFunc(after.Members, func(m dto.ClusterMember) bool { return m.Address == fourth.database && m.Role == "voter" })
	})
	for _, m := range []*servedMember{via, other, fourth} {
		servedEventually(t, m.name+" revoked old leader key", clustermembers.DeliveryBound, func() bool {
			return slices.Contains(policyOf(t, m).RevokedKeys, leaderKey)
		})
		m.awaitReady(t)
	}
}
