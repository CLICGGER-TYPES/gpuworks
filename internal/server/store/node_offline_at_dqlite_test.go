//go:build linux && dqlite

package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// SetNodesOfflineAt's conditional guard behaves the same on a real replicated
// dqlite store (across mixed timezones and sub-second timestamps), and the
// store exposes the database node's LocalLeadership without I/O (ADR 0110
// decision 12.6, GWKS-1012).
//
//	go test -tags dqlite ./internal/server/store -count=1 -run '^TestSetNodesOfflineAtConditionalOnDqlite$'
func TestSetNodesOfflineAtConditionalOnDqlite(t *testing.T) {
	ctx := dqliteTestContext(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := OpenRuntimeWith(ctx, filepath.Join(dir, "gpuworks.db"), bus.New(), OpenOptions{Backend: ReplicatedBackend()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	verifySetNodesOfflineAtConditional(t, st)

	// The single-member replicated database node reports itself leading via
	// DatabaseLocalLeadership (pure in-memory read).
	deadline := time.Now().Add(5 * time.Second)
	for {
		local := st.DatabaseLocalLeadership()
		if local.Known && local.Leading {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("DatabaseLocalLeadership never reported leading: %+v", local)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
