//go:build linux && dqlite

package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
)

// Stopping the former leader immediately after `cluster upgrade lead` hands
// leadership to a follower must exit 0 with its database helper stopped cleanly
// (GWKS-1216).
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_DQLITE_CLIENT=upstream GPUWORKS_TEST_STRICT=1 go test -tags=dqlite,nosqlite3 ./internal/server/cli -count=1 -run '^TestServeStopAfterLeadExitsZero$'
func TestServeStopAfterLeadExitsZero(t *testing.T) {
	members := newThreeMemberServeCluster(t)
	leader, followers := leaderWithTermRunning(t, members, 2*time.Minute)
	target := followers[0]

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	resp, err := app.ClusterUpgradeStep(ctx, target.cfg(), enrollment.ClusterUpgradeLead, time.Minute)
	if err != nil || resp.Refused != "" || resp.Error != "" {
		leader.dumpTail(t, 80)
		target.dumpTail(t, 80)
		t.Fatalf("lead on %s: %v (refused %q, error %q)", target.name, err, resp.Refused, resp.Error)
	}
	// Wait until another member leads the database and the old leader sees
	// itself step down (mirroring E10).
	target.await(t, "leadership moved away from "+leader.name, time.Minute, func() bool {
		_, oldLeads := memberLeads(leader)
		if oldLeads {
			return false
		}
		for _, m := range followers {
			if _, leads := memberLeads(m); leads {
				return true
			}
		}
		return false
	})

	stopFrom := logSize(t, leader)
	err, took := leader.stop(t, 30*time.Second)
	logged, _ := os.ReadFile(leader.log)
	if err != nil {
		leader.dump(t)
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			t.Fatalf("%s stopped after lead exited %d after %s, want 0", leader.name, exit.ExitCode(), took)
		}
		t.Fatalf("%s stopped after lead: %v after %s", leader.name, err, took)
	}
	if took > stopBudget {
		leader.dump(t)
		t.Fatalf("%s stopped after lead took %s, want at most %s", leader.name, took, stopBudget)
	}
	stopLog := string(logged[stopFrom:])
	if !strings.Contains(stopLog, `msg="database node stopped"`) || !strings.Contains(stopLog, "exit=interrupt") {
		t.Fatalf("no clean database helper stop recorded after lead:\n%s", stopLog)
	}
	for _, forbidden := range []string{"stop joined business generation", "close server resources", "cluster member stop step failed"} {
		if strings.Contains(stopLog, forbidden) {
			t.Fatalf("unexpected shutdown failure %q in log:\n%s", forbidden, stopLog)
		}
	}
	t.Logf("%s stopped cleanly after lead (exit 0 in %s)", leader.name, took)
}
