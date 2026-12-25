//go:build linux && dqlite

package store

import (
	"os"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// The audited writes on the real replicated database.
//
//	go test -tags dqlite ./internal/server/store -count=1 -run '^TestAuditedWritesOnDqlite$'
func TestAuditedWritesOnDqlite(t *testing.T) {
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
	verifyAuditedWritesWithoutAudit(t, st)
}
