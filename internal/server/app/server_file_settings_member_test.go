package app

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// serverFileRows are the replicated server.yaml rows as stored, by key; an
// absent row is missing.
func serverFileRows(t *testing.T, st *store.Store) (map[store.SettingKey]string, error) {
	t.Helper()
	out := map[store.SettingKey]string{}
	for _, key := range store.ServerFileSettingKeys() {
		raw, found, err := st.LookupSettingRow(string(key))
		if err != nil {
			return nil, err
		}
		if found {
			out[key] = raw
		}
	}
	return out, nil
}

// The business settings of server.yaml this member was started with.
const memberYAML = "update_channel: release\nauto_check_updates: true\nusage_report: true\n" +
	"outbound_restrict_private_hosts: true\noutbound_allow_private_hosts: [registry.internal]\n" +
	"session_idle_timeout: 2h\nsession_max_lifetime: 72h\n" +
	"auth:\n  local_password: all\n  external:\n    provision: auto\n"

// On a member of a control plane cluster the update channel, the automatic
// checks, the usage report and the outbound policy are the cluster's, in the
// replicated database (ADR 0120 decision 6): the leader seeds the rows from
// its server.yaml, the console's saves go to the rows and never to
// server.yaml, what another member saved is what this member enforces after
// its next read, and the console cannot upgrade the member.
func TestAClusterMemberKeepsTheServerYAMLSettingsInTheReplicatedDatabase(t *testing.T) {
	a, base, path := settingsApp(t, &recordingRuntime{member: true}, memberYAML)
	token := login(t, base)
	st := a.store
	// The leader's term (the recording runtime runs every term at once)
	// seeds the rows from this member's server.yaml.
	var stored map[store.SettingKey]string
	deadline := time.Now().Add(20 * time.Second)
	for {
		var err error
		if stored, err = serverFileRows(t, st); err == nil && len(stored) == len(store.ServerFileSettingKeys()) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("rows not seeded: %v, %v", stored, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if want := map[store.SettingKey]string{
		store.SettingUpdateChannel: `"release"`, store.SettingAutoCheckUpdates: `true`, store.SettingUsageReport: `true`,
		store.SettingOutboundPolicy: `{"restrict_private_hosts":true,"allow_private_hosts":["registry.internal"]}`,
		store.SettingAuthPolicy:     `{"local_password":"all","external_provision":"auto"}`,
		store.SettingSessionPolicy:  `{"idle_timeout":"2h0m0s","max_lifetime":"72h0m0s"}`,
	}; !maps.Equal(stored, want) {
		t.Fatalf("seeded = %v\nwant %v", stored, want)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// Saves through the console go to the rows.
	code, body := status(t, http.MethodPut, base+"/api/v1/updates/auto-check", token, []byte(`{"enabled":false}`))
	if code != http.StatusOK {
		t.Fatalf("PUT auto-check = %d %s", code, body)
	}
	code, body = status(t, http.MethodGet, base+"/api/v1/server/outbound-policy", token, nil)
	var policy struct {
		Restrict bool     `json:"restrict_private_hosts"`
		Hosts    []string `json:"allow_private_hosts"`
		Editable bool     `json:"editable"`
		Revision string   `json:"revision"`
	}
	if err := json.Unmarshal(body, &policy); code != http.StatusOK || err != nil || !policy.Restrict || !policy.Editable ||
		policy.Revision != serverconfig.OutboundPolicyRevision(true, []string{"registry.internal"}) {
		t.Fatalf("GET outbound policy = %d %s", code, body)
	}
	code, body = status(t, http.MethodPut, base+"/api/v1/server/outbound-policy", token,
		[]byte(`{"restrict_private_hosts":true,"allow_private_hosts":["10.20.0.0/16"],"revision":"`+policy.Revision+`"}`))
	if code != http.StatusOK {
		t.Fatalf("PUT outbound policy = %d %s", code, body)
	}
	// The same revision again is a conflict, as on a single server.
	code, body = status(t, http.MethodPut, base+"/api/v1/server/outbound-policy", token,
		[]byte(`{"restrict_private_hosts":false,"allow_private_hosts":[],"revision":"`+policy.Revision+`"}`))
	if code != http.StatusConflict || !containsCode(body, "SERVER_OUTBOUND_POLICY_CONFLICT") {
		t.Fatalf("stale PUT outbound policy = %d %s", code, body)
	}
	// Saves through the settings API update auth_policy and session_policy in
	// the replicated DB and take effect immediately without editing server.yaml.
	code, body = status(t, http.MethodPut, base+"/api/v1/settings/auth_policy", token,
		[]byte(`{"local_password":"local_admin","external_provision":"existing"}`))
	if code != http.StatusOK {
		t.Fatalf("PUT auth_policy = %d %s", code, body)
	}
	code, body = status(t, http.MethodPut, base+"/api/v1/settings/session_policy", token,
		[]byte(`{"idle_timeout":"30m","max_lifetime":"24h"}`))
	if code != http.StatusOK {
		t.Fatalf("PUT session_policy = %d %s", code, body)
	}
	if stored, err = serverFileRows(t, st); err != nil || stored[store.SettingAutoCheckUpdates] != `false` ||
		stored[store.SettingOutboundPolicy] != `{"restrict_private_hosts":true,"allow_private_hosts":["10.20.0.0/16"]}` ||
		stored[store.SettingAuthPolicy] != `{"local_password":"local_admin","external_provision":"existing"}` ||
		stored[store.SettingSessionPolicy] != `{"idle_timeout":"30m0s","max_lifetime":"24h0m0s"}` {
		t.Fatalf("after the saves = %v, %v", stored, err)
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
		t.Fatalf("server.yaml changed:\n%s", after)
	}
	if hosts := a.settings.OutboundAllowPrivateHosts(); !slices.Equal(hosts, []string{"10.20.0.0/16"}) {
		t.Fatalf("enforced private hosts = %v", hosts)
	}
	if lp := a.settings.AuthLocalPassword(); lp != serverconfig.LocalPasswordLocalAdmin {
		t.Fatalf("enforced auth.local_password = %q", lp)
	}
	if ep := a.settings.AuthExternalProvision(); ep != serverconfig.ProvisionExisting {
		t.Fatalf("enforced auth.external.provision = %q", ep)
	}
	if idle, maxLife := a.settings.SessionDurations(); idle != 30*time.Minute || maxLife != 24*time.Hour {
		t.Fatalf("enforced session durations = %v / %v", idle, maxLife)
	}
	// Sign-in options reflect the replicated auth.local_password immediately.
	code, body = status(t, http.MethodGet, base+"/api/v1/auth/sign-in-options", "", nil)
	var signInOpts struct {
		LocalPassword string `json:"local_password"`
	}
	if err := json.Unmarshal(body, &signInOpts); code != http.StatusOK || err != nil || signInOpts.LocalPassword != serverconfig.LocalPasswordLocalAdmin {
		t.Fatalf("GET sign-in-options = %d %s", code, body)
	}

	// Another member saves; this one enforces it after its next read.
	if err := st.SetBusinessSetting(t.Context(), store.SystemAudit(store.AuditSourceSeed, "tests.prepare"), store.SettingOutboundPolicy, `{"restrict_private_hosts":false,"allow_private_hosts":[]}`); err != nil {
		t.Fatal(err)
	}
	if err := st.SetBusinessSetting(t.Context(), store.SystemAudit(store.AuditSourceSeed, "tests.prepare"), store.SettingUpdateChannel, `"nightly"`); err != nil {
		t.Fatal(err)
	}
	if err := st.SetBusinessSetting(t.Context(), store.SystemAudit(store.AuditSourceSeed, "tests.prepare"), store.SettingAuthPolicy, `{"local_password":"all","external_provision":"auto"}`); err != nil {
		t.Fatal(err)
	}
	if err := st.SetBusinessSetting(t.Context(), store.SystemAudit(store.AuditSourceSeed, "tests.prepare"), store.SettingSessionPolicy, `{"idle_timeout":"4h","max_lifetime":"96h"}`); err != nil {
		t.Fatal(err)
	}
	if err := a.replicated.Refresh(); err != nil {
		t.Fatal(err)
	}
	if hosts := a.settings.OutboundAllowPrivateHosts(); !slices.Equal(hosts, serverconfig.EffectiveOutboundPrivateHosts(false, []string{})) {
		t.Fatalf("private hosts after another member's save = %v", hosts)
	}
	if lp, ep := a.settings.AuthLocalPassword(), a.settings.AuthExternalProvision(); lp != serverconfig.LocalPasswordAll || ep != serverconfig.ProvisionAuto {
		t.Fatalf("auth after another member's save = %q / %q", lp, ep)
	}
	if idle, maxLife := a.settings.SessionDurations(); idle != 4*time.Hour || maxLife != 96*time.Hour {
		t.Fatalf("session durations after another member's save = %v / %v", idle, maxLife)
	}
	code, body = status(t, http.MethodGet, base+"/api/v1/auth/sign-in-options", "", nil)
	if err := json.Unmarshal(body, &signInOpts); code != http.StatusOK || err != nil || signInOpts.LocalPassword != serverconfig.LocalPasswordAll {
		t.Fatalf("GET sign-in-options after refresh = %d %s", code, body)
	}
	// The automatic check only reports on a member: it cannot upgrade it.
	if auto, editable := a.settings.AutoCheckUpdates(); auto || !editable {
		t.Fatalf("auto check = %v editable %v", auto, editable)
	}
	if blocker := a.settings.SelfUpgradeBlocker(); blocker != "cluster_member" {
		t.Fatalf("self upgrade blocker = %q", blocker)
	}
	if channel, editable := a.settings.UpdateChannel(); channel != "nightly" || !editable {
		t.Fatalf("update channel = %q editable %v", channel, editable)
	}
}

// A single server keeps the four in server.yaml and writes no row.
func TestASingleServerKeepsTheServerYAMLSettingsInServerYAML(t *testing.T) {
	a, base, path := settingsApp(t, nil, memberYAML)
	token := login(t, base)
	if a.settings.cluster != nil {
		t.Fatal("a single server has cluster settings")
	}
	code, body := status(t, http.MethodPut, base+"/api/v1/updates/auto-check", token, []byte(`{"enabled":false}`))
	if code != http.StatusOK {
		t.Fatalf("PUT auto-check = %d %s", code, body)
	}
	code, body = status(t, http.MethodPut, base+"/api/v1/settings/auth_policy", token,
		[]byte(`{"local_password":"local_admin","external_provision":"existing"}`))
	if code != http.StatusOK {
		t.Fatalf("PUT auth_policy = %d %s", code, body)
	}
	code, body = status(t, http.MethodPut, base+"/api/v1/settings/session_policy", token,
		[]byte(`{"idle_timeout":"45m","max_lifetime":"48h"}`))
	if code != http.StatusOK {
		t.Fatalf("PUT session_policy = %d %s", code, body)
	}
	saved, err := serverconfig.Load(path)
	if err != nil || saved.AutoCheckUpdates == nil || *saved.AutoCheckUpdates ||
		saved.Auth.LocalPassword != serverconfig.LocalPasswordLocalAdmin || saved.Auth.External.Provision != serverconfig.ProvisionExisting ||
		saved.SessionIdleTimeout != "45m0s" || saved.SessionMaxLifetime != "48h0m0s" {
		t.Fatalf("server.yaml = %+v, %v", saved, err)
	}
	if stored, err := serverFileRows(t, a.store); err != nil || len(stored) != 0 {
		t.Fatalf("a single server wrote rows: %v, %v", stored, err)
	}
	// GET /api/v1/settings reflects the live single-server values even without
	// DB rows, and overrides stale DB rows (e.g. restored from a cluster backup).
	readLive := func() map[string]json.RawMessage {
		t.Helper()
		c, b := status(t, http.MethodGet, base+"/api/v1/settings", token, nil)
		var out map[string]json.RawMessage
		if err := json.Unmarshal(b, &out); c != http.StatusOK || err != nil {
			t.Fatalf("GET /api/v1/settings = %d %s", c, b)
		}
		return out
	}
	listed := readLive()
	if string(listed["auth_policy"]) != `{"local_password":"local_admin","external_provision":"existing"}` ||
		string(listed["session_policy"]) != `{"idle_timeout":"45m0s","max_lifetime":"48h0m0s"}` {
		t.Fatalf("single-server GET settings = auth:%s session:%s", listed["auth_policy"], listed["session_policy"])
	}
	if err := a.store.SetBusinessSetting(t.Context(), store.SystemAudit(store.AuditSourceSeed, "tests.prepare"), store.SettingAuthPolicy, `{"local_password":"all","external_provision":"auto"}`); err != nil {
		t.Fatal(err)
	}
	if err := a.store.SetBusinessSetting(t.Context(), store.SystemAudit(store.AuditSourceSeed, "tests.prepare"), store.SettingSessionPolicy, `{"idle_timeout":"24h0m0s","max_lifetime":"168h0m0s"}`); err != nil {
		t.Fatal(err)
	}
	listed = readLive()
	if string(listed["auth_policy"]) != `{"local_password":"local_admin","external_provision":"existing"}` ||
		string(listed["session_policy"]) != `{"idle_timeout":"45m0s","max_lifetime":"48h0m0s"}` {
		t.Fatalf("stale DB rows leaked into single-server GET settings = auth:%s session:%s", listed["auth_policy"], listed["session_policy"])
	}
	if a.replicated.Seeds() {
		t.Fatal("a single server seeds replicated settings")
	}
	if blocker := a.settings.SelfUpgradeBlocker(); blocker == "cluster_member" {
		t.Fatal("a single server is blocked as a cluster member")
	}
}

// A single server started without server.yaml refuses writes to auth_policy
// and session_policy with SERVER_SETTING_READ_ONLY and leaves live values
// unchanged (changes cannot persist across restarts).
func TestSingleServerWithoutConfigPathRefusesAuthAndSessionPolicyWrites(t *testing.T) {
	s := newServerSettings(Config{}, nil, nil)
	var settingsErr *api.ServerSettingsError
	if err := s.SetAuthPolicy(t.Context(), store.SystemAudit(store.AuditSourceSeed, "tests.prepare"), serverconfig.LocalPasswordLocalAdmin, serverconfig.ProvisionExisting); !errors.As(err, &settingsErr) ||
		settingsErr.Code != api.ErrorServerSettingReadOnly || settingsErr.Params["setting"] != store.SettingAuthPolicy.String() {
		t.Fatalf("SetAuthPolicy without ConfigPath = %v, want %s", err, api.ErrorServerSettingReadOnly)
	}
	if s.AuthLocalPassword() != serverconfig.LocalPasswordAll || s.AuthExternalProvision() != serverconfig.ProvisionAuto {
		t.Fatalf("rejected SetAuthPolicy mutated state: %q / %q", s.AuthLocalPassword(), s.AuthExternalProvision())
	}
	settingsErr = nil
	if err := s.SetSessionPolicy(t.Context(), store.SystemAudit(store.AuditSourceSeed, "tests.prepare"), 15*time.Minute, 2*time.Hour); !errors.As(err, &settingsErr) ||
		settingsErr.Code != api.ErrorServerSettingReadOnly || settingsErr.Params["setting"] != store.SettingSessionPolicy.String() {
		t.Fatalf("SetSessionPolicy without ConfigPath = %v, want %s", err, api.ErrorServerSettingReadOnly)
	}
	if idle, maxLife := s.SessionDurations(); idle != 24*time.Hour || maxLife != 7*24*time.Hour {
		t.Fatalf("rejected SetSessionPolicy mutated state: %v / %v", idle, maxLife)
	}
}

// Every member follows the replicated settings; on a cluster the leader also
// seeds the server.yaml ones, and a single server seeds none.
func TestAClusterMemberFollowsAndItsLeaderSeedsTheServerSettings(t *testing.T) {
	a := newMemberApp(t, &recordingRuntime{member: true})
	t.Cleanup(func() { _ = a.Close() })
	plan, err := a.businessWorkerPlan()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(workerNames(plan.EveryMember()), "replicated_settings_follow") || !slices.Contains(workerNames(plan.LeaderOnly()), "replicated_settings_seed") {
		t.Fatalf("every member %v, leader %v", workerNames(plan.EveryMember()), workerNames(plan.LeaderOnly()))
	}
}

// Every server.yaml key registered Replicated is a setting a cluster member
// keeps through package replicated: its row is in the member's followed
// group, so it is in effect on every member (ADR 0120 decision 6).
func TestEveryReplicatedServerYAMLKeyIsFollowedOnAClusterMember(t *testing.T) {
	a := newMemberApp(t, &recordingRuntime{member: true})
	t.Cleanup(func() { _ = a.Close() })
	followed := a.replicated.Keys()
	for key, scope := range serverconfig.KeyScopes() {
		if scope.Scope == serverconfig.Replicated && !slices.Contains(followed, scope.Setting) {
			t.Errorf("server.yaml key %s is registered replicated as %s, which a cluster member does not follow (%v)", key, scope.Setting, followed)
		}
	}
}
