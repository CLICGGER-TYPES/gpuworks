package compat

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/extpkg/layout"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

func TestCheckStartupRefusesUnknownAndNewerCoreMarkers(t *testing.T) {
	if err := CheckStartup(nil, false); err != nil {
		t.Fatalf("no markers = %v", err)
	}
	// Package data markers never stop the core.
	if err := CheckStartup([]extapi.Marker{{Name: extapi.PluginDataMarker("acme_x"), Version: 9, WrittenBy: "v29.0.0"}}, false); err != nil {
		t.Fatalf("package marker stopped the core: %v", err)
	}
	// Pushed state at the version this build writes starts; a newer version
	// of it, or a core marker this build does not know, is newer than it.
	if err := CheckStartup([]extapi.Marker{{Name: "pstate.node_holds", Version: 1, WrittenBy: "v27.2.0"}}, false); err != nil {
		t.Fatalf("pushed state this build writes = %v", err)
	}
	err := CheckStartup([]extapi.Marker{
		{Name: "pstate.node_holds", Version: 1, WrittenBy: "v27.2.0"},
		{Name: "pstate.availability", Version: 2, WrittenBy: "v27.4.1"},
		{Name: "pstate.quota_limits", Version: 1, WrittenBy: "v27.3.0"},
	}, false)
	if extapi.CodeOf(err) != extapi.ErrorStateTooNew {
		t.Fatalf("unknown core marker = %v", err)
	}
	var xe *extapi.Error
	if !errors.As(err, &xe) || xe.Params["needs"] != "v27.4.1" || xe.Params["marker"] != "pstate.availability" || xe.Params["count"] != 2 {
		t.Fatalf("params = %v", xe.Params)
	}
}

func TestCheckReportsEveryFinding(t *testing.T) {
	stored := []extapi.Marker{
		{Name: "pstate.availability", Version: 2, WrittenBy: "v27.4.0"},
		{Name: extapi.PluginDataMarker("acme_a"), Version: 3, WrittenBy: "v27.4.0"},
		{Name: extapi.PluginDataMarker("acme_b"), Version: 1, WrittenBy: "v27.0.0"},
		{Name: extapi.PluginDataMarker("acme_gone"), Version: 7, WrittenBy: "v27.0.0"},
	}
	pkgs := []Package{
		{ID: "acme_a", Version: "1.0.0", Manifest: &extapi.Manifest{Storage: &extapi.StorageDecl{StateVersion: 2}}},
		{ID: "acme_b", Version: "1.0.0", Manifest: &extapi.Manifest{Storage: &extapi.StorageDecl{StateVersion: 1}, Requires: map[string]int{"table.availability": 1, "node.app": 1}, MinCoreHint: "v27.3"}},
		{ID: "acme_c", Version: "2.0.0", ManifestErr: &extapi.Error{Code: extapi.ErrorManifestTooNew, Params: map[string]any{"min_core_hint": "v29.1"}, Message: "too new"}},
	}
	r := Check(stored, map[string]int{"pstate.availability": 1}, map[string]int{"table.availability": 1}, pkgs, false)
	if r.OK() || len(r.Blocking) != 1 || r.Blocking[0].Subject != "pstate.availability" || r.Blocking[0].Code != extapi.ErrorStateTooNew {
		t.Fatalf("blocking = %+v", r.Blocking)
	}
	want := []struct{ subject, code string }{
		{"acme_a", extapi.ErrorStateTooNew}, {"acme_b", messages.ErrorPluginIncompatible}, {"acme_c", extapi.ErrorManifestTooNew},
	}
	if len(r.Packages) != len(want) {
		t.Fatalf("package findings = %+v", r.Packages)
	}
	for i, w := range want {
		if r.Packages[i].Subject != w.subject || r.Packages[i].Code != w.code {
			t.Fatalf("finding %d = %+v, want %v", i, r.Packages[i], w)
		}
	}
	if r.Packages[1].Params["capability"] != "node.app" || r.Packages[1].Params["id"] != "acme_b" {
		t.Fatalf("incompatible params = %v", r.Packages[1].Params)
	}
	if ok := Check(nil, nil, nil, nil, false); !ok.OK() {
		t.Fatal("an empty data directory is not compatible")
	}
}

func TestInstalledReadsCurrentManifests(t *testing.T) {
	d := layout.New(t.TempDir())
	write := func(id, version, manifest string) {
		dir := d.Version(id, version)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if manifest != "" {
			if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0o444); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := d.Activate(id, version); err != nil {
			t.Fatal(err)
		}
	}
	write("acme_a", "1.0.0", `{"created":"2026-11-18T00:00:00Z","files":[{"path":"locales/en.json","sha256":"44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a","size":2}],"id":"acme_a","protocol":{"max":1,"min":1},"publisher":"acme","schema":1,"storage":{"ha":"shipped","kind":"sqlite","state_version":2},"version":"1.0.0"}`)
	write("acme_b", "1.0.0", `{"min_core_hint":"v29.1","schema":3}`)
	write("acme_c", "1.0.0", "")
	pkgs, err := Installed(d)
	if err != nil || len(pkgs) != 3 {
		t.Fatalf("installed = %+v %v", pkgs, err)
	}
	if pkgs[0].Manifest == nil || pkgs[0].Manifest.Storage.StateVersion != 2 {
		t.Fatalf("acme_a = %+v", pkgs[0])
	}
	if extapi.CodeOf(pkgs[1].ManifestErr) != extapi.ErrorManifestTooNew {
		t.Fatalf("acme_b = %+v", pkgs[1])
	}
	if !os.IsNotExist(pkgs[2].ManifestErr) {
		t.Fatalf("acme_c = %+v", pkgs[2])
	}
}

// A database that keeps audit events starts only with a build that records
// them; one written in a newer encoding is too new for either build.
func TestTheAuditMarkerNeedsABuildThatRecordsAuditEvents(t *testing.T) {
	at := func(version int) []extapi.Marker {
		return []extapi.Marker{{Name: "audit", Version: version, WrittenBy: "v27.4.0"}}
	}
	for _, c := range []struct {
		version int
		enabled bool
		want    string
	}{
		{1, true, ""}, {1, false, "AUDIT_REQUIRED"},
		{2, true, "PLUGIN_STATE_TOO_NEW"}, {2, false, "PLUGIN_STATE_TOO_NEW"},
	} {
		got := ""
		if err := CheckStartup(at(c.version), c.enabled); err != nil {
			got = finding("", err).Code
		}
		if got != c.want {
			t.Errorf("CheckStartup of audit %d, audit events %v = %q, want %q", c.version, c.enabled, got, c.want)
		}
		var found []string
		for _, f := range Check(at(c.version), CoreMarkers(), nil, nil, c.enabled).Blocking {
			found = append(found, f.Subject+" "+f.Code)
		}
		want := []string{"audit " + c.want}
		if c.want == "" {
			want = nil
		}
		if !slices.Equal(found, want) {
			t.Errorf("Check of audit %d, audit events %v = %v, want %v", c.version, c.enabled, found, want)
		}
	}
	if err := CheckStartup(nil, true); err != nil {
		t.Errorf("a database without the marker, audit events on = %v", err)
	}
}
