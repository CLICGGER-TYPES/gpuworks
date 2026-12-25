//go:build linux && dqlite

package app

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"syscall"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

// useTier runs the rest of the test at the storage tier named.
func useTier(t *testing.T, name string) storagetier.Tier {
	t.Helper()
	tier, err := storagetier.Parse(name)
	if err != nil {
		t.Fatal(err)
	}
	previous := cluster.ProcessStorageTier()
	t.Cleanup(func() { cluster.UseStorageTier(previous) })
	cluster.UseStorageTier(tier)
	return tier
}

// resettingListener accepts connections and resets each at once (SO_LINGER
// 0), as a host whose stack answers the connection with RST does.
func resettingListener(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.(*net.TCPConn).SetLinger(0)
			_ = conn.Close()
		}
	}()
	return ln.Addr().String()
}

// closedAddress is an address on which nothing listens: a dial is refused.
func closedAddress(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// The probe tells a refused route from any other failure through the real
// dial path: the forward transport, dialMemberRoute and TLS, against a real
// closed port, a real reset, a relay that really drops everything, a live
// leader that answers 403, and an admission that fails on this member before
// the dial. Only the peer's network answering no is refused (ADR 0106
// decision 6).
//
//	make test-dqlite-engine DQLITE_ENGINE_PKGS=./internal/server/app GO_TEST_FLAGS='-run ^TestRouteProbeTellsARefusedRouteFromOtherFailures$'
func TestRouteProbeTellsARefusedRouteFromOtherFailures(t *testing.T) {
	c := newUnprobedForwardCluster(t, 2)
	healthy := newFakeLeaderRoute(t, c, 9, http.StatusNoContent, "")
	dropped := newCutProxy(t, healthy.addr)
	dropped.setCut(true)
	forbidding := newFakeLeaderRoute(t, c, 10, http.StatusForbidden, refusalPeerNotAdmitted)
	killed := newFakeLeaderRoute(t, c, 11, http.StatusNoContent, "")
	killed.kill()

	for _, tc := range []struct {
		name    string
		address string
		want    reachFailure
	}{
		{"leader answers", healthy.addr, reachNotFailed},
		{"nothing listens", closedAddress(t), reachRefused},
		{"leader process killed", killed.addr, reachRefused},
		{"connection reset", resettingListener(t), reachRefused},
		{"packets dropped", dropped.addr(), reachOtherFailure},
		{"leader does not admit this member", forbidding.addr, reachOtherFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			follower := c.members[2].forward
			follower.SetMemberRoute(9, tc.address) // a new transport for the new address
			started := time.Now()
			got, answered, _ := follower.askReach(context.Background(), follower.proxyTo(9), tc.address)
			if !answered || got != tc.want {
				t.Fatalf("probe = %v answered=%v after %s, want %v", got, answered, time.Since(started), tc.want)
			}
			if tc.want == reachRefused && time.Since(started) > time.Second {
				t.Fatalf("a refused probe took %s", time.Since(started))
			}
		})
	}

	t.Run("admission fails before the dial", func(t *testing.T) {
		follower := c.members[2].forward
		follower.mu.Lock()
		peerTLS := follower.peerTLS
		follower.peerTLS = func(context.Context, uint64, string) (*tls.Config, error) {
			// Whatever the admission's failure wraps (here the refusal a
			// grant's own database dial got), it is this member's side.
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		}
		follower.mu.Unlock()
		follower.SetMemberRoute(9, healthy.addr)
		t.Cleanup(func() {
			follower.mu.Lock()
			follower.peerTLS = peerTLS
			follower.mu.Unlock()
		})
		got, answered, _ := follower.askReach(context.Background(), follower.proxyTo(9), healthy.addr)
		if !answered || got != reachOtherFailure {
			t.Fatalf("probe = %v answered=%v, want %v whatever the admission's error wraps", got, answered, reachOtherFailure)
		}
	})
}

// readyzStaysOK requires a member's readyz to stay 200 for d, polled.
func readyzStaysOK(t *testing.T, m *forwardMember, d time.Duration, what string) {
	t.Helper()
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if status, refusal := readyz(t, m); status != http.StatusOK {
			t.Fatalf("%s: readyz = %d %q", what, status, refusal)
		}
	}
}

// waitFailingRun waits for the follower's first failed probe to leader and
// returns its run.
func waitFailingRun(t *testing.T, m *forwardMember, leader uint64) memberReach {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if reach := m.forward.reach.Load(); reach != nil && reach.leader == leader && reach.failures >= 1 {
			return *reach
		}
		if time.Now().After(deadline) {
			t.Fatal("no probe failed")
		}
	}
}

// When the leader process is killed, its route refuses at once while the
// followers still see it lead until the election ends. A run of refusals is
// judged no earlier than one leader-observation freshness after its first
// failed probe (memberReachDropAfter), so a follower stays ready through the
// election, at every tier: the new leader observed before then starts a new
// verdict. With no election (the dead leader keeps looking fresh, here held
// so), the run is judged down at the floor, not before and not much after.
// The probe interval and timeout are the same at every tier.
//
//	make test-dqlite-engine DQLITE_ENGINE_PKGS=./internal/server/app GO_TEST_FLAGS='-run ^TestAKilledLeaderKeepsFollowersReadyThroughTheElection$'
func TestAKilledLeaderKeepsFollowersReadyThroughTheElection(t *testing.T) {
	for _, name := range []string{"standard", "slow-storage@160ms"} {
		t.Run(name, func(t *testing.T) {
			useTier(t, name)
			floor := memberReachDropAfter()

			t.Run("election", func(t *testing.T) {
				c := newForwardCluster(t, 2, 3)
				follower := c.members[2]
				old := newFakeLeaderRoute(t, c, 9, http.StatusNoContent, "")
				follower.forward.SetMemberRoute(9, old.addr)
				c.lead(9)
				old.waitProbes(t, 1)
				old.kill()
				run := waitFailingRun(t, follower, 9)
				// The election at @160 took about 2.4–5 s in the field; hold
				// the old leader until shortly before the floor.
				election := floor - time.Since(run.failingSince) - 500*time.Millisecond
				readyzStaysOK(t, follower, election, "during the election after a leader kill")
				if reach := follower.forward.reach.Load(); reach.failures < memberReachFailuresDown {
					t.Fatalf("only %d probes failed during the election; the floor, not the count, must have held the verdict", reach.failures)
				}
				follower.leader.Store(3)
				c.members[3].leader.Store(3)
				readyzStaysOK(t, follower, floor, "after the new leader was observed")
			})

			t.Run("no election", func(t *testing.T) {
				c := newForwardCluster(t, 2)
				follower := c.members[2]
				old := newFakeLeaderRoute(t, c, 9, http.StatusNoContent, "")
				follower.forward.SetMemberRoute(9, old.addr)
				c.lead(9)
				old.waitProbes(t, 1)
				old.kill()
				run := waitFailingRun(t, follower, 9)
				waitReadyz(t, follower, http.StatusServiceUnavailable, refusalLeaderUnreachable, floor+5*time.Second)
				took := time.Since(run.failingSince)
				if took < floor {
					t.Fatalf("a refused run was judged %s after its first failure, before the floor %s", took, floor)
				}
				if took > floor+2*memberLeaderObserveInterval+500*time.Millisecond {
					t.Fatalf("a refused run was judged %s after its first failure, well after the floor %s", took, floor)
				}
			})
		})
	}
}

// A route whose packets are dropped times out, and a run with a timeout is
// judged on its second failure, without the floor: at @160 as at standard,
// about 2 probe timeouts after the first failed probe started (ADR 0106
// decision 6: 4–6.5 s after the cut when packets are dropped). A run that was
// refused first and then timed out is judged the same way: the timeout says
// the route, not an election, is at fault.
//
//	make test-dqlite-engine DQLITE_ENGINE_PKGS=./internal/server/app GO_TEST_FLAGS='-run ^TestADroppedRouteIsJudgedWithoutTheElectionFloor$'
func TestADroppedRouteIsJudgedWithoutTheElectionFloor(t *testing.T) {
	for _, name := range []string{"standard", "slow-storage@160ms"} {
		t.Run(name, func(t *testing.T) {
			useTier(t, name)
			// Two timeouts, plus the 0.5 s tick each probe waits for, plus
			// slack for a loaded machine. Below the @160 floor (9.6 s).
			bound := memberReachFailuresDown*memberReachTimeout + 2*memberLeaderObserveInterval + 1500*time.Millisecond

			t.Run("dropped", func(t *testing.T) {
				c := newForwardCluster(t, 1, 2)
				proxy := newCutProxy(t, c.members[1].route.Addr().String())
				follower := c.members[2]
				follower.forward.SetMemberRoute(1, proxy.addr())
				c.lead(1)
				waitReadyz(t, follower, http.StatusOK, "", 10*time.Second)
				proxy.setCut(true)
				cut := time.Now()
				run := waitFailingRun(t, follower, 1)
				waitReadyz(t, follower, http.StatusServiceUnavailable, refusalLeaderUnreachable, bound)
				if took := time.Since(run.failingSince); took > bound {
					t.Fatalf("a dropped route was judged %s after its first failed probe, want within %s", took, bound)
				}
				if reach := follower.forward.reach.Load(); !reach.unrefused {
					t.Fatalf("a dropped route's run counts as refused: %+v", reach)
				}
				t.Logf("judged %s after the cut", time.Since(cut))
			})

			t.Run("refused then dropped", func(t *testing.T) {
				c := newForwardCluster(t, 1, 2)
				proxy := newCutProxy(t, c.members[1].route.Addr().String())
				follower := c.members[2]
				follower.forward.SetMemberRoute(1, proxy.addr())
				c.lead(1)
				waitReadyz(t, follower, http.StatusOK, "", 10*time.Second)
				// Refused first: new connections are closed at once, and the
				// idle ones go so that the probe has to dial.
				proxy.refuseNew.Store(true)
				if transport, ok := follower.forward.proxyTo(1).Transport.(*http.Transport); ok {
					transport.CloseIdleConnections()
				}
				run := waitFailingRun(t, follower, 1)
				if run.unrefused {
					t.Fatalf("a closed connection counts as another failure: %+v", run)
				}
				// Then the route drops packets.
				proxy.setCut(true)
				proxy.refuseNew.Store(false)
				waitReadyz(t, follower, http.StatusServiceUnavailable, refusalLeaderUnreachable, bound)
				if took := time.Since(run.failingSince); took > bound || took >= memberReachDropAfter() && name != "standard" {
					t.Fatalf("a run refused then dropped was judged %s after its first failed probe, want within %s and before the floor %s", took, bound, memberReachDropAfter())
				}
			})
		})
	}
}
