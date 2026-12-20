//go:build linux && dqlite

package cli

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// GWKS-905: stopping the database leader and an idle follower together in a
// three-member cluster (leaving one follower running without majority) must
// exit 0 cleanly on both stopped members within the stop budget, with their
// database helpers stopped on interrupt and no business-generation timeout.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_DQLITE_CLIENT=upstream GPUWORKS_TEST_STRICT=1 go test -tags=dqlite,nosqlite3 ./internal/server/cli -count=1 -run '^TestServeStopLeaderAndFollowerTogetherExitsZero$'
func TestServeStopLeaderAndFollowerTogetherExitsZero(t *testing.T) {
	members := newThreeMemberServeCluster(t)
	leader, followers := leaderWithTermRunning(t, members, 2*time.Minute)
	idleFollower := followers[0]

	leaderFrom := logSize(t, leader)
	followerFrom := logSize(t, idleFollower)

	type stopResult struct {
		member *clusterServeMember
		from   int
		err    error
		took   time.Duration
	}
	results := make([]stopResult, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		err, took := idleFollower.stop(t, 30*time.Second)
		results[0] = stopResult{member: idleFollower, from: followerFrom, err: err, took: took}
	}()
	go func() {
		defer wg.Done()
		err, took := leader.stop(t, 30*time.Second)
		results[1] = stopResult{member: leader, from: leaderFrom, err: err, took: took}
	}()
	wg.Wait()

	for _, res := range results {
		logged, _ := os.ReadFile(res.member.log)
		if res.err != nil {
			res.member.dump(t)
			var exit *exec.ExitError
			if errors.As(res.err, &exit) {
				t.Fatalf("%s exited %d after %s, want 0", res.member.name, exit.ExitCode(), res.took)
			}
			t.Fatalf("%s stop error after %s: %v", res.member.name, res.took, res.err)
		}
		if res.took > stopBudget {
			res.member.dump(t)
			t.Fatalf("%s took %s to stop, want at most %s", res.member.name, res.took, stopBudget)
		}
		stopLog := string(logged[res.from:])
		if !strings.Contains(stopLog, `msg="database node stopped"`) || !strings.Contains(stopLog, "exit=interrupt") {
			t.Fatalf("%s recorded no clean database helper stop:\n%s", res.member.name, stopLog)
		}
		for _, forbidden := range []string{"stop joined business generation", "close server resources", "cluster member stop step failed"} {
			if strings.Contains(stopLog, forbidden) {
				t.Fatalf("%s logged shutdown failure %q:\n%s", res.member.name, forbidden, stopLog)
			}
		}
		t.Logf("%s stopped cleanly (exit 0 in %s)", res.member.name, res.took)
	}
}
