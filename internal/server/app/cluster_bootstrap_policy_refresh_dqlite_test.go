//go:build linux && dqlite

package app_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/canonical/go-dqlite/v3/client"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/clustermembers"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// memberIDOf returns the decimal string and uint64 Raft ID for member from list.
func memberIDOf(t *testing.T, list dto.ClusterMembersResponse, target *servedMember) (string, uint64) {
	t.Helper()
	for _, m := range list.Members {
		if m.Address == target.database {
			id, err := strconv.ParseUint(m.ID, 10, 64)
			if err != nil {
				t.Fatalf("parse member ID %q for %s: %v", m.ID, target.name, err)
			}
			return m.ID, id
		}
	}
	t.Fatalf("%s (%s) not found in members %+v", target.name, target.database, list.Members)
	return "", 0
}

// transferRaftLeaderTo explicitly transfers Raft leadership to target and waits
// until via observes target as the current leader.
func transferRaftLeaderTo(t *testing.T, via, target *servedMember) string {
	t.Helper()
	read := func(name string) []byte {
		raw, err := os.ReadFile(filepath.Join(via.cfg.DataDir, "cluster-enrollment", name))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	policy := policyOf(t, via)
	trust, err := identity.NewTrust(read("ca.pem"), policy.ClusterID, policy.CAFingerprint, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	authorize, err := trust.PolicyAuthorizer(policy)
	if err != nil {
		t.Fatal(err)
	}
	_, dialTLS, err := trust.TLSConfigs(read("server.pem"), read("server.key"), time.Now().UTC(), authorize)
	if err != nil {
		t.Fatal(err)
	}
	dial := func(ctx context.Context, address string) (net.Conn, error) {
		raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
		if err != nil {
			return nil, err
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			_ = raw.Close()
			return nil, err
		}
		cfg := dialTLS.Clone()
		cfg.ServerName = host
		cfg.NextProtos = []string{identity.SQLConnectionProtocol}
		conn := tls.Client(raw, cfg)
		if err := conn.HandshakeContext(ctx); err != nil {
			_ = raw.Close()
			return nil, err
		}
		return conn, nil
	}

	targetIDStr, targetID := memberIDOf(t, via.clusterMembers(t), target)
	servedEventually(t, "transfer Raft leadership to "+target.name, 45*time.Second, func() bool {
		list := via.clusterMembers(t)
		if list.Leader == targetIDStr {
			return true
		}
		var leaderAddr string
		for _, m := range list.Members {
			if m.ID == list.Leader {
				leaderAddr = m.Address
				break
			}
		}
		if leaderAddr == "" {
			return false
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		c, err := client.New(ctx, leaderAddr, client.WithDialFunc(dial))
		if err != nil {
			return false
		}
		defer c.Close()
		_ = c.Transfer(ctx, targetID)
		return via.clusterMembers(t).Leader == targetIDStr
	})
	return targetIDStr
}

// GWKS-1156: when a member B is stopped while C is replaced by D and D holds
// Raft leadership, B's local transport-policy.json does not authorize D's key.
// Without peer-origin bootstrap policy refresh before SQL classification, B
// deadlocks rejecting D on both outgoing SQL dials and incoming Raft TLS proxy
// handshakes. With persisted active peer origins and bootstrap refresh over
// /_cluster/transport-policy, B refreshes its policy from surviving peer A,
// authorizes D, catches up, revokes C, and becomes ready within DeliveryBound.
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags dqlite -count=1 -v -run '^TestAStoppedMemberCatchesUpAfterAnotherMemberWasReplaced$' ./internal/server/app
func TestAStoppedMemberCatchesUpAfterAnotherMemberWasReplaced(t *testing.T) {
	requireServedDatabaseHelper(t)
	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	start, end := testenv.ReserveEnginePorts(t)
	ports := proto.PortRange{Start: start, End: end}
	first, second, third := newServedMember(t, "first", ports), newServedMember(t, "second", ports), newServedMember(t, "third", ports)
	first.seed(t)
	formServedCluster(t, first, second, third)

	list := first.clusterMembers(t)
	firstKey, secondKey, thirdKey := keyOf(t, list, first), keyOf(t, list, second), keyOf(t, list, third)

	// Confirm second persisted active peer origins before stopping.
	servedEventually(t, "second persists active peer origins", 15*time.Second, func() bool {
		origins, ok, err := enrollment.LoadPeerOrigins(filepath.Join(second.cfg.DataDir, "cluster-peer-origins.json"))
		if err != nil || !ok {
			return false
		}
		return slices.ContainsFunc(origins.Peers, func(p enrollment.PeerOrigin) bool {
			return p.KeyFingerprint == firstKey && p.EnrollmentOrigin == "https://"+first.enroll
		})
	})

	second.stop(t)
	servedEventually(t, "first ready with second down", 2*time.Minute, func() bool { return first.ready() == http.StatusOK })

	fourth, _ := replaceThroughRoute(t, first, third, "fourth", ports)
	fourthKey := keyOf(t, fourth.clusterMembers(t), fourth)
	third.stop(t)

	// Deterministically place Raft leadership on fourth (D), whose key is absent
	// from second's (B's) stale local transport-policy.json.
	fourthID := transferRaftLeaderTo(t, first, fourth)
	t.Logf("confirmed fourth (%s, id=%s) holds Raft leadership before restarting second", fourth.database, fourthID)

	stale := policyOf(t, second)
	if slices.Contains(stale.AllowedKeys, fourthKey) || slices.Contains(stale.RevokedKeys, thirdKey) {
		t.Fatalf("expected second's pre-restart policy to be stale (missing fourth, not revoking third): %+v", stale)
	}

	offset := logSize(second)
	second.start(t)

	// Second must break the bootstrap deadlock via peer refresh, update its
	// policy to allow fourth and revoke third, and open business cleanly.
	servedEventually(t, "restarted second updates transport policy while fourth leads", clustermembers.DeliveryBound, func() bool {
		p := policyOf(t, second)
		return slices.Contains(p.AllowedKeys, fourthKey) && slices.Contains(p.RevokedKeys, thirdKey) && !slices.Contains(p.AllowedKeys, thirdKey)
	})
	second.awaitReady(t)

	if err := handshakeAs(t, third, second, secondKey); err == nil {
		t.Fatal("restarted second accepted a handshake with revoked third key")
	}
	servedEventually(t, "three answering voters after second catches up", time.Minute, func() bool {
		after := fourth.clusterMembers(t)
		return after.Voters == 3 && after.AnsweringVoters == 3 && len(after.Members) == 3
	})
	if n := refreshFailures(t, second, offset); n != 0 {
		t.Errorf("second logged %d transport authorization refresh failures after restart", n)
	}
	logged, err := os.ReadFile(second.log)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(logged[min(offset, int64(len(logged))):], []byte("bootstrap transport policy refreshed from peer")) {
		t.Fatalf("expected second's log to show bootstrap transport policy refresh from peer")
	}
}
