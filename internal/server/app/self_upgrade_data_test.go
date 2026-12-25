package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/datafloor"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run TestSelfUpgradeRefusesAReleaseTooOldForTheData ./internal/server/app/

// The console refuses an archive whose release is older than the live data
// allows (ADR 0094 decision 7.4): once the tenancy marker is at version 2,
// a release below the floor is SERVER_RELEASE_TOO_OLD_FOR_DATA naming the
// release, the floor and the marker, before anything is backed up, swapped
// or restarted. Markers that cannot be read refuse such a release too; a
// release at the floor, or data that never had a second tenant, upgrades.
func TestSelfUpgradeRefusesAReleaseTooOldForTheData(t *testing.T) {
	twoTenants := func() ([]extapi.Marker, error) {
		return []extapi.Marker{{Name: datafloor.TenancyMarker, Version: datafloor.TenancyReleaseFloorVersion, WrittenBy: "v26.12.0"}}, nil
	}
	auditEvents := func() ([]extapi.Marker, error) {
		return []extapi.Marker{{Name: datafloor.TenancyMarker, Version: 1}, {Name: datafloor.AuditMarker, Version: 1, WrittenBy: datafloor.AuditReleaseNeeds}}, nil
	}
	unreadable := func() ([]extapi.Marker, error) { return nil, errors.New("database is locked") }
	refused := func(t *testing.T, markers func() ([]extapi.Marker, error), release string) error {
		t.Helper()
		settings, dir, restarts := installedTree(t)
		settings.markers = markers
		_, err := settings.Upgrade(context.Background(), bytes.NewReader(releaseArchive(t, release)), "admin", dto.ServerUpgradeSelection{})
		if err == nil {
			t.Fatalf("switching to %s was allowed", release)
		}
		if *restarts != 0 {
			t.Fatal("a refused upgrade restarted the server")
		}
		if binary, _ := os.ReadFile(filepath.Join(dir, "gpuworks")); !bytes.Contains(binary, []byte("gpuworks v1.0.0")) {
			t.Fatalf("binary changed: %q", binary)
		}
		if entries, _ := os.ReadDir(filepath.Join(dir, "backups")); len(entries) != 0 {
			t.Fatalf("a refused upgrade left a backup: %v", entries)
		}
		return err
	}

	// The console's list of releases asks the same question without an
	// archive, and gets the same answers.
	listed, _, _ := installedTree(t)
	listed.markers = twoTenants
	if err := listed.ReleaseRefusedByData("v26.11.4", "2026-12-02T00:00:00Z"); err == nil {
		t.Fatal("the list may choose v26.11.4 on data that had a second tenant")
	}
	if err := listed.ReleaseRefusedByData("v26.12.0", "2026-12-02T00:00:00Z"); err != nil {
		t.Fatalf("the list may not choose the floor: %v", err)
	}

	err := refused(t, twoTenants, "v26.11.4")
	var settingsErr *api.ServerSettingsError
	if !errors.As(err, &settingsErr) || settingsErr.Code != messages.ErrorServerReleaseTooOldForData ||
		settingsErr.Params["release"] != "v26.11.4" || settingsErr.Params["needs"] != datafloor.ReleaseFloor ||
		settingsErr.Params["marker"] != datafloor.TenancyMarker || settingsErr.Params["version"] != datafloor.TenancyReleaseFloorVersion {
		t.Fatalf("err = %#v, want %s naming v26.11.4 and %s", err, messages.ErrorServerReleaseTooOldForData, datafloor.ReleaseFloor)
	}
	if err := refused(t, auditEvents, "v26.11.4"); !errors.As(err, &settingsErr) || settingsErr.Code != messages.ErrorServerReleaseTooOldForData ||
		settingsErr.Params["marker"] != "audit" || settingsErr.Params["needs"] != datafloor.AuditReleaseNeeds {
		t.Fatalf("one tenant's data with audit events = %#v, want %s naming the audit marker", err, messages.ErrorServerReleaseTooOldForData)
	}
	listed.markers = auditEvents
	if err := listed.ReleaseRefusedByData("v26.11.4", ""); err == nil {
		t.Fatal("the list may choose v26.11.4 on data with audit events")
	}
	if err := listed.ReleaseRefusedByData("v26.12.0", ""); err != nil {
		t.Fatalf("the list may not choose the floor on data with audit events: %v", err)
	}
	settingsErr = nil
	if err := refused(t, unreadable, "v26.11.4"); errors.As(err, &settingsErr) {
		t.Fatalf("unreadable markers answered %s, want the read error", settingsErr.Code)
	}

	for name, c := range map[string]struct {
		markers func() ([]extapi.Marker, error)
		release string
	}{
		"a release at the floor": {func() ([]extapi.Marker, error) { t.Fatal("markers read for a release at the floor"); return nil, nil }, "v26.12.0"},
		"one tenant only": {func() ([]extapi.Marker, error) {
			return []extapi.Marker{{Name: datafloor.TenancyMarker, Version: 1, WrittenBy: "v26.11.0"}}, nil
		}, "v26.11.4"},
	} {
		settings, _, restarts := installedTree(t)
		settings.markers = c.markers
		if _, err := settings.Upgrade(context.Background(), bytes.NewReader(releaseArchive(t, c.release)), "admin", dto.ServerUpgradeSelection{}); err != nil || *restarts != 1 {
			t.Fatalf("%s: err = %v, restarts = %d", name, err, *restarts)
		}
	}
}
