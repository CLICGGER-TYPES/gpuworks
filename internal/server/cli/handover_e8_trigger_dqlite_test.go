//go:build linux && dqlite && hamatrix

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

// TestHandoverE8TriggerExits75InsteadOfSIGXFSZ verifies that with
// handoverIgnoreSIGXFSZEnv=1 set on the serve cluster (as newHandoverCluster
// sets), helperWriteFails triggers the real database local-write-failed path
// (exit 75, server logs CLUSTER_DATABASE_LOCAL_WRITE_FAILED) and leadership
// hands over cleanly to another member instead of killing the helper with
// SIGXFSZ (GWKS-1066).
func TestHandoverE8TriggerExits75InsteadOfSIGXFSZ(t *testing.T) {
	t.Setenv(handoverIgnoreSIGXFSZEnv, "1")
	tier := storagetier.Standard
	members := newThreeMemberServeClusterOnTier(t, tier)
	c := &handoverCluster{root: t, members: members, extra: map[uint]int{}}
	var addresses []string
	names := map[string]string{}
	for _, m := range members {
		addresses = append(addresses, m.http)
		names[m.http] = m.name
	}
	c.entry = newHandoverEntry(t, addresses, names, entryCheckFor(tier))
	t.Cleanup(func() { c.keepLogsOnFailure(t) })
	c.token = c.login(t)

	leader := c.leadership(t, nil, 3*time.Minute)

	// Drive modest writes while helperWriteFails runs (mirroring the in-flight
	// traffic in the handover matrix) so the open Raft segment advances past
	// 128 KiB and the remaining majority commits an entry that fails to append
	// on the limited member.
	stopWrites := make(chan struct{})
	writesDone := make(chan struct{})
	go func() {
		defer close(writesDone)
		client := &http.Client{Timeout: 5 * time.Second}
		for i := 0; ; i++ {
			select {
			case <-stopWrites:
				return
			default:
			}
			body, _ := json.Marshal(map[string]any{
				"name": fmt.Sprintf("e8-probe-key-%d", i),
			})
			req, err := http.NewRequest(http.MethodPost, c.entry.url()+"/api/v1/api-keys", bytes.NewReader(body))
			if err == nil {
				req.Header.Set("Authorization", "Bearer "+c.token)
				req.Header.Set("Content-Type", "application/json")
				if resp, doErr := client.Do(req); doErr == nil {
					_ = resp.Body.Close()
				}
			}
			select {
			case <-stopWrites:
				return
			case <-time.After(150 * time.Millisecond):
			}
		}
	}()
	defer func() {
		close(stopWrites)
		<-writesDone
	}()

	c.helperWriteFails(t, leader)
	next := c.leadership(t, c.followersOf(leader), 2*time.Minute)
	if next == leader {
		t.Fatalf("leadership did not move off %s after helperWriteFails", leader.name)
	}
	c.restart(t, leader)
	settled := c.leadership(t, nil, 2*time.Minute)
	t.Logf("E8 triggered exit 75 on %s; leadership moved to %s, settled on %s after restart", leader.name, next.name, settled.name)
}
