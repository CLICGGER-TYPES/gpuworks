//go:build linux && dqlite

package store

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// A request's write on a replicated store reaches the request's write ledger
// at both places that mark a COMMIT: the store, as it sends the COMMIT
// (commitSent, which a route's counting test observes), and the cluster's
// transaction connector, right before the COMMIT leaves for the leader. The
// connector's mark is the one that holds when the COMMIT's answer is lost, so
// the request's context must reach it through GORM, the watched pool and the
// writer's pool (ADR 0147 decision 3 B). The connector marks without telling
// the observer: what the ledger holds beyond what the observer saw is its
// mark, one per COMMIT.
//
// GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 GPUWORKS_DQLITE_CLIENT=upstream CGO_ENABLED=0 go test -tags dqlite,nosqlite3 -run 'TestARequestsWriteOnAReplicatedStoreIsMarkedByTheConnector' ./internal/server/store/
func TestARequestsWriteOnAReplicatedStoreIsMarkedByTheConnector(t *testing.T) {
	ctx := dqliteTestContext(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := OpenRuntimeWith(ctx, filepath.Join(dir, "gpuworks.db"), bus.New(), OpenOptions{Backend: ReplicatedBackend()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	dep, err := st.CreateDeployment(&Deployment{Name: "ledger-connector", ServedName: "ledger-connector", State: "active"})
	if err != nil {
		t.Fatal(err)
	}

	request, ledger, end := rpccontext.OpenLedger(ctx)
	defer end()
	var observed atomic.Int64
	stop := rpccontext.ObserveLedgers(rpccontext.LedgerObserver{Sent: func(ctx context.Context, s rpccontext.Send) {
		if s == rpccontext.CommitSend && rpccontext.LedgerFrom(ctx) == ledger {
			observed.Add(1)
		}
	}})
	defer stop()

	if err := st.DeleteDeploymentContext(request, dep.ID); err != nil {
		t.Fatal(err)
	}
	store, connector := observed.Load(), ledger.Marks(rpccontext.CommitSend)-observed.Load()
	if store != 1 || connector != 1 {
		t.Fatalf("one deletion on a request's context: the store marked %d COMMITs and the connector %d, want 1 and 1", store, connector)
	}
}
