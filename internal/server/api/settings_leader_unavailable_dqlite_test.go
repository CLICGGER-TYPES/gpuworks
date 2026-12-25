//go:build linux && dqlite

package api

import (
	"fmt"
	"testing"

	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// During an election the replicated driver cannot open a connection and
// reports its no-leader sentinel. The settings read retries on it; when the
// budget ends, the store's answer (CLUSTER_LEADER_CHANGING, ADR 0147 decision
// 3 A) is what the request gets.
func TestNoAvailableLeaderIsRetriedAndThenHandedOff(t *testing.T) {
	for _, err := range []error{
		dqlitedriver.ErrNoAvailableLeader,
		fmt.Errorf("open connection: %w", dqlitedriver.ErrNoAvailableLeader),
	} {
		if !transientClusterReadError(store.ReplicatedBackend(), err) || !retryableSettingsRead(store.ReplicatedBackend(), err) {
			t.Errorf("%v is not retried", err)
		}
		// The SQLite backend does not know the replicated driver's sentinel.
		if transientClusterReadError(store.RuntimeBackend{}, err) {
			t.Errorf("%v classified without the replicated backend", err)
		}
	}
}
