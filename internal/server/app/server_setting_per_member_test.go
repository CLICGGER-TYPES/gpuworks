package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/agentbin"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
)

// perMemberApp runs a server with a server.yaml and a service manager to
// restart it, as a cluster member when ha says so, and returns its console
// base URL and the server.yaml path.
func perMemberApp(t *testing.T, ha haRuntime) (string, string) {
	t.Helper()
	_, base, path := settingsApp(t, ha, "")
	return base, path
}

// settingsApp is perMemberApp with more server.yaml (extra, YAML lines after
// listen) loaded into the configuration as the command line loads it, and
// the App.
func settingsApp(t *testing.T, ha haRuntime, extra string) (*App, string, string) {
	t.Helper()
	port := freePortFor(t, "127.0.0.2")
	dir := t.TempDir()
	path := filepath.Join(dir, serverconfig.FileName)
	if err := os.WriteFile(path, []byte("listen:\n  console: [127.0.0.2:"+port+"]\n"+extra), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := serverconfig.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	host := serverconfig.Host{Interfaces: func() ([]serverconfig.Interface, error) {
		return []serverconfig.Interface{{Name: "lo", Up: true, Addrs: []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("127.0.0.2"), net.ParseIP("127.0.0.3")}}}, nil
	}}
	cfg := Config{
		Listen: serverconfig.Listen{Console: []string{"127.0.0.2:" + port}}, ConfigPath: path, Host: host, SelfRestart: true,
		DataDir: dir, DBPath: filepath.Join(dir, "gpuworks.db"), AdminUser: "admin", AdminPassword: "gpuworks-test-password-2026",
		UpdateChannel: file.UpdateChannel, ManualUpdateChecks: file.AutoCheckUpdates != nil && !*file.AutoCheckUpdates,
		UsageReportOff:               file.UsageReport != nil && !*file.UsageReport,
		OutboundRestrictPrivateHosts: file.OutboundRestrictPrivateHosts, OutboundAllowPrivateHosts: file.OutboundAllowPrivateHosts,
		AuthLocalPassword: file.Auth.LocalPassword, AuthExternalProvision: file.Auth.External.Provision,
	}
	if d, err := time.ParseDuration(file.SessionIdleTimeout); err == nil && d > 0 {
		cfg.SessionIdleTimeout = d
	}
	if d, err := time.ParseDuration(file.SessionMaxLifetime); err == nil && d > 0 {
		cfg.SessionMaxLifetime = d
	}
	cfg = normalizeRuntimeConfig(cfg)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	events := bus.New()
	st, master, err := openCredentialStore(cfg, events, log)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.agents, err = agentbin.Prepare(cfg.DataDir); err != nil {
		t.Fatal(err)
	}
	a, err := assembleBusiness(cfg, log, events, st, master, ha)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
		}
		_ = a.Close()
	})
	// Run binds after it opens the store; wait on the listeners, not a guess.
	deadline := time.Now().Add(60 * time.Second)
	for {
		a.lnMu.RLock()
		up := a.lns != nil
		a.lnMu.RUnlock()
		if up {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("server stopped before it bound: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("listeners did not bind")
		}
	}
	return a, "http://127.0.0.2:" + port, path
}

// On a member of a control plane cluster the console cannot change the
// listen addresses or restart the server: both are the member's own, and the
// request reaches whichever member serves business. Both answer 409
// SERVER_SETTING_PER_MEMBER with the manual way, change nothing and leave
// the server running (ADR 0120 decision 6.4).
func TestAClusterMemberRefusesListenAndRestartAsPerMember(t *testing.T) {
	base, path := perMemberApp(t, &recordingRuntime{member: true})
	token := login(t, base)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		method, route, setting string
		body                   []byte
	}{
		{http.MethodPut, "/api/v1/server/listen", "listen", []byte(`{"console":["127.0.0.2:1"],"gateway":["127.0.0.3:1"]}`)},
		{http.MethodPost, "/api/v1/server/restart", "restart", nil},
	} {
		code, body := status(t, c.method, base+c.route, token, c.body)
		var got struct {
			Code   string         `json:"code"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("%s %s: %v in %s", c.method, c.route, err, body)
		}
		if code != http.StatusConflict || got.Code != "SERVER_SETTING_PER_MEMBER" || got.Params["setting"] != c.setting || got.Params["config_path"] != path || len(got.Params) != 2 {
			t.Fatalf("%s %s = %d %s", c.method, c.route, code, body)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(before) {
		t.Fatalf("server.yaml changed:\n%s\nwas\n%s (%v)", after, before, err)
	}
	// The refused restart did not end the process: it still answers.
	if code, body := status(t, http.MethodGet, base+"/api/v1/server/listen", token, nil); code != http.StatusOK {
		t.Fatalf("GET listen after the refusals = %d %s", code, body)
	}
}

// A single server keeps both: the same requests save the addresses and
// restart it.
func TestASingleServerStillSavesListenAndRestarts(t *testing.T) {
	base, path := perMemberApp(t, nil)
	token := login(t, base)
	code, body := status(t, http.MethodPut, base+"/api/v1/server/listen", token, []byte(`{"console":["127.0.0.2:1"]}`))
	// The saved console moves away from the address this request came on.
	if code != http.StatusBadRequest || !json.Valid(body) || !containsCode(body, "SERVER_LISTEN_LOCKOUT") {
		t.Fatalf("PUT listen = %d %s", code, body)
	}
	saved, err := serverconfig.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	console := saved.Listen.Console[0]
	code, body = status(t, http.MethodPut, base+"/api/v1/server/listen", token, []byte(`{"console":["`+console+`"],"gateway":["127.0.0.3:1"]}`))
	if code != http.StatusOK {
		t.Fatalf("PUT listen = %d %s", code, body)
	}
	if saved, err = serverconfig.Load(path); err != nil || len(saved.Listen.Gateway) != 1 {
		t.Fatalf("server.yaml = %+v, %v", saved, err)
	}
	code, body = status(t, http.MethodPost, base+"/api/v1/server/restart", token, nil)
	if code != http.StatusAccepted || string(body) != "{\"status\":\"restarting\"}\n" {
		t.Fatalf("POST restart = %d %s", code, body)
	}
}

func containsCode(body []byte, code string) bool {
	var got struct {
		Code string `json:"code"`
	}
	return json.Unmarshal(body, &got) == nil && got.Code == code
}

// On a cluster member, GET /api/v1/server/listen must advertise editable:false,
// per_member:true and non-self restart_mode so the console disables edits
// instead of letting the operator submit a PUT that always fails with 409
// SERVER_SETTING_PER_MEMBER.
func TestAClusterMemberReportsListenAsPerMemberReadOnly(t *testing.T) {
	base, _ := perMemberApp(t, &recordingRuntime{member: true})
	token := login(t, base)
	code, body := status(t, http.MethodGet, base+"/api/v1/server/listen", token, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/server/listen = %d %s", code, body)
	}
	var got struct {
		Editable       bool   `json:"editable"`
		PerMember      bool   `json:"per_member"`
		RestartPending bool   `json:"restart_pending"`
		RestartMode    string `json:"restart_mode"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	if got.Editable || !got.PerMember || got.RestartPending || got.RestartMode != "command" {
		t.Fatalf("cluster member listen = %+v (raw: %s), want editable=false per_member=true restart_pending=false restart_mode=command", got, body)
	}

	// Single server keeps editable=true, per_member=false and self restart.
	singleBase, _ := perMemberApp(t, nil)
	singleToken := login(t, singleBase)
	code, body = status(t, http.MethodGet, singleBase+"/api/v1/server/listen", singleToken, nil)
	if code != http.StatusOK {
		t.Fatalf("single GET /api/v1/server/listen = %d %s", code, body)
	}
	var singleGot struct {
		Editable    bool   `json:"editable"`
		PerMember   bool   `json:"per_member"`
		RestartMode string `json:"restart_mode"`
	}
	if err := json.Unmarshal(body, &singleGot); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	if !singleGot.Editable || singleGot.PerMember || singleGot.RestartMode != "self" {
		t.Fatalf("single server listen = %+v (raw: %s), want editable=true per_member=false restart_mode=self", singleGot, body)
	}
}
