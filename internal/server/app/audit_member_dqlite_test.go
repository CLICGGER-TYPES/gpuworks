//go:build linux && dqlite

package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// A cluster member of a build that keeps audit events is refused before its
// database process starts: the replicated database does not keep them yet.
func TestAMemberWithAuditEventsIsRefused(t *testing.T) {
	data := t.TempDir()
	if err := os.Chmod(data, 0o700); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(data, "gpuworks.db")
	if err := os.Mkdir(db+".join", 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{DataDir: data, DBPath: db, Extensions: Extensions{Modules: []Module{auditModule{"auditing"}}}}
	if a, err := openClosedMember(cfg, bus.New(), nil); a != nil || err == nil || !strings.Contains(err.Error(), "not supported on the replicated database") {
		t.Fatalf("a member with audit events = %v, %v; want the refusal", a, err)
	}
}
