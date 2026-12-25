package selfinstall

import (
	"context"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/uninstallcheck"
)

// An uninstall that was given no way to read the database, or whose reader
// answered nothing, reports server.database unknown with the code of which
// it was, and both refuse the uninstall: neither is an empty inventory.
func TestUninstallNamesWhyTheDatabaseWasNotInspected(t *testing.T) {
	for _, tc := range []struct {
		name      string
		resources func(context.Context, Layout) []uninstallcheck.Item
		code      string
	}{
		{"no reader", nil, messages.ErrorUninstallDatabaseNotInspected},
		{"a reader that answers nothing", func(context.Context, Layout) []uninstallcheck.Item { return nil }, messages.ErrorUninstallDatabaseNoObservations},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := uninstallFixture(t)
			report, err := h.installer.Uninstall(context.Background(), UninstallRequest{Resources: tc.resources, DryRun: true}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var found *uninstallcheck.Item
			for i := range report.Checklist {
				if report.Checklist[i].ID == "server.database" {
					found = &report.Checklist[i]
				}
			}
			if found == nil || found.Status != uninstallcheck.Unknown || found.Code != tc.code || found.Action == "" || len(found.Params) != 0 {
				t.Fatalf("server.database = %+v, want unknown with code %s", found, tc.code)
			}
			if _, declared := messages.UninstallDatabaseCodes()[tc.code]; !declared {
				t.Fatalf("%s has no client text check", tc.code)
			}
			if _, err := h.installer.Uninstall(context.Background(), UninstallRequest{Resources: tc.resources, Yes: true}, nil); err == nil {
				t.Fatal("an uninstall with an unknown database went ahead")
			}
		})
	}
}
