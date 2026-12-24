package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/datafloor"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'Audit' ./internal/server/cli/

// auditModule is a module of a build that keeps audit events.
type auditModule struct{}

func (auditModule) Name() string    { return "auditing" }
func (auditModule) UsesAuditStore() {}

var auditBuild = Options{Extensions: app.Extensions{Modules: []app.Module{auditModule{}}}}

// keepAuditEvents opens the database of data the way auditBuild does, which
// gives it the audit table and marker.
func keepAuditEvents(t *testing.T, data string) {
	t.Helper()
	st, err := store.OpenWith(filepath.Join(data, "gpuworks.db"), bus.New(), store.OpenOptions{Audit: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
}

// Once a build that keeps audit events has opened a database, the maintenance
// commands of a build that records none refuse it with AUDIT_REQUIRED and
// change nothing, plugin compat says so without writing, and the commands of
// the first build go on working.
func TestCommandsOfABuildWithoutAuditEventsRefuseTheDatabase(t *testing.T) {
	data := t.TempDir()
	db := seedAdmin(t, data)
	keepAuditEvents(t, data)
	reset := func(o Options, password string) error {
		return o.resetPassword(discardLog(), []string{"--data", data, "--password", password})
	}
	for name, err := range map[string]error{
		"reset-password": reset(Options{}, "new-admin-password-2026"),
		"migrate":        (Options{}).migrate(discardLog(), []string{"--data", data}),
	} {
		var refusal *messages.ProductError
		if !errors.As(err, &refusal) || refusal.Code() != messages.ErrorAuditRequired {
			t.Errorf("%s = %v, want %s", name, err, messages.ErrorAuditRequired)
		}
	}
	before, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := (Options{}).pluginCompat([]string{"--data", data}, &out); !errors.Is(err, errCompatFindings) ||
		!strings.Contains(out.String(), "refuses to start: audit: ") || !strings.Contains(out.String(), "(AUDIT_REQUIRED)") {
		t.Errorf("plugin compat = %v\n%s", err, out.String())
	}
	if after, err := os.ReadFile(db); err != nil || !bytes.Equal(before, after) {
		t.Errorf("plugin compat wrote to the database (%v)", err)
	}

	out.Reset()
	if err := auditBuild.pluginCompat([]string{"--data", data}, &out); err != nil {
		t.Errorf("plugin compat of the build with audit events = %v\n%s", err, out.String())
	}
	if err := auditBuild.migrate(discardLog(), []string{"--data", data}); err != nil {
		t.Errorf("migrate of the build with audit events = %v", err)
	}
	if err := reset(auditBuild, "new-admin-password-2026"); err != nil {
		t.Errorf("reset-password of the build with audit events = %v", err)
	}
}

// gpuworks upgrade, which asks this guard with --force too, refuses a release
// that reads no marker once the database keeps audit events, with one tenant.
func TestReleaseGuardReadsTheAuditMarker(t *testing.T) {
	data := t.TempDir()
	seedAdmin(t, data)
	guard := func(release string) error {
		return (Options{}).releaseGuard(context.Background(), data, release, "")
	}
	if err := guard("v26.11.4"); err != nil {
		t.Fatalf("without audit events = %v", err)
	}
	keepAuditEvents(t, data)
	var refusal *messages.ProductError
	if err := guard("v26.11.4"); !errors.As(err, &refusal) || refusal.Code() != messages.ErrorServerReleaseTooOldForData ||
		refusal.Params()["marker"] != "audit" || refusal.Params()["needs"] != datafloor.AuditReleaseNeeds {
		t.Errorf("a release below the floor = %v, want the refusal for the audit marker", err)
	}
	for _, release := range []string{"v26.12.0", "v26.13.0", "v27.1.0"} {
		if err := guard(release); err != nil {
			t.Errorf("%s = %v, want no refusal", release, err)
		}
	}
}
