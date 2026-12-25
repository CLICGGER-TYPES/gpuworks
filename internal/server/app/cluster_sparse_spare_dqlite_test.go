//go:build linux && dqlite

package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
)

func assertIdentityOnlyRaftDir(t *testing.T, raftDir string) {
	t.Helper()
	entries, err := os.ReadDir(raftDir)
	if err != nil {
		t.Fatalf("read raft dir %s: %v", raftDir, err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
		switch entry.Name() {
		case "info.yaml", "cluster.yaml", "dqlite-lock":
		default:
			t.Fatalf("expected identity-only raft dir %s, found unexpected entry %q (all=%v)", raftDir, entry.Name(), names)
		}
	}
	if !slices.Contains(names, "info.yaml") || !slices.Contains(names, "cluster.yaml") {
		t.Fatalf("identity-only raft dir %s missing info.yaml or cluster.yaml: %v", raftDir, names)
	}
}

func databasePortOpen(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// GWKS-1157: a fourth member joining while three voters are online joins as a
// spare and leaves only identity files in its Raft directory when its join
// session closes. On startup it proves its live spare membership against the
// voting leader, starts its database process, listens on its database address,
// becomes ready, survives a restart while still a spare, and can later be
// promoted to a voter when replacing an existing voter.
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags dqlite,nosqlite3 -count=1 -v -run '^TestSpareMemberStartsReadySurvivesRestartAndCanBePromoted$' ./internal/server/app
func TestSpareMemberStartsReadySurvivesRestartAndCanBePromoted(t *testing.T) {
	requireServedDatabaseHelper(t)
	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	start, end := testenv.ReserveEnginePorts(t)
	ports := proto.PortRange{Start: start, End: end}
	first, second, third := newServedMember(t, "first", ports), newServedMember(t, "second", ports), newServedMember(t, "third", ports)
	first.seed(t)
	formServedCluster(t, first, second, third)

	fourth := newServedMember(t, "fourth", ports)
	session, observed := fourth.joinObserved(t, first)
	if observed.Role != "spare" || observed.Voters != 3 || observed.FaultTolerant || !observed.MaterialsReady {
		_ = session.Close()
		t.Fatalf("fourth join observed %+v, want spare beside 3 voters with materials", observed)
	}
	if err := session.Close(); err != nil {
		t.Fatalf("closing fourth's join session: %v", err)
	}
	assertIdentityOnlyRaftDir(t, fourth.cfg.DBPath+".dqlite")

	// Start the spare member: it proves live spare membership, opens its
	// database listener, becomes ready, and answers cluster management reads.
	fourth.start(t)
	if !databasePortOpen(fourth.database) {
		t.Fatalf("ready spare member %s is not listening on database address %s", fourth.name, fourth.database)
	}
	list := fourth.clusterMembers(t)
	if len(list.Members) != 4 || list.Voters != 3 || list.AnsweringVoters != 3 {
		t.Fatalf("fourth member list = %+v, want 4 members with 3 answering voters", list)
	}
	if !slices.ContainsFunc(list.Members, func(m dto.ClusterMember) bool {
		return m.Address == fourth.database && m.Role == "spare" && m.Answers
	}) {
		t.Fatalf("fourth is not listed as an answering spare: %+v", list.Members)
	}

	// Restart the spare while still a spare: its Raft directory still holds
	// only identity files, yet it starts cleanly and becomes ready again.
	fourth.stop(t)
	assertIdentityOnlyRaftDir(t, fourth.cfg.DBPath+".dqlite")
	fourth.start(t)
	if !databasePortOpen(fourth.database) {
		t.Fatalf("restarted spare member %s is not listening on database address %s", fourth.name, fourth.database)
	}

	// Promote the spare by replacing third through the management route.
	list = first.clusterMembers(t)
	thirdKey := keyOf(t, list, third)
	fourthKey := keyOf(t, list, fourth)
	status, answer := first.enrollmentCall(t, http.MethodPost, "/api/v1/cluster/members/replace", dto.ClusterMemberReplaceRequest{
		KeyFingerprint:            thirdKey,
		ReplacementKeyFingerprint: fourthKey,
	})
	var replaced dto.ClusterMembershipChangeResponse
	if status != http.StatusOK || json.Unmarshal(answer, &replaced) != nil {
		t.Fatalf("replace third with fourth: %d %s", status, answer)
	}
	if !slices.ContainsFunc(replaced.Members.Members, func(m dto.ClusterMember) bool {
		return m.Address == fourth.database && m.Role == "voter"
	}) || slices.ContainsFunc(replaced.Members.Members, func(m dto.ClusterMember) bool {
		return m.Address == third.database
	}) {
		t.Fatalf("membership after promoting spare fourth: %+v", replaced.Members)
	}
	third.stop(t)
	for _, m := range []*servedMember{first, second, fourth} {
		m.awaitReady(t)
	}
}

// GWKS-1157 safety invariant: if a voting member's Raft metadata and log
// segments are wiped (leaving only identity files), live quorum proof reports
// its role as voter rather than spare. The member must refuse to start its
// database process and must never listen on its database address or serve.
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags dqlite,nosqlite3 -count=1 -v -run '^TestWipedVoterIdentityOnlyDirectoryIsRefusedByLiveQuorumProof$' ./internal/server/app
func TestWipedVoterIdentityOnlyDirectoryIsRefusedByLiveQuorumProof(t *testing.T) {
	requireServedDatabaseHelper(t)
	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	start, end := testenv.ReserveEnginePorts(t)
	ports := proto.PortRange{Start: start, End: end}
	first, second, third := newServedMember(t, "first", ports), newServedMember(t, "second", ports), newServedMember(t, "third", ports)
	first.seed(t)
	formServedCluster(t, first, second, third)

	third.stop(t)
	servedEventually(t, "first ready with third stopped", time.Minute, func() bool { return first.ready() == http.StatusOK })

	// Simulate wiping Raft metadata and segments from voter third, leaving
	// only identity files (info.yaml, cluster.yaml, dqlite-lock).
	raftDir := third.cfg.DBPath + ".dqlite"
	entries, err := os.ReadDir(raftDir)
	if err != nil {
		t.Fatal(err)
	}
	removed := 0
	for _, entry := range entries {
		switch entry.Name() {
		case "info.yaml", "cluster.yaml", "dqlite-lock":
			continue
		default:
			if err := os.RemoveAll(filepath.Join(raftDir, entry.Name())); err != nil {
				t.Fatal(err)
			}
			removed++
		}
	}
	if removed == 0 {
		t.Fatalf("expected voter %s to have Raft metadata/log files before wiping", third.name)
	}
	assertIdentityOnlyRaftDir(t, raftDir)

	file, err := os.OpenFile(third.log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	a, err := app.New(third.cfg, slog.New(slog.NewTextHandler(file, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatalf("wiped voter app.New: %v", err)
	}
	defer func() {
		if err := a.Close(); err != nil {
			t.Errorf("wiped voter Close: %v", err)
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	runErr := a.Run(ctx)
	if !errors.Is(runErr, store.ErrSparseNonSpareDirectory) {
		t.Fatalf("wiped voter Run error = %v, want %v", runErr, store.ErrSparseNonSpareDirectory)
	}
	if databasePortOpen(third.database) {
		t.Fatalf("wiped voter %s opened its database address %s", third.name, third.database)
	}
	assertIdentityOnlyRaftDir(t, raftDir)
	for _, m := range []*servedMember{first, second} {
		m.awaitReady(t)
	}
}
