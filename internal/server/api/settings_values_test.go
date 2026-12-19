package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// wireJSON decodes a response body for an exact comparison with a literal.
func wireJSON(t *testing.T, raw []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("response is not JSON: %v: %s", err, raw)
	}
	return v
}

// The value a load script once sent (GWKS-706) and every other body that is
// not one JSON value are refused before anything is stored, so no member's
// readiness or settings list can be broken through this route.
func TestPutSettingRefusesABodyThatIsNotOneJSONValue(t *testing.T) {
	st, router, admin, viewer := settingsFencingRouter(t)
	const key = "test.ee.cluster.roll"
	for name, body := range map[string]string{
		"bare text":     "a2-roll-1733270495000",
		"empty":         "",
		"whitespace":    " \n",
		"truncated":     `{"a":`,
		"two values":    `{"a":1} {"b":2}`,
		"single quotes": `'text'`,
	} {
		t.Run(name, func(t *testing.T) {
			rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/"+key, body, admin)
			want := wireJSON(t, []byte(`{"code":"SETTING_JSON_INVALID","error":"setting \"test.ee.cluster.roll\" is not valid JSON","params":{"setting":"test.ee.cluster.roll"}}`))
			if rec.Code != http.StatusBadRequest || !reflect.DeepEqual(wireJSON(t, rec.Body.Bytes()), want) {
				t.Fatalf("PUT %q = %d %s, want 400 SETTING_JSON_INVALID naming the setting", body, rec.Code, rec.Body)
			}
			if stored, err := st.LookupSetting(key); err != nil || stored != "" {
				t.Fatalf("refused body stored %q (%v)", stored, err)
			}
		})
	}
	// Authorization still comes first, and the route itself is unchanged.
	if rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/"+key, "not-json", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous PUT = %d %s, want 401", rec.Code, rec.Body)
	}
	if rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/"+key, "not-json", viewer); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer PUT = %d %s, want 403", rec.Code, rec.Body)
	}
	if rec := settingsFencingRequest(t, router, http.MethodPost, "/api/v1/settings/"+key, `true`, admin); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d %s, want 405", rec.Code, rec.Body)
	}
	if rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/"+key+"/extra", `true`, admin); rec.Code != http.StatusNotFound {
		t.Fatalf("PUT below a key = %d %s, want 404", rec.Code, rec.Body)
	}
	// A valid value is stored compacted: a reader comparing the stored text
	// sees the value, not the client's whitespace.
	if rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/"+key, " {\"run\": 1}\n", admin); rec.Code != http.StatusOK {
		t.Fatalf("valid PUT = %d %s", rec.Code, rec.Body)
	}
	if stored := st.GetSetting(key); stored != `{"run":1}` {
		t.Fatalf("stored %q, want the compacted value", stored)
	}
}

// A key the server reads holds the type its reader decodes; the write is
// checked by that same decoder, so a value the reader would discard is
// refused instead of stored.
func TestPutSettingChecksTheTypeOfKeysTheServerReads(t *testing.T) {
	st, router, admin, _ := settingsFencingRouter(t)
	for _, tc := range []struct {
		key, refused, cause, accepted, stored string
	}{
		{"orphan_cleanup", `"yes"`, "orphan_cleanup must be a JSON boolean", ` false `, `false`},
		{"mcp.enabled", `1`, "the value must be a JSON boolean", "true\n", `true`},
		{"storage_policy", `{"reserve_free_bytes":-1}`, "reserve_free_bytes must be non-negative", `{"reserve_free_bytes":1024}`, `{"reserve_free_bytes":1024}`},
		{"container_resources", `{"memory_per_card_bytes":-1}`, "cpu_per_card_millis and memory_per_card_bytes must be non-negative", `{"cpu_per_card_millis":4000, "memory_per_card_bytes":0}`, `{"cpu_per_card_millis":4000,"memory_per_card_bytes":0}`},
		{"benchmark_queue", `{"max_wait_s":59}`, "max_wait_s must be between 60 seconds and 7 days", `{"max_wait_s": 3600}`, `{"max_wait_s":3600}`},
		{"control_plane", `{"name":"no id"}`, "control_plane must have an id", `{"id":"cp-1","name":"site a"}`, `{"id":"cp-1","name":"site a"}`},
		{"usage_report_last_day", `20261201`, "usage_report_last_day must be a JSON string", `"2026-12-01"`, `"2026-12-01"`},
		{"official_catalogs", `[]`, "official_catalogs must be a JSON object describing the official catalogs last applied", `{"seeded_build":"b1"}`, `{"seeded_build":"b1"}`},
		{"auth_policy", `{"local_password":"bad","external_provision":"auto"}`, `local_password "bad" is not one of all, local_admin`, `{"local_password":"local_admin","external_provision":"existing"}`, `{"local_password":"local_admin","external_provision":"existing"}`},
		{"session_policy", `{"idle_timeout":"0s","max_lifetime":"24h"}`, `idle_timeout "0s" must be a positive duration`, `{"idle_timeout":"2h","max_lifetime":"72h"}`, `{"idle_timeout":"2h","max_lifetime":"72h"}`},
	} {
		t.Run(tc.key, func(t *testing.T) {
			rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/"+tc.key, tc.refused, admin)
			want := map[string]any{
				"code":   "SETTING_JSON_INVALID",
				"error":  "setting \"" + tc.key + "\" holds no valid value: " + tc.cause,
				"params": map[string]any{"setting": tc.key},
			}
			if rec.Code != http.StatusBadRequest || !reflect.DeepEqual(wireJSON(t, rec.Body.Bytes()), any(want)) {
				t.Fatalf("PUT %s = %d %s, want 400 %v", tc.refused, rec.Code, rec.Body, want)
			}
			if rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/"+tc.key, tc.accepted, admin); rec.Code != http.StatusOK {
				t.Fatalf("PUT %s = %d %s", tc.accepted, rec.Code, rec.Body)
			}
			if got := st.GetSetting(store.SettingKey(tc.key)); got != tc.stored {
				t.Fatalf("stored %q, want %q", got, tc.stored)
			}
		})
	}
	// null is none of these types: encoding/json would read it as the zero
	// value, so it is refused rather than stored as one.
	for key, cause := range map[string]string{
		"orphan_cleanup":        "orphan_cleanup must be a JSON boolean",
		"mcp.enabled":           "the value must be a JSON boolean",
		"storage_policy":        "storage_policy must be a JSON object whose reserve_free_bytes is a whole number of bytes",
		"container_resources":   "container_resources must be a JSON object whose cpu_per_card_millis and memory_per_card_bytes are whole numbers",
		"official_catalogs":     "official_catalogs must be a JSON object describing the official catalogs last applied",
		"benchmark_queue":       "benchmark_queue must be a JSON object whose max_wait_s is a whole number of seconds",
		"usage_report_last_day": "usage_report_last_day must be a JSON string",
		"control_plane":         "control_plane must have an id",
		"auth_policy":           "null is not an auth policy",
		"session_policy":        "null is not a session policy",
	} {
		before := st.GetSetting(store.SettingKey(key))
		rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/"+key, "null", admin)
		want := map[string]any{
			"code":   "SETTING_JSON_INVALID",
			"error":  "setting \"" + key + "\" holds no valid value: " + cause,
			"params": map[string]any{"setting": key},
		}
		if rec.Code != http.StatusBadRequest || !reflect.DeepEqual(wireJSON(t, rec.Body.Bytes()), any(want)) {
			t.Errorf("PUT %s null = %d %s, want 400 %v", key, rec.Code, rec.Body, want)
		}
		if got := st.GetSetting(store.SettingKey(key)); got != before {
			t.Errorf("refused null replaced %s: %q, was %q", key, got, before)
		}
	}
	// The readers agree with what was accepted.
	if enabled, err := (&apiHandlers{d: Deps{Store: st}}).mcpEnabledContext(t.Context()); err != nil || !enabled {
		t.Fatalf("mcp.enabled stored as true with a trailing newline = (%v, %v), want (true, nil)", enabled, err)
	}
	if got := st.StoragePolicy().ReserveFreeBytes; got != 1024 {
		t.Fatalf("storage policy reserve = %d, want 1024", got)
	}
	if got := controlPlaneIdentityOf(t, st); got != (store.ControlPlaneIdentity{ID: "cp-1", Name: "site a"}) {
		t.Fatalf("control plane identity = %+v", got)
	}
	if day, err := st.UsageReportLastDay(); err != nil || day != "2026-12-01" {
		t.Fatalf("usage report day = %q %v", day, err)
	}
	if state, err := st.OfficialCatalogState(); err != nil || state.SeededBuild != "b1" {
		t.Fatalf("official catalog state = %+v %v", state, err)
	}
}

// The bodies the console sends (ui/src/pages/SettingsPage.tsx and
// settings/DeploymentPolicyCard.tsx, through JSON.stringify) still save.
func TestPutSettingAcceptsTheConsoleBodies(t *testing.T) {
	st, router, admin, _ := settingsFencingRouter(t)
	for _, tc := range []struct{ key, body string }{
		{"terminal", `{"enabled":true,"idle_timeout_min":15,"grace_sec":6,"max_per_node":4,"max_global":32}`},
		{"terminal", `{"enabled":false,"idle_timeout_min":1440,"grace_sec":120,"max_per_node":64,"max_global":512}`},
		{"deployment", `{"start_timeout_sec":1800}`},
		{"deployment", `{"start_timeout_sec":1800,"foreign_headroom_pct":0,"foreign_headroom_min_bytes":0}`},
		{"orphan_cleanup", `true`},
		{"orphan_cleanup", `false`},
	} {
		rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/"+tc.key, tc.body, admin)
		if rec.Code != http.StatusOK || rec.Body.String() != "{\"status\":\"saved\"}\n" {
			t.Fatalf("console PUT %s %s = %d %s", tc.key, tc.body, rec.Code, rec.Body)
		}
	}
	if got := st.GetSetting(store.SettingOrphanCleanup); got != "false" {
		t.Fatalf("orphan_cleanup stored %q", got)
	}
	if got := st.TerminalSettings(); got.Enabled || got.MaxGlobal != 512 {
		t.Fatalf("terminal policy = %+v", got)
	}
}

// The terminal body is decoded by its own strict rules, whose answers name
// the field or the limit that is wrong; what is stored is a value its reader
// takes as it is, not one it would replace with the defaults.
func TestPutTerminalSettingKeepsItsOwnRefusals(t *testing.T) {
	st, router, admin, _ := settingsFencingRouter(t)
	stored := `{"enabled":false,"idle_timeout_min":10,"grace_sec":5,"max_per_node":2,"max_global":4}`
	if rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/terminal", stored, admin); rec.Code != http.StatusOK {
		t.Fatalf("PUT terminal = %d %s", rec.Code, rec.Body)
	}
	for name, tc := range map[string]struct{ body, code, text string }{
		"not json":       {`{"enabled":`, "SETTING_JSON_INVALID", `setting "terminal" is not valid JSON`},
		"global below":   {`{"max_per_node":8,"max_global":4}`, "BAD_REQUEST", "terminal.max_global (4) must be at least terminal.max_per_node (8)"},
		"out of range":   {`{"grace_sec":0}`, "BAD_REQUEST", "terminal.grace_sec must be between 1 and 120"},
		"unknown field":  {`{"enabled":true,"0":"a"}`, "REQUEST_FIELD_UNKNOWN", "request body field 0 is not part of this request"},
		"not an object":  {`"abc"`, "REQUEST_FIELD_TYPE", "request body field body must be a JSON object"},
		"wrong typed on": {`{"enabled":"yes"}`, "REQUEST_FIELD_TYPE", "request body field enabled must be a JSON boolean"},
	} {
		t.Run(name, func(t *testing.T) {
			rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/terminal", tc.body, admin)
			body, _ := wireJSON(t, rec.Body.Bytes()).(map[string]any)
			if rec.Code != http.StatusBadRequest || body["code"] != tc.code || body["error"] != tc.text {
				t.Fatalf("PUT terminal %s = %d %s, want 400 %s %q", tc.body, rec.Code, rec.Body, tc.code, tc.text)
			}
			if got := st.GetSetting(store.SettingTerminalPolicy); got != stored {
				t.Fatalf("refused body replaced terminal: %q", got)
			}
		})
	}
}

// One stored value that cannot be read (from an older build, a restore or a
// direct database edit) is marked in the list; the other settings are listed
// as usual and the member stays ready.
func TestGetSettingsMarksAnUnreadableValueAndListsTheRest(t *testing.T) {
	st, router, admin, _ := settingsFencingRouter(t)
	for key, value := range map[string]string{
		"test.ee.cluster.roll":    "a2-roll-1733270495000",
		"orphan_cleanup":          `"yes"`,
		"terminal":                `"abc"`,
		"image_community_catalog": `["not","a","catalog"]`,
		"security":                `"open"`,
		"operator.note":           `{"text":"kept"}`,
		"mcp.enabled":             `true`,
	} {
		if err := st.SetSetting(store.SettingKey(key), value); err != nil {
			t.Fatal(err)
		}
	}
	rec := settingsFencingRequest(t, router, http.MethodGet, "/api/v1/settings", "", admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /settings = %d %s, want 200", rec.Code, rec.Body)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"test.ee.cluster.roll":    `{"error":{"code":"SETTING_JSON_INVALID","params":{"setting":"test.ee.cluster.roll"},"message":"setting \"test.ee.cluster.roll\" is not valid JSON"}}`,
		"orphan_cleanup":          `{"error":{"code":"SETTING_JSON_INVALID","params":{"setting":"orphan_cleanup"},"message":"setting \"orphan_cleanup\" holds no valid value: orphan_cleanup must be a JSON boolean"}}`,
		"terminal":                `{"error":{"code":"SETTING_JSON_INVALID","params":{"setting":"terminal"},"message":"setting \"terminal\" holds no valid value: terminal must be a JSON object of the web terminal switch and limits"}}`,
		"image_community_catalog": `{"error":{"code":"SETTING_JSON_INVALID","params":{"setting":"image_community_catalog"},"message":"setting \"image_community_catalog\" holds no valid value: image_community_catalog must be a JSON object with a schema_version and a list of repos"}}`,
		"security":                `{"error":{"code":"SETTING_JSON_INVALID","params":{"setting":"security"},"message":"setting \"security\" holds no valid value: security must be a JSON object of the security switches"}}`,
		"operator.note":           `{"text":"kept"}`,
		"mcp.enabled":             `true`,
	} {
		if got := string(body[key]); got != want {
			t.Errorf("%s = %s, want %s", key, got, want)
		}
	}
	if _, ok := body["deployment"]; !ok {
		t.Error("the deployment policy is missing beside an unreadable setting")
	}
	ready := settingsFencingRequest(t, router, http.MethodGet, "/api/v1/readyz", "", "")
	if ready.Code != http.StatusOK || ready.Body.String() != "{\"status\":\"ready\"}\n" {
		t.Fatalf("readyz beside an unreadable setting = %d %s, want 200 ready", ready.Code, ready.Body)
	}
	// Writing a valid value through the same route repairs it; security,
	// which this route does not write, is repaired through its own.
	for _, repair := range []struct{ method, path, body string }{
		{http.MethodPut, "/api/v1/settings/test.ee.cluster.roll", `"a2-roll-1733270495000"`},
		{http.MethodPut, "/api/v1/settings/orphan_cleanup", `true`},
		{http.MethodPut, "/api/v1/settings/terminal", `{"enabled":false}`},
		{http.MethodPut, "/api/v1/settings/image_community_catalog", `{"repos":[]}`},
		{http.MethodPatch, "/api/v1/security/settings", `{"inference_open_access":false}`},
	} {
		if rec := settingsFencingRequest(t, router, repair.method, repair.path, repair.body, admin); rec.Code != http.StatusOK {
			t.Fatalf("repair %s %s = %d %s", repair.method, repair.path, rec.Code, rec.Body)
		}
	}
	rec = settingsFencingRequest(t, router, http.MethodGet, "/api/v1/settings", "", admin)
	body = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"test.ee.cluster.roll":    `"a2-roll-1733270495000"`,
		"orphan_cleanup":          `true`,
		"terminal":                `{"enabled":false,"idle_timeout_min":15,"grace_sec":6,"max_per_node":4,"max_global":32}`,
		"image_community_catalog": `{"schema_version":3,"repos":[]}`,
		"security":                `{"playground_preview_network":false,"inference_open_access":false,"container_host_access":false}`,
		"operator.note":           `{"text":"kept"}`,
	} {
		if got := string(body[key]); got != want {
			t.Errorf("repaired %s = %s, want %s", key, got, want)
		}
	}
}

// A terminal value its reader replaces with the defaults (a limit out of
// range) is marked too, not listed as if it were in force.
func TestGetSettingsMarksATerminalValueOutOfItsBounds(t *testing.T) {
	st, router, admin, _ := settingsFencingRouter(t)
	if err := st.SetSetting(store.SettingTerminalPolicy, `{"enabled":true,"max_per_node":8,"max_global":4}`); err != nil {
		t.Fatal(err)
	}
	rec := settingsFencingRequest(t, router, http.MethodGet, "/api/v1/settings", "", admin)
	var body map[string]json.RawMessage
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
		t.Fatalf("GET /settings = %d %s", rec.Code, rec.Body)
	}
	want := `{"error":{"code":"SETTING_JSON_INVALID","params":{"setting":"terminal"},"message":"setting \"terminal\" holds no valid value: terminal.max_global (4) must be at least terminal.max_per_node (8)"}}`
	if got := string(body["terminal"]); got != want {
		t.Fatalf("terminal = %s, want %s", got, want)
	}
	if got := st.TerminalSettings(); got != store.DefaultTerminalSettings() {
		t.Fatalf("the reader of the marked value = %+v, want the defaults", got)
	}
}

// A reader of one unreadable setting fails with the setting's code, not a
// bare server error.
func TestCommunityReposNameAnUnreadableCatalogSetting(t *testing.T) {
	st, router, admin, _ := settingsFencingRouter(t)
	if err := st.SetSetting(store.SettingImageCommunityCatalog, `["not","a","catalog"]`); err != nil {
		t.Fatal(err)
	}
	rec := settingsFencingRequest(t, router, http.MethodGet, "/api/v1/images/community/repos", "", admin)
	body, _ := wireJSON(t, rec.Body.Bytes()).(map[string]any)
	if rec.Code != http.StatusInternalServerError || body["code"] != "SETTING_JSON_INVALID" || !reflect.DeepEqual(body["params"], map[string]any{"setting": "image_community_catalog"}) {
		t.Fatalf("community repos = %d %s, want 500 SETTING_JSON_INVALID naming image_community_catalog", rec.Code, rec.Body)
	}
}
