package seed

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
)

// The built-in templates' docker_args pass the rules an imported template is
// held to.
func TestBuiltinDockerArgsPassTheWriteRules(t *testing.T) {
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	if err := inferencecatalog.ValidateWrittenDockerArgs(catalog); err != nil {
		t.Fatal(err)
	}
}
