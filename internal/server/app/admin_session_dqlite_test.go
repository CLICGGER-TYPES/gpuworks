//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestLocalAdminSessionLongPathAndRefusals(t *testing.T) {
	ctx := t.Context()
	// Build a dataDir strictly longer than Linux's 108-byte sun_path limit.
	base := t.TempDir()
	longDir := filepath.Join(base, strings.Repeat("a", 50), strings.Repeat("b", 50), strings.Repeat("c", 30))
	if len(filepath.Join(longDir, adminSessionSocketName)) <= 108 {
		t.Fatalf("test dataDir path not >108 bytes: %d", len(filepath.Join(longDir, adminSessionSocketName)))
	}
	if err := os.MkdirAll(filepath.Join(longDir, "cluster-enrollment"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(longDir, "cluster-enrollment", "config.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Verify both seed (cluster-enrollment/config.json) and joined
	// (gpuworks.db.join/config.json) layouts are recognized as cluster members.
	if !isClusterMemberDataDir(longDir) {
		t.Fatal("expected seed cluster-enrollment/config.json directory to be recognized as cluster member")
	}
	joinedDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(joinedDir, "gpuworks.db.join"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(joinedDir, "gpuworks.db.join", "config.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !isClusterMemberDataDir(joinedDir) {
		t.Fatal("expected joined gpuworks.db.join/config.json directory to be recognized as cluster member")
	}

	origRoot := adminSessionRootCheck
	origPeer := adminSessionPeerAllowed
	t.Cleanup(func() {
		adminSessionRootCheck = origRoot
		adminSessionPeerAllowed = origPeer
	})

	// 1. Non-root refused before touching socket.
	adminSessionRootCheck = func() bool { return false }
	if _, err := RequestLocalAdminSession(ctx, longDir, "admin", "root"); !hasProductCode(err, messages.ErrorAdminSessionRootRequired) {
		t.Fatalf("non-root: err=%v want %s", err, messages.ErrorAdminSessionRootRequired)
	}
	adminSessionRootCheck = func() bool { return true }

	// 2. Non-member directory refused.
	nonMember := t.TempDir()
	if _, err := RequestLocalAdminSession(ctx, nonMember, "admin", "root"); !hasProductCode(err, messages.ErrorAdminSessionNotAMember) {
		t.Fatalf("non-member: err=%v want %s", err, messages.ErrorAdminSessionNotAMember)
	}

	// 3. Server not running -> ADMIN_SESSION_SERVER_NOT_RUNNING.
	if _, err := RequestLocalAdminSession(ctx, longDir, "admin", "root"); !hasProductCode(err, messages.ErrorAdminSessionServerNotRunning) {
		t.Fatalf("server not running: err=%v want %s", err, messages.ErrorAdminSessionServerNotRunning)
	}

	st, err := store.Open(filepath.Join(longDir, "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, _, _, err := st.EnsureAdmin("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	// Close business writes to prove local admin-session still writes while
	// business is closed (ADR 0109 decision 19).
	if err := st.InstallBusinessWriteBarrier(func(context.Context) error { return store.ErrBusinessWritesClosed }); err != nil {
		t.Fatal(err)
	}
	// Create additional accounts: non-admin, disabled admin, locked admin.
	now := time.Now().UTC()
	disabledAt := now
	lockedUntil := now.Add(time.Hour)
	lockReason := "admin"
	for _, u := range []*store.User{
		{TenantID: store.DefaultTenantID, Username: "member1", PasswordHash: "hash1", Role: "member"},
		{TenantID: store.DefaultTenantID, Username: "disabled_admin", PasswordHash: "hash2", Role: "admin", DisabledAt: &disabledAt},
		{TenantID: store.DefaultTenantID, Username: "locked_admin", PasswordHash: "hash3", Role: "admin", LockedAt: &now, LockedUntil: &lockedUntil, LockReason: &lockReason},
	} {
		if err := st.DB().Create(u).Error; err != nil {
			t.Fatal(err)
		}
	}

	var logBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logBuf, nil))
	var currentClosure *messages.Refusal

	// 4. Non-root peer rejected via SO_PEERCRED.
	adminSessionPeerAllowed = func(uid uint32) bool { return false }
	srv, err := startAdminSessionServer(longDir, st, "member-1", func() *messages.Refusal { return currentClosure }, log)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RequestLocalAdminSession(ctx, longDir, "admin", "alice"); err == nil {
		t.Fatal("non-root peer was accepted on admin-session socket")
	}
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}

	// 5. Allowed peer (simulating root uid 0 in unprivileged test env).
	myUID := uint32(os.Geteuid())
	adminSessionPeerAllowed = func(uid uint32) bool { return uid == myUID }
	srv, err = startAdminSessionServer(longDir, st, "member-1", func() *messages.Refusal { return currentClosure }, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	// 6. Success on business-closed member over >108-byte path.
	res, err := RequestLocalAdminSession(ctx, longDir, "admin", "alice")
	if err != nil {
		t.Fatalf("RequestLocalAdminSession failed: %v", err)
	}
	if res.Token == "" || res.CookieName != adminSessionCookieName || res.User != "admin" {
		t.Fatalf("unexpected result: %+v", res)
	}
	u, sess, err := st.ManagementSessionByHashContext(ctx, store.HashToken(res.Token))
	if err != nil || u == nil || sess == nil {
		t.Fatalf("issued session not found in store: u=%v sess=%v err=%v", u, sess, err)
	}
	if !sess.ExpiresAt.Equal(sess.AbsoluteExpiresAt) {
		t.Fatalf("local admin session must not be renewable: expires=%v abs=%v", sess.ExpiresAt, sess.AbsoluteExpiresAt)
	}
	if d := sess.AbsoluteExpiresAt.Sub(sess.CreatedAt); d != LocalAdminSessionTTL {
		t.Fatalf("local admin session TTL=%v want %v", d, LocalAdminSessionTTL)
	}
	// Audit log exists and never contains the credential.
	logs := logBuf.String()
	if !strings.Contains(logs, "audit=true") || !strings.Contains(logs, "action=local_admin_session") || !strings.Contains(logs, "by=alice") {
		t.Fatalf("missing audit log fields: %s", logs)
	}
	if strings.Contains(logs, res.Token) {
		t.Fatalf("audit log leaked raw session credential!")
	}

	// 7. Account refusals: not_found, not_admin, disabled, locked.
	accountCases := []struct {
		user   string
		reason string
	}{
		{"nobody", messages.AdminSessionUserNotFound},
		{"member1", messages.AdminSessionUserNotAdmin},
		{"disabled_admin", messages.AdminSessionUserDisabled},
		{"locked_admin", messages.AdminSessionUserLocked},
	}
	for _, tc := range accountCases {
		_, err := RequestLocalAdminSession(ctx, longDir, tc.user, "root")
		var pe *messages.ProductError
		if !errors.As(err, &pe) || pe.Code() != messages.ErrorAdminSessionUserRefused || pe.Params()["reason"] != tc.reason {
			t.Fatalf("user %s: err=%v want %s(reason=%s)", tc.user, err, messages.ErrorAdminSessionUserRefused, tc.reason)
		}
	}

	// 8. Management closure refusals.
	currentClosure = messages.Persistent(messages.ErrorClusterDataSuperseded, map[string]any{"generation": "1", "superseding_generation": "2", "peer": "p"}, "superseded")
	if _, err := RequestLocalAdminSession(ctx, longDir, "admin", "root"); !hasProductCode(err, messages.ErrorClusterDataSuperseded) {
		t.Fatalf("superseded: err=%v", err)
	}
	currentClosure = messages.Retryable(api.ErrorClusterClockSkew, 5*time.Second, map[string]any{"offset_ms": int64(40000), "limit_ms": int64(30000)}, "clock skew")
	if _, err := RequestLocalAdminSession(ctx, longDir, "admin", "root"); !hasProductCode(err, api.ErrorClusterClockSkew) {
		t.Fatalf("clock skew: err=%v", err)
	}
	currentClosure = messages.Retryable(api.ErrorClusterUnavailable, 5*time.Second, map[string]any{"reason": "member_revoked"}, "revoked")
	if _, err := RequestLocalAdminSession(ctx, longDir, "admin", "root"); !hasProductCode(err, api.ErrorClusterUnavailable) {
		t.Fatalf("revoked: err=%v", err)
	}
}

func hasProductCode(err error, code string) bool {
	var pe *messages.ProductError
	return errors.As(err, &pe) && pe.Code() == code
}
