package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// An event has the request id, the addresses and the credential reference of
// the access log line of its request, for a session and for a platform token,
// through a listed proxy, an unlisted one and none. No column holds the
// credential itself or its hash.
func TestAnEventMatchesTheAccessLogLineOfItsRequest(t *testing.T) {
	var logs strings.Builder
	dir := t.TempDir()
	const password = "gpuworks-test-password-2026"
	application, err := New(Config{Addr: "127.0.0.1:0", DataDir: dir, DBPath: filepath.Join(dir, "gpuworks.db"), AdminUser: "admin",
		AdminPassword: password, TrustedProxies: "192.0.2.10", Extensions: Extensions{Modules: []Module{auditModule{"audit_test"}}}},
		slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { application.proxy.Close() })
	t.Cleanup(func() {
		if err := application.Close(); err != nil {
			t.Errorf("app.Close: %v", err)
		}
	})
	send := func(path, body, peer, cookie, bearer string) (*httptest.ResponseRecorder, string) {
		t.Helper()
		logs.Reset()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.RemoteAddr = peer
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", "198.51.100.9")
		req.Header.Set("X-Request-ID", "forged")
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: "gpuworks_session", Value: cookie})
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		application.http.Handler.ServeHTTP(rec, req)
		if rec.Code/100 != 2 {
			t.Fatalf("POST %s = %d %s", path, rec.Code, rec.Body)
		}
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, `msg="http request"`) {
				return rec, line
			}
		}
		t.Fatalf("POST %s logged no request line:\n%s", path, logs.String())
		return nil, ""
	}
	field := func(line, name string) string {
		if m := regexp.MustCompile(` ` + name + `=(\S+)`).FindStringSubmatch(line); m != nil {
			return m[1]
		}
		return ""
	}

	rec, _ := send("/api/v1/auth/login", `{"username":"admin","password":"`+password+`"}`, "203.0.113.5:4000", "", "")
	var session string
	for _, c := range rec.Result().Cookies() {
		if c.Name == "gpuworks_session" {
			session = c.Value
		}
	}
	rec, _ = send("/api/v1/platform-tokens", `{"name":"ci","scope":"write"}`, "203.0.113.5:4000", session, "")
	var created struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.Token == "" || session == "" {
		t.Fatalf("credentials: %v, %s", err, rec.Body)
	}

	secrets := []string{session, created.Token, password}
	for _, secret := range secrets {
		sum := sha256.Sum256([]byte(secret))
		secrets = append(secrets, hex.EncodeToString(sum[:]))
	}
	var hashes []string
	if err := application.store.DB().Table("management_sessions").Pluck("token_hash", &hashes).Error; err != nil || len(hashes) == 0 {
		t.Fatalf("session hashes = %v, %v", hashes, err)
	}
	secrets = append(secrets, hashes...)

	for i, c := range []struct{ name, peer, cookie, bearer, client, viaPeer string }{
		{"a session through a listed proxy", "192.0.2.10:4001", session, "", "198.51.100.9", "192.0.2.10"},
		{"a session through an unlisted proxy", "192.0.2.20:4002", session, "", "192.0.2.20", ""},
		{"a token sent directly", "203.0.113.5:4003", "", created.Token, "203.0.113.5", ""},
	} {
		_, line := send("/api/v1/priority-classes", fmt.Sprintf(`{"name":"class-%d","value":%d}`, i, 30+i), c.peer, c.cookie, c.bearer)
		var rows []map[string]any
		if err := application.store.DB().Table("audit_events").Order("id").Find(&rows).Error; err != nil || len(rows) != i+1 {
			t.Fatalf("%d events, %v, want %d", len(rows), err, i+1)
		}
		row := rows[i]
		column := func(name string) string {
			if row[name] == nil {
				return ""
			}
			if b, ok := row[name].([]byte); ok {
				return string(b) + hex.EncodeToString(b)
			}
			return fmt.Sprint(row[name])
		}
		if column("object_id") != fmt.Sprintf("class-%d", i) || column("client_addr") != c.client || column("peer_addr") != c.viaPeer {
			t.Errorf("%s: event = %v", c.name, row)
		}
		for name, logged := range map[string]string{"request_id": "request_id", "client_addr": "client_addr", "peer_addr": "peer_addr", "credential_ref": "credential"} {
			if got, want := column(name), field(line, logged); got != want || (want == "" && name != "peer_addr") {
				t.Errorf("%s: %s = %q, the access log has %q:\n%s", c.name, name, got, want, line)
			}
		}
		for name := range row {
			for _, secret := range secrets {
				if strings.Contains(column(name), secret) {
					t.Errorf("%s: column %s holds a credential or its hash", c.name, name)
				}
			}
		}
	}
}
