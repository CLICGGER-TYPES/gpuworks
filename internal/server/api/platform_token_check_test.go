package api

import (
	"bytes"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// failPlatformTokenReads fails reads of the platform_tokens table while armed,
// the way a replicated read fails during a leader change (go-dqlite reports
// not-leader as driver.ErrBadConn).
func failPlatformTokenReads(t *testing.T, st *store.Store) *atomic.Bool {
	t.Helper()
	var armed atomic.Bool
	const name = "api:fail_platform_token_read"
	err := st.DB().Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		if armed.Load() && tx.Statement.Table == "platform_tokens" {
			tx.AddError(fmt.Errorf("injected leader change: %w", driver.ErrBadConn))
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DB().Callback().Query().Remove(name) })
	return &armed
}

const (
	// A refusal before the handler, retryable, in the refusal's one shape
	// (ADR 0147 decision 3 A: the body carries retry).
	platformTokenUncheckedBody = `{"code":"SERVICE_UNAVAILABLE","error":"the service cannot answer right now; send the request again","retry":true}` + "\n"
	authenticationRequiredBody = `{"code":"AUTHENTICATION_REQUIRED","error":"authentication required"}` + "\n"
)

// A valid platform token the store cannot check is not an invalid token: the
// client is told to send the request again (503, Retry-After), not to replace
// its token, on the management API and on MCP alike, and nothing runs as the
// token's user. Once the store answers, the same token is served; an invalid
// token stays 401 with today's body.
func TestPlatformTokenTheStoreCannotCheckIs503(t *testing.T) {
	var logs bytes.Buffer
	rig := newTokenRig(t, func(d *Deps) { d.Log = slog.New(slog.NewTextHandler(&logs, nil)) })
	token := rig.mint("read")
	armed := failPlatformTokenReads(t, rig.st)
	armed.Store(true)
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/api/v1/auth/me", ""},
		{"GET", "/api/v1/nodes", ""},
		{"POST", "/api/v1/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`},
	} {
		rec := rig.do(token, c.method, c.path, c.body)
		if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != platformTokenUncheckedBody {
			t.Fatalf("%s %s with a token the store cannot check = %d %s, want 503 %s", c.method, c.path, rec.Code, rec.Body, platformTokenUncheckedBody)
		}
		if got := rec.Header().Get("Retry-After"); got != "2" {
			t.Fatalf("%s %s Retry-After = %q, want 2", c.method, c.path, got)
		}
	}
	// The cause is logged once for the burst, not per request.
	if n := strings.Count(logs.String(), "api could not check the platform token"); n != 1 || !strings.Contains(logs.String(), "injected leader change") {
		t.Fatalf("log has %d token-check lines, want 1 naming the store error:\n%s", n, logs.String())
	}

	armed.Store(false)
	if rec := rig.do(token, "GET", "/api/v1/auth/me", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"username":"admin"`) {
		t.Fatalf("valid token after the store recovered = %d %s", rec.Code, rec.Body)
	}
	revoked := rig.mint("write")
	var rows []store.PlatformToken
	if err := rig.st.DB().Where("name = ?", "t-write").Find(&rows).Error; err != nil || len(rows) != 1 {
		t.Fatalf("token rows = %+v %v", rows, err)
	}
	if _, err := rig.st.InTenant(store.DefaultTenantID).DeletePlatformToken(rows[0].UserID, rows[0].ID); err != nil {
		t.Fatal(err)
	}
	for name, bearer := range map[string]string{
		"unknown token": "gwp_" + strings.Repeat("a", 43),
		"revoked token": revoked,
		"wrong secret":  token[:len(token)-1] + "x",
	} {
		rec := rig.do(bearer, "GET", "/api/v1/nodes", "")
		if rec.Code != http.StatusUnauthorized || rec.Body.String() != authenticationRequiredBody || rec.Header().Get("Retry-After") != "" {
			t.Fatalf("%s = %d %q Retry-After=%q, want 401 %s", name, rec.Code, rec.Body, rec.Header().Get("Retry-After"), authenticationRequiredBody)
		}
	}
}

// The unchecked error is never mistaken for a refusal or an identity: it
// keeps the store's error for the log, and the auth error writer answers it
// 503 even though it is not one of the refusals it answers 401.
func TestAuthenticateIdentityKeepsTheStoreError(t *testing.T) {
	rig := newTokenRig(t)
	token := rig.mint("read")
	armed := failPlatformTokenReads(t, rig.st)
	armed.Store(true)
	a := &apiHandlers{d: Deps{Store: rig.st}}
	req, _ := http.NewRequest("GET", "/api/v1/nodes", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	id, err := a.authenticateIdentity(req)
	var unchecked *platformTokenUnchecked
	if !errors.As(err, &unchecked) || !errors.Is(err, driver.ErrBadConn) || errors.Is(err, store.ErrInvalidPlatformToken) {
		t.Fatalf("authenticateIdentity during a failed read = %v, want the store's error", err)
	}
	if id.token != nil || id.claims.UserID != 0 {
		t.Fatalf("a failed check named an identity: %+v", id)
	}
	if _, ok := a.claimsFromRequest(req); ok {
		t.Fatal("claimsFromRequest accepted a token that could not be checked")
	}
	if a.managementStreamAllowed(req, auth.NoAction) {
		t.Fatal("a stream kept a token that could not be checked")
	}
}

func TestPlatformTokenCheckLogIsRateLimited(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	var l platformTokenCheckLog
	for range 5 {
		l.failed(log, errors.New("boom"))
	}
	if n := strings.Count(logs.String(), "api could not check the platform token"); n != 1 {
		t.Fatalf("5 failures within the interval logged %d lines, want 1", n)
	}
	// Past the interval the next failure logs again and counts the rest.
	l.mu.Lock()
	l.last = l.last.Add(-platformTokenCheckLogInterval)
	l.mu.Unlock()
	l.failed(log, errors.New("boom"))
	if n := strings.Count(logs.String(), "api could not check the platform token"); n != 2 || !strings.Contains(logs.String(), "suppressed_since_last=4") {
		t.Fatalf("log after the interval:\n%s", logs.String())
	}
	l.failed(nil, errors.New("no logger")) // must not panic
}
