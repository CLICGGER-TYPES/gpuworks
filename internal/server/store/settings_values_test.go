package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func openSettingsValuesStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "settings.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestCheckSettingValueRefusesWhatTheReaderWouldDiscard(t *testing.T) {
	for _, tc := range []struct {
		key    SettingKey
		raw    string
		accept bool
	}{
		{"operator.note", `{"any":["json"]}`, true},
		{"operator.note", `"text"`, true},
		{"operator.note", ``, false},
		{"operator.note", `a2-roll-1`, false},
		{"operator.note", `{"a":1} {"b":2}`, false},
		{SettingOrphanCleanup, ` true `, true},
		{SettingOrphanCleanup, `"true"`, false},
		// null is not a boolean, an object or a string, although
		// encoding/json would decode it into each as the zero value.
		{SettingOrphanCleanup, `null`, false},
		{SettingOrphanCleanup, ` null `, false},
		{SettingMCPEnabled, `false`, true},
		{SettingMCPEnabled, `"on"`, false},
		{SettingMCPEnabled, `null`, false},
		{SettingStoragePolicy, `{"reserve_free_bytes":0}`, true},
		{SettingStoragePolicy, `{"reserve_free_bytes":-5}`, false},
		{SettingStoragePolicy, `[]`, false},
		{SettingStoragePolicy, `null`, false},
		{SettingControlPlane, `{"id":"x"}`, true},
		{SettingControlPlane, `{"id":""}`, false},
		{SettingControlPlane, `null`, false},
		{SettingUsageReportLastDay, `""`, true},
		{SettingUsageReportLastDay, `{}`, false},
		{SettingUsageReportLastDay, `null`, false},
		{SettingOfficialCatalogs, `{}`, true},
		{SettingOfficialCatalogs, `"seeded"`, false},
		{SettingOfficialCatalogs, `null`, false},
		// terminal is read over its defaults, within the bounds PUT enforces.
		{SettingTerminalPolicy, `{"enabled":false}`, true},
		{SettingTerminalPolicy, `{"enabled":true,"idle_timeout_min":1440,"grace_sec":120,"max_per_node":64,"max_global":512}`, true},
		{SettingTerminalPolicy, `"abc"`, false},
		{SettingTerminalPolicy, `[1,2]`, false},
		{SettingTerminalPolicy, `{"grace_sec":0}`, false},
		{SettingTerminalPolicy, `{"max_per_node":8,"max_global":4}`, false},
		{SettingTerminalPolicy, `{"enabled":"yes"}`, false},
		{SettingSecurityPolicy, `{"inference_open_access":true}`, true},
		{SettingSecurityPolicy, `"open"`, false},
		{SettingSecurityPolicy, `{"inference_open_access":"true"}`, false},
		{SettingAuthPolicy, `{"local_password":"all","external_provision":"auto"}`, true},
		{SettingAuthPolicy, `{"local_password":"local_admin","external_provision":"existing"}`, true},
		{SettingAuthPolicy, `{"local_password":"all"}`, false},
		{SettingAuthPolicy, `{"local_password":"none","external_provision":"auto"}`, false},
		{SettingAuthPolicy, `null`, false},
		{SettingSessionPolicy, `{"idle_timeout":"2h","max_lifetime":"72h"}`, true},
		{SettingSessionPolicy, `{"idle_timeout":"0s","max_lifetime":"72h"}`, false},
		{SettingSessionPolicy, `{"idle_timeout":"2h"}`, false},
		{SettingSessionPolicy, `null`, false},
	} {
		err := CheckSettingValue(tc.key, tc.raw)
		if (err == nil) != tc.accept {
			t.Errorf("CheckSettingValue(%s, %q) = %v, accept=%v", tc.key, tc.raw, err, tc.accept)
			continue
		}
		if err == nil {
			continue
		}
		if !IsInvalidSetting(err) {
			t.Errorf("CheckSettingValue(%s, %q) = %v, not SETTING_JSON_INVALID", tc.key, tc.raw, err)
		}
		if product := asProductError(err); product == nil || product.Params()["setting"] != string(tc.key) {
			t.Errorf("CheckSettingValue(%s, %q) does not name the setting: %v", tc.key, tc.raw, err)
		}
	}
}

func asProductError(err error) *messages.ProductError {
	var product *messages.ProductError
	if !errors.As(err, &product) {
		return nil
	}
	return product
}

// Readiness proves the settings table answers; one value that does not
// parse is reported on that setting and does not take the member out of
// the entry (GWKS-706). A broken table still fails it (readiness_test.go).
func TestBusinessReadsIgnoreOneUnreadableSettingValue(t *testing.T) {
	st := openSettingsValuesStore(t)
	if err := st.SetSetting("test.ee.cluster.roll", "a2-roll-1733270495000"); err != nil {
		t.Fatal(err)
	}
	if err := st.CheckBusinessReads(context.Background()); err != nil {
		t.Fatalf("readiness with one unreadable setting: %v", err)
	}
}

// An unreadable official_catalogs record is reported to its API readers
// with the setting's code, and the next import replaces it as an absent one
// would be written instead of refusing every later import.
func TestOfficialCatalogStateUnreadableIsNamedAndReplaced(t *testing.T) {
	st := openSettingsValuesStore(t)
	if err := st.SetSetting(SettingOfficialCatalogs, `not-json`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.OfficialCatalogState(); !IsInvalidSetting(err) {
		t.Fatalf("OfficialCatalogState = %v, want SETTING_JSON_INVALID", err)
	}
	if err := st.RecordEmbeddedCatalogsApplied("build-2"); err != nil {
		t.Fatalf("recording over an unreadable state: %v", err)
	}
	state, err := st.OfficialCatalogState()
	if err != nil || state != (OfficialCatalogState{SeededBuild: "build-2"}) {
		t.Fatalf("state after the import = %+v %v", state, err)
	}
	// A readable state is updated in place, keeping what the change leaves.
	if err := st.SetSetting(SettingOfficialCatalogs, `{"seeded_build":"b0","image_catalog_version":"v1","image_catalog_uploaded":true}`); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordImageCatalogImport("v2", false); err != nil {
		t.Fatal(err)
	}
	if state, err := st.OfficialCatalogState(); err != nil || state != (OfficialCatalogState{SeededBuild: "b0", ImageCatalogVersion: "v2"}) {
		t.Fatalf("state after a readable update = %+v %v", state, err)
	}
}

// The readers fall back to what they did before for every value
// CheckSettingValue refuses: the defaults or the zero value, never a value
// read out of a refused document.
func TestSettingReadersFallBackOnARefusedValue(t *testing.T) {
	st := openSettingsValuesStore(t)
	for key, raw := range map[SettingKey]string{
		SettingTerminalPolicy: `{"max_per_node":8,"max_global":4}`,
		SettingSecurityPolicy: `{"inference_open_access":"true"}`,
		SettingStoragePolicy:  `null`,
	} {
		if CheckSettingValue(key, raw) == nil {
			t.Fatalf("%s %s is accepted; the case below proves nothing", key, raw)
		}
		if err := st.SetSetting(key, raw); err != nil {
			t.Fatal(err)
		}
	}
	if got := st.TerminalSettings(); got != DefaultTerminalSettings() {
		t.Fatalf("terminal over a refused value = %+v, want the defaults", got)
	}
	if got, err := st.ReadSecurityPolicy(); err != nil || got != (SecurityPolicy{}) {
		t.Fatalf("security over a refused value = %+v %v, want the closed policy", got, err)
	}
	if open, err := st.InferenceOpenAccess(); err != nil || open {
		t.Fatalf("open access over a refused value = %v %v, want closed", open, err)
	}
	if got := st.StoragePolicy(); got != (StoragePolicy{}) {
		t.Fatalf("storage policy over null = %+v", got)
	}
}
