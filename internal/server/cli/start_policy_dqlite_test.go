//go:build linux && dqlite

package cli

import (
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A build serving the replicated database refuses a SQLite main database at
// the start guard with the store's own error, naming the installation the
// configuration belongs to (docs/adr/0093 amendments R3 and R4).
func TestReplicatedStartPolicyRefusesSQLite(t *testing.T) {
	useServedBackend(t)
	policy := Options{}.startPolicy(app.Config{DBPath: "/srv/gpuworks/server/data/gpuworks.db", ConfigPath: "/srv/gpuworks/server/server.yaml"})
	if policy.RefuseSQLite == nil {
		t.Fatal("a replicated build accepts a SQLite main database")
	}
	var required *store.SQLiteConversionRequiredError
	err := policy.RefuseSQLite("/srv/gpuworks/server/data/gpuworks.db")
	if !errors.As(err, &required) || required.Database != "/srv/gpuworks/server/data/gpuworks.db" || required.InstallDir != "/srv/gpuworks/server" {
		t.Fatalf("refusal = %#v", err)
	}
}
