//go:build linux && dqlite

package app

import (
	"net/http"
	"testing"
	"time"
)

// GWKS-826: at slow storage tiers (where memberReachDropAfter stretches to
// 10+ s), a cut member route to the leader drops packets and is judged down
// on the second failed probe (~4 s). The relaying follower must end its
// relayed agent control connections immediately on that down verdict instead
// of holding them until memberReachDropAfter — especially when the cut
// follower holds the VIP and the agent cannot learn stale_session through
// another member.
func TestDroppedMemberRouteEndsRelayedSessionsOnVerdictAtSlowStorageTier(t *testing.T) {
	useTier(t, "slow-storage@170ms")
	floor := memberReachDropAfter()
	if floor < 9*time.Second {
		t.Fatalf("slow-storage@170ms floor = %s, want >= 9s so the test distinguishes the verdict from the floor", floor)
	}

	c := newForwardCluster(t, 1, 2)
	proxy := newCutProxy(t, c.members[1].route.Addr().String())
	follower := c.members[2]
	follower.forward.SetMemberRoute(1, proxy.addr())
	relayAgentsThrough(follower, &fakeLeaderSessions{})
	c.lead(1)

	agent, _ := dialAgent(t, follower)
	waitReadyz(t, follower, http.StatusOK, "", 10*time.Second)

	proxy.setCut(true)
	run := waitFailingRun(t, follower, 1)
	waitReadyz(t, follower, http.StatusServiceUnavailable, refusalLeaderUnreachable, floor)
	if agent.connected(2 * time.Second) {
		t.Fatalf("relayed agent control connection stayed open %s after first failed probe (floor %s); expected immediate drop on down verdict",
			time.Since(run.failingSince).Round(time.Millisecond), floor)
	}
	elapsed := time.Since(run.failingSince)
	if elapsed >= floor {
		t.Fatalf("relayed agent control connection dropped %s after first failed probe, expected strictly before stretched floor %s",
			elapsed.Round(time.Millisecond), floor)
	}
	for deadline := time.Now().Add(5 * time.Second); follower.forward.agents.relay.Count() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("follower still relays %d agent sessions after down verdict", follower.forward.agents.relay.Count())
		}
	}
}
