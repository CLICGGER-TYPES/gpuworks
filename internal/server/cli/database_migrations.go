package cli

import (
	"encoding/json"
	"io"

	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// databaseMigrationsCommand prints the schema this build brings a database
// to (store.SchemaInventory) as one line of JSON. A cluster upgrade asks the
// installed and the new server for it to decide whether the new one changes
// the schema; an earlier release does not know the command, and the caller
// then treats the upgrade as one that does.
const databaseMigrationsCommand = "database-migrations"

func printSchemaInventory(w io.Writer, extensions app.Extensions) error {
	return json.NewEncoder(w).Encode(store.SchemaInventoryOf(app.MigrationSets(extensions), app.AuditEnabled(extensions)))
}
