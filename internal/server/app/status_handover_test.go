//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
)

// GWKS-1028: while a surviving member is in transient leadership handover with
// a reachable voting majority (for instance after a follower was killed and
// the leader stepped down due to a stall), ObserveClusterStatus must report
// degraded with the handover cause and missing voter instead of failing with
// ErrBusinessStatusNotReady ("not ready").
func TestStatusReportsDegradedDuringLeadershipHandover(t *testing.T) {
	selfDB, stopSelf := openStatusPort(t)
	t.Cleanup(stopSelf)
	alivePeerDB, stopAlive := openStatusPort(t)
	t.Cleanup(stopAlive)
	deadPeerDB, releaseDead := openStatusPort(t)
	releaseDead()

	newReadyzServer := func(t *testing.T, write func(http.ResponseWriter)) string {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/readyz" {
				t.Errorf("unexpected probe path %s", r.URL.Path)
			}
			write(w)
		}))
		t.Cleanup(srv.Close)
		return srv.Listener.Addr().String()
	}

	t.Run("killed follower and no known leader reports degraded naming missing voter", func(t *testing.T) {
		root := writeStatusRaft(t, statusIdentity(7, selfDB, 0), statusMembers(
			statusIdentity(7, selfDB, 0),
			statusIdentity(8, alivePeerDB, 0),
			statusIdentity(9, deadPeerDB, 0),
		), map[string]string{"metadata1": "m", "0000000000000001-0000000000000001": "s"})
		prevFetch, prevProof := statusQuorumFetch, statusQuorumProofRead
		t.Cleanup(func() { statusQuorumFetch, statusQuorumProofRead = prevFetch, prevProof })
		statusQuorumFetch = func(context.Context, clusterStatus, time.Duration) (enrollment.ClusterQuorumFacts, bool) {
			return enrollment.ClusterQuorumFacts{}, false
		}
		statusQuorumProofRead = func(context.Context, Config, clusterStatus, time.Duration) (enrollment.ClusterQuorumFacts, bool) {
			return enrollment.ClusterQuorumFacts{}, false
		}
		httpAddr := newReadyzServer(t, func(w http.ResponseWriter) {
			w.Header().Set(businessRefusalHeader, refusalNoKnownLeader)
			answerNotReady(w)
		})

		report, err := ObserveClusterStatus(context.Background(), Config{DataDir: root}, httpAddr, time.Second)
		if err != nil {
			t.Fatalf("ObserveClusterStatus during handover returned error: %v\n%s", err, report)
		}
		wantOverall := "Overall: degraded (leadership handover: no known leader; 1 of 3 voters unreachable (9 " + deadPeerDB + "), not fault tolerant)\n"
		for _, want := range []string{
			wantOverall,
			"Business: member business service is not ready\n",
			"Business refusal: no_known_leader\n",
			"Leader: not observed\n",
		} {
			if !strings.Contains(report, want) {
				t.Fatalf("report missing %q:\n%s", want, report)
			}
		}
		if strings.Count(report, "Overall: ") != 1 {
			t.Fatalf("expected one Overall line:\n%s", report)
		}
	})

	for _, tc := range []struct {
		name        string
		write       func(http.ResponseWriter)
		wantOverall string
		wantRefusal string
	}{
		{
			name: "no_known_leader with all voters listening",
			write: func(w http.ResponseWriter) {
				w.Header().Set(businessRefusalHeader, refusalNoKnownLeader)
				answerNotReady(w)
			},
			wantOverall: "Overall: degraded (leadership handover: no known leader)\n",
			wantRefusal: refusalNoKnownLeader,
		},
		{
			name: "leader_unreachable with all voters listening",
			write: func(w http.ResponseWriter) {
				w.Header().Set(businessRefusalHeader, refusalLeaderUnreachable)
				answerNotReady(w)
			},
			wantOverall: "Overall: degraded (leadership handover: leader unreachable)\n",
			wantRefusal: refusalLeaderUnreachable,
		},
		{
			name: "not_the_leader with all voters listening",
			write: func(w http.ResponseWriter) {
				w.Header().Set(businessRefusalHeader, refusalNotTheLeader)
				answerNotReady(w)
			},
			wantOverall: "Overall: degraded (leadership handover: member is no longer the leader)\n",
			wantRefusal: refusalNotTheLeader,
		},
		{
			name: "business_reads_unavailable while no leader observed",
			write: func(w http.ResponseWriter) {
				api.WriteReadiness(w, false)
			},
			wantOverall: "Overall: degraded (leadership handover: no known leader)\n",
			wantRefusal: refusalBusinessReadsUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeStatusRaft(t, statusIdentity(7, selfDB, 0), statusMembers(
				statusIdentity(7, selfDB, 0),
				statusIdentity(8, alivePeerDB, 0),
				statusIdentity(9, alivePeerDB, 0),
			), map[string]string{"metadata1": "m", "0000000000000001-0000000000000001": "s"})
			prevFetch, prevProof := statusQuorumFetch, statusQuorumProofRead
			t.Cleanup(func() { statusQuorumFetch, statusQuorumProofRead = prevFetch, prevProof })
			statusQuorumFetch = func(context.Context, clusterStatus, time.Duration) (enrollment.ClusterQuorumFacts, bool) {
				return enrollment.ClusterQuorumFacts{}, false
			}
			statusQuorumProofRead = func(context.Context, Config, clusterStatus, time.Duration) (enrollment.ClusterQuorumFacts, bool) {
				return enrollment.ClusterQuorumFacts{}, false
			}
			httpAddr := newReadyzServer(t, tc.write)

			report, err := ObserveClusterStatus(context.Background(), Config{DataDir: root}, httpAddr, time.Second)
			if err != nil {
				t.Fatalf("ObserveClusterStatus returned error: %v\n%s", err, report)
			}
			if !strings.Contains(report, tc.wantOverall) || !strings.Contains(report, "Business refusal: "+tc.wantRefusal+"\n") {
				t.Fatalf("want %q and refusal %q in:\n%s", tc.wantOverall, tc.wantRefusal, report)
			}
		})
	}

	t.Run("lost majority stays not ready", func(t *testing.T) {
		root := writeStatusRaft(t, statusIdentity(7, selfDB, 0), statusMembers(
			statusIdentity(7, selfDB, 0),
			statusIdentity(8, deadPeerDB, 0),
			statusIdentity(9, deadPeerDB, 0),
		), map[string]string{"metadata1": "m", "0000000000000001-0000000000000001": "s"})
		prevFetch, prevProof := statusQuorumFetch, statusQuorumProofRead
		t.Cleanup(func() { statusQuorumFetch, statusQuorumProofRead = prevFetch, prevProof })
		statusQuorumFetch = func(context.Context, clusterStatus, time.Duration) (enrollment.ClusterQuorumFacts, bool) {
			return enrollment.ClusterQuorumFacts{}, false
		}
		statusQuorumProofRead = func(context.Context, Config, clusterStatus, time.Duration) (enrollment.ClusterQuorumFacts, bool) {
			return enrollment.ClusterQuorumFacts{}, false
		}
		httpAddr := newReadyzServer(t, func(w http.ResponseWriter) {
			w.Header().Set(businessRefusalHeader, refusalNoKnownLeader)
			answerNotReady(w)
		})

		report, err := ObserveClusterStatus(context.Background(), Config{DataDir: root}, httpAddr, time.Second)
		if !errors.Is(err, ErrBusinessStatusNotReady) {
			t.Fatalf("lost majority must return ErrBusinessStatusNotReady, got %v\n%s", err, report)
		}
		if !strings.Contains(report, "Overall: not ready (business: member business service is not ready)\n") {
			t.Fatalf("expected not ready overall:\n%s", report)
		}
	})

	t.Run("closed business gate stays not ready even with reachable majority", func(t *testing.T) {
		root := writeStatusRaft(t, statusIdentity(7, selfDB, 0), statusMembers(
			statusIdentity(7, selfDB, 0),
			statusIdentity(8, alivePeerDB, 0),
			statusIdentity(9, alivePeerDB, 0),
		), map[string]string{"metadata1": "m", "0000000000000001-0000000000000001": "s"})
		prevFetch, prevProof := statusQuorumFetch, statusQuorumProofRead
		t.Cleanup(func() { statusQuorumFetch, statusQuorumProofRead = prevFetch, prevProof })
		statusQuorumFetch = func(context.Context, clusterStatus, time.Duration) (enrollment.ClusterQuorumFacts, bool) {
			return enrollment.ClusterQuorumFacts{}, false
		}
		statusQuorumProofRead = func(context.Context, Config, clusterStatus, time.Duration) (enrollment.ClusterQuorumFacts, bool) {
			return enrollment.ClusterQuorumFacts{}, false
		}
		for _, code := range []string{refusalNoGeneration, refusalProofExpired, refusalMemberRevoked} {
			httpAddr := newReadyzServer(t, func(w http.ResponseWriter) {
				w.Header().Set(businessRefusalHeader, code)
				answerNotReady(w)
			})
			report, err := ObserveClusterStatus(context.Background(), Config{DataDir: root}, httpAddr, time.Second)
			if !errors.Is(err, ErrBusinessStatusNotReady) || !strings.Contains(report, "Overall: not ready (") {
				t.Fatalf("code=%s: expected not ready error, got err=%v\n%s", code, err, report)
			}
		}
	})

	t.Run("business_reads_unavailable with observed leader stays not ready", func(t *testing.T) {
		root := writeStatusRaft(t, statusIdentity(7, selfDB, 0), statusMembers(
			statusIdentity(7, selfDB, 0),
			statusIdentity(8, alivePeerDB, 0),
			statusIdentity(9, alivePeerDB, 0),
		), map[string]string{"metadata1": "m", "0000000000000001-0000000000000001": "s"})
		prevFetch, prevProof := statusQuorumFetch, statusQuorumProofRead
		t.Cleanup(func() { statusQuorumFetch, statusQuorumProofRead = prevFetch, prevProof })
		statusQuorumFetch = func(context.Context, clusterStatus, time.Duration) (enrollment.ClusterQuorumFacts, bool) {
			return enrollment.ClusterQuorumFacts{LeaderID: 8, Term: 2, Index: 10, ConfigurationIndex: 4, Members: []enrollment.ClusterMember{
				{ID: 7, Address: selfDB, Role: "voter"}, {ID: 8, Address: alivePeerDB, Role: "voter"}, {ID: 9, Address: alivePeerDB, Role: "voter"},
			}}, true
		}
		statusQuorumProofRead = func(context.Context, Config, clusterStatus, time.Duration) (enrollment.ClusterQuorumFacts, bool) {
			return enrollment.ClusterQuorumFacts{}, false
		}
		httpAddr := newReadyzServer(t, func(w http.ResponseWriter) {
			api.WriteReadiness(w, false)
		})
		report, err := ObserveClusterStatus(context.Background(), Config{DataDir: root}, httpAddr, time.Second)
		if !errors.Is(err, ErrBusinessStatusNotReady) || !strings.Contains(report, "Overall: not ready (") {
			t.Fatalf("expected not ready error, got err=%v\n%s", err, report)
		}
	})

	t.Run("untrusted refusal header value is not printed", func(t *testing.T) {
		root := writeStatusRaft(t, statusIdentity(7, selfDB, 0), statusMembers(
			statusIdentity(7, selfDB, 0),
			statusIdentity(8, alivePeerDB, 0),
			statusIdentity(9, alivePeerDB, 0),
		), map[string]string{"metadata1": "m", "0000000000000001-0000000000000001": "s"})
		prevFetch, prevProof := statusQuorumFetch, statusQuorumProofRead
		t.Cleanup(func() { statusQuorumFetch, statusQuorumProofRead = prevFetch, prevProof })
		statusQuorumFetch = func(context.Context, clusterStatus, time.Duration) (enrollment.ClusterQuorumFacts, bool) {
			return enrollment.ClusterQuorumFacts{}, false
		}
		statusQuorumProofRead = func(context.Context, Config, clusterStatus, time.Duration) (enrollment.ClusterQuorumFacts, bool) {
			return enrollment.ClusterQuorumFacts{}, false
		}
		httpAddr := newReadyzServer(t, func(w http.ResponseWriter) {
			w.Header().Set(proto.RefusalHeader, "never-print-untrusted-header")
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		report, err := ObserveClusterStatus(context.Background(), Config{DataDir: root}, httpAddr, time.Second)
		if !errors.Is(err, ErrBusinessStatusNotReady) {
			t.Fatalf("expected ErrBusinessStatusNotReady, got %v", err)
		}
		if strings.Contains(report, "never-print-untrusted-header") || strings.Contains(report, "Business refusal:") {
			t.Fatalf("untrusted refusal header leaked into report:\n%s", report)
		}
	})

	t.Run("evicted member absent from live raft membership stays not ready", func(t *testing.T) {
		root := writeStatusRaft(t, statusIdentity(7, selfDB, 0), statusMembers(
			statusIdentity(7, selfDB, 0),
			statusIdentity(8, alivePeerDB, 0),
			statusIdentity(9, alivePeerDB, 0),
		), map[string]string{"metadata1": "m", "0000000000000001-0000000000000001": "s"})
		prevFetch, prevProof := statusQuorumFetch, statusQuorumProofRead
		t.Cleanup(func() { statusQuorumFetch, statusQuorumProofRead = prevFetch, prevProof })
		// Live quorum reports members 8, 9, and 10; this member (7) was evicted.
		statusQuorumFetch = func(context.Context, clusterStatus, time.Duration) (enrollment.ClusterQuorumFacts, bool) {
			return enrollment.ClusterQuorumFacts{LeaderID: 8, Term: 4, Index: 20, ConfigurationIndex: 6, Members: []enrollment.ClusterMember{
				{ID: 8, Address: alivePeerDB, Role: "voter"}, {ID: 9, Address: alivePeerDB, Role: "voter"}, {ID: 10, Address: alivePeerDB, Role: "voter"},
			}}, true
		}
		statusQuorumProofRead = func(context.Context, Config, clusterStatus, time.Duration) (enrollment.ClusterQuorumFacts, bool) {
			return enrollment.ClusterQuorumFacts{}, false
		}
		httpAddr := newReadyzServer(t, func(w http.ResponseWriter) {
			w.Header().Set(businessRefusalHeader, refusalNoKnownLeader)
			answerNotReady(w)
		})
		report, err := ObserveClusterStatus(context.Background(), Config{DataDir: root}, httpAddr, time.Second)
		if !errors.Is(err, ErrBusinessStatusNotReady) || !strings.Contains(report, "Overall: not ready (") {
			t.Fatalf("evicted member must stay not ready, got err=%v\n%s", err, report)
		}
	})
}
