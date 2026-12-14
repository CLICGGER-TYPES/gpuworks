package api

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// fakeServerSettings records what the handlers pass through and answers from
// canned values or errors.
type fakeServerSettings struct {
	StaticServerSettings
	listen     dto.ServerListen
	updateErr  error
	restartErr error
	updates    []dto.ServerListenUpdate
	localAddr  string
	restarts   int
}

func (f *fakeServerSettings) Listen() dto.ServerListen { return f.listen }
func (f *fakeServerSettings) UpdateListen(u dto.ServerListenUpdate, local string) (dto.ServerListen, error) {
	f.updates = append(f.updates, u)
	f.localAddr = local
	if f.updateErr != nil {
		return dto.ServerListen{}, f.updateErr
	}
	f.listen.Console, f.listen.Gateway, f.listen.RestartPending = u.Console, u.Gateway, true
	return f.listen, nil
}
func (f *fakeServerSettings) Restart() error {
	f.restarts++
	return f.restartErr
}

func serverSettingsRouter(t *testing.T, fake *fakeServerSettings) (http.Handler, string, string) {
	t.Helper()
	signer, err := auth.NewTokenSigner("server-settings-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	st := managementSessionTestStore(t)
	admin, _ := managementSessionTestToken(t, st, signer, auth.Claims{UserID: 1, Username: "admin", Role: "admin"})
	viewer, _ := managementSessionTestToken(t, st, signer, auth.Claims{UserID: 2, Username: "viewer", Role: "viewer"})
	return Router(Deps{Store: st, AuthSigner: signer, Server: fake}), admin, viewer
}

func serverSettingsCall(r http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 8800}))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestServerListenRoutesNeedAnAdministrator(t *testing.T) {
	fake := &fakeServerSettings{}
	r, admin, viewer := serverSettingsRouter(t, fake)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/server/listen"}, {http.MethodPut, "/api/v1/server/listen"}, {http.MethodPost, "/api/v1/server/restart"},
	} {
		if rec := serverSettingsCall(r, c.method, c.path, "", "{}"); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a token = %d", c.method, c.path, rec.Code)
		}
		if rec := serverSettingsCall(r, c.method, c.path, viewer, "{}"); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s as a viewer = %d", c.method, c.path, rec.Code)
		}
	}
	if len(fake.updates) != 0 || fake.restarts != 0 {
		t.Fatalf("an unauthorized request reached the settings: %+v %d", fake.updates, fake.restarts)
	}
	if rec := serverSettingsCall(r, http.MethodDelete, "/api/v1/server/listen", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous DELETE = %d", rec.Code)
	}
	if rec := serverSettingsCall(r, http.MethodDelete, "/api/v1/server/listen", admin, ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("authenticated DELETE = %d", rec.Code)
	}
}

func TestServerListenWireFormat(t *testing.T) {
	fake := &fakeServerSettings{listen: dto.ServerListen{
		Console: []string{"10.0.0.1:8800"}, Agent: []string{}, Gateway: []string{},
		Running:    []dto.ServerBinding{{Addr: "10.0.0.1:8800", Functions: []string{"console", "agent", "gateway"}}},
		ConfigPath: "/opt/gpuworks/server/server.yaml", Editable: true, RestartMode: "command",
		RestartCommand: "gpuworks restart --dir /opt/gpuworks/server",
	}}
	r, admin, _ := serverSettingsRouter(t, fake)
	rec := serverSettingsCall(r, http.MethodGet, "/api/v1/server/listen", admin, "")
	want := `{"console":["10.0.0.1:8800"],"agent":[],"gateway":[],"running":[{"addr":"10.0.0.1:8800","functions":["console","agent","gateway"]}],"restart_pending":false,"config_path":"/opt/gpuworks/server/server.yaml","editable":true,"overridden":false,"restart_mode":"command","restart_command":"gpuworks restart --dir /opt/gpuworks/server"}`
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != want {
		t.Fatalf("GET = %d\n%s\nwant\n%s", rec.Code, rec.Body.String(), want)
	}

	rec = serverSettingsCall(r, http.MethodPut, "/api/v1/server/listen", admin, `{"console":["10.0.0.1:8800"],"agent":[],"gateway":["10.0.0.2:443"]}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"restart_pending":true`) {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}
	got := fake.updates[0]
	if got.Gateway[0] != "10.0.0.2:443" || fake.localAddr != "10.0.0.1:8800" {
		t.Fatalf("update = %+v via %q", got, fake.localAddr)
	}
}

func TestServerListenErrorsAreProductErrors(t *testing.T) {
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{&ServerSettingsError{Code: ErrorServerListenLockout, Fallback: "lockout", Params: map[string]any{"address": "10.0.0.1:8800"}}, 400, ErrorServerListenLockout},
		{&ServerSettingsError{Code: ErrorServerListenNotLocal, Fallback: "not local", Params: map[string]any{"address": "1.2.3.4:1"}}, 400, ErrorServerListenNotLocal},
		{&ServerSettingsError{Code: ErrorServerListenReadOnly, Fallback: "read only"}, 409, ErrorServerListenReadOnly},
		{errors.New("disk full"), 500, ""},
	} {
		fake := &fakeServerSettings{updateErr: c.err}
		r, admin, _ := serverSettingsRouter(t, fake)
		rec := serverSettingsCall(r, http.MethodPut, "/api/v1/server/listen", admin, `{"console":["10.0.0.1:8800"]}`)
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != c.status || (c.code != "" && body["code"] != c.code) {
			t.Fatalf("%v -> %d %s", c.err, rec.Code, rec.Body.String())
		}
	}
	fake := &fakeServerSettings{}
	r, admin, _ := serverSettingsRouter(t, fake)
	if rec := serverSettingsCall(r, http.MethodPut, "/api/v1/server/listen", admin, `{"console":`); rec.Code != 400 || !strings.Contains(rec.Body.String(), ErrorServerListenInvalid) {
		t.Fatalf("malformed body = %d %s", rec.Code, rec.Body.String())
	}
	if len(fake.updates) != 0 {
		t.Fatal("a malformed body reached the settings")
	}
}

func TestServerRestartAnswersAcceptedOrExplainsTheCommand(t *testing.T) {
	fake := &fakeServerSettings{}
	r, admin, _ := serverSettingsRouter(t, fake)
	if rec := serverSettingsCall(r, http.MethodPost, "/api/v1/server/restart", admin, ""); rec.Code != http.StatusAccepted || strings.TrimSpace(rec.Body.String()) != `{"status":"restarting"}` || fake.restarts != 1 {
		t.Fatalf("restart = %d %s", rec.Code, rec.Body.String())
	}
	fake.restartErr = &ServerSettingsError{Code: ErrorServerRestartManual, Fallback: "run it", Params: map[string]any{"command": "gpuworks restart"}}
	rec := serverSettingsCall(r, http.MethodPost, "/api/v1/server/restart", admin, "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"command":"gpuworks restart"`) {
		t.Fatalf("manual restart = %d %s", rec.Code, rec.Body.String())
	}
	// Without configured settings the API still answers, read-only.
	st := managementSessionTestStore(t)
	signer, err := auth.NewTokenSigner("server-settings-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin, err = managementSessionTestToken(t, st, signer, auth.Claims{Username: "admin", Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	plain := Router(Deps{Store: st, AuthSigner: signer})
	if rec := serverSettingsCall(plain, http.MethodPut, "/api/v1/server/listen", admin, `{"console":["10.0.0.1:8800"]}`); rec.Code != http.StatusConflict {
		t.Fatalf("static settings update = %d %s", rec.Code, rec.Body.String())
	}
}

// A member of a control plane cluster refuses both per-member changes with
// SERVER_SETTING_PER_MEMBER; the handler answers 409 with the settings'
// parameters as they are, exactly, on the wire (ADR 0120 decision 6.4).
func TestServerSettingPerMemberIsAConflictWithItsParameters(t *testing.T) {
	refusal := func(setting string) error {
		return &ServerSettingsError{Code: ErrorServerSettingPerMember, Fallback: "edit the member's server.yaml",
			Params: map[string]any{"setting": setting, "config_path": "/opt/gpuworks/server.yaml"}}
	}
	fake := &fakeServerSettings{updateErr: refusal("listen"), restartErr: refusal("restart")}
	r, admin, _ := serverSettingsRouter(t, fake)
	for _, c := range []struct{ method, path, body, want string }{
		{http.MethodPut, "/api/v1/server/listen", `{"console":["10.0.0.1:8800"]}`,
			`{"code":"SERVER_SETTING_PER_MEMBER","error":"edit the member's server.yaml","params":{"config_path":"/opt/gpuworks/server.yaml","setting":"listen"}}`},
		{http.MethodPost, "/api/v1/server/restart", "",
			`{"code":"SERVER_SETTING_PER_MEMBER","error":"edit the member's server.yaml","params":{"config_path":"/opt/gpuworks/server.yaml","setting":"restart"}}`},
	} {
		rec := serverSettingsCall(r, c.method, c.path, admin, c.body)
		var got, want map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("%s %s: %v", c.method, c.path, err)
		}
		_ = json.Unmarshal([]byte(c.want), &want)
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		if rec.Code != http.StatusConflict || string(gotJSON) != string(wantJSON) {
			t.Fatalf("%s %s = %d %s\nwant 409 %s", c.method, c.path, rec.Code, gotJSON, wantJSON)
		}
	}
}

// The rows a cluster keeps instead of server.yaml (ADR 0120 decision 6) are
// neither listed nor written by the generic settings routes: each has its
// own route, which validates it.
func TestServerFileSettingsHaveTheirOwnRoutes(t *testing.T) {
	signer, err := auth.NewTokenSigner("server-settings-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	st := managementSessionTestStore(t)
	admin, _ := managementSessionTestToken(t, st, signer, auth.Claims{UserID: 1, Username: "admin", Role: "admin"})
	r := Router(Deps{Store: st, AuthSigner: signer, Server: &fakeServerSettings{}})
	for key, route := range map[string]string{
		"update_channel": "/api/v1/updates/channel", "auto_check_updates": "/api/v1/updates/auto-check",
		"usage_report": "/api/v1/usage-report/enabled", "outbound_policy": "/api/v1/server/outbound-policy",
	} {
		rec := serverSettingsCall(r, http.MethodPut, "/api/v1/settings/"+key, admin, `true`)
		want := `{"code":"SETTING_HAS_OWN_ROUTE","error":"` + key + ` is set through ` + route + `","params":{"route":"` + route + `","setting":"` + key + `"}}`
		if rec.Code != http.StatusBadRequest || strings.TrimSpace(rec.Body.String()) != want {
			t.Errorf("PUT %s = %d %s\nwant 400 %s", key, rec.Code, rec.Body.String(), want)
		}
		if raw, err := st.LookupSetting(store.SettingKey(key)); err != nil || raw != "" {
			t.Errorf("PUT %s stored %q, %v", key, raw, err)
		}
	}
	for key, raw := range map[store.SettingKey]string{
		store.SettingUpdateChannel: `"release"`, store.SettingAutoCheckUpdates: `true`, store.SettingUsageReport: `true`,
		store.SettingOutboundPolicy: `{"restrict_private_hosts":false,"allow_private_hosts":[]}`,
	} {
		if _, err := st.SeedSettingRow(context.Background(), string(key), raw); err != nil {
			t.Fatal(err)
		}
	}
	rec := serverSettingsCall(r, http.MethodGet, "/api/v1/settings", admin, "")
	var listed map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); rec.Code != http.StatusOK || err != nil {
		t.Fatalf("GET settings = %d %s", rec.Code, rec.Body.String())
	}
	for _, key := range []string{"update_channel", "auto_check_updates", "usage_report", "outbound_policy"} {
		if _, ok := listed[key]; ok {
			t.Errorf("GET settings lists %s: %s", key, rec.Body.String())
		}
	}
}

func TestServerListenClusterPerMemberWireFormat(t *testing.T) {
	fake := &fakeServerSettings{listen: dto.ServerListen{
		Console: []string{"10.0.0.1:8800"}, Agent: []string{}, Gateway: []string{},
		Running:    []dto.ServerBinding{{Addr: "10.0.0.1:8800", Functions: []string{"console", "agent", "gateway"}}},
		ConfigPath: "/opt/gpuworks/server/server.yaml", Editable: false, PerMember: true, RestartMode: "command",
		RestartCommand: "gpuworks restart --dir /opt/gpuworks/server",
	}}
	r, admin, _ := serverSettingsRouter(t, fake)
	rec := serverSettingsCall(r, http.MethodGet, "/api/v1/server/listen", admin, "")
	want := `{"console":["10.0.0.1:8800"],"agent":[],"gateway":[],"running":[{"addr":"10.0.0.1:8800","functions":["console","agent","gateway"]}],"restart_pending":false,"config_path":"/opt/gpuworks/server/server.yaml","editable":false,"overridden":false,"per_member":true,"restart_mode":"command","restart_command":"gpuworks restart --dir /opt/gpuworks/server"}`
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != want {
		t.Fatalf("GET = %d\n%s\nwant\n%s", rec.Code, rec.Body.String(), want)
	}
}
