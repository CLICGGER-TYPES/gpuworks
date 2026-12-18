package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"gorm.io/gorm"
)

// failSignInReads makes the read of a user row by name fail while the
// returned flag is set: what AuthenticateUser meets while the control plane
// has no leader or its storage errors. Other reads (the session of a
// signed-in request, which reads by id) keep working.
func failSignInReads(t *testing.T, rig *tokenRig) *atomic.Bool {
	t.Helper()
	var failing atomic.Bool
	const hook = "test:sign-in-user-read"
	if err := rig.st.DB().Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
		if !failing.Load() || tx.Statement.Table != "users" {
			return
		}
		if where, ok := tx.Statement.Clauses["WHERE"]; ok && strings.Contains(fmt.Sprint(where.Expression), "username = ?") {
			tx.AddError(errors.New("injected: no known leader"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rig.st.DB().Callback().Query().Remove(hook) })
	return &failing
}

// A sign-in the store could not judge is not a failed login: it neither
// counts toward the throttle nor leaves the client throttled once the store
// answers again (GWKS-973). Wrong passwords still do. The injected error is
// not a refusal, so it is answered 500 (ADR 0147 decision 3: only the store
// makes a code of a database error, and a cluster member's store makes
// CLUSTER_LEADER_CHANGING of a missing leader).
func TestStoreFailureDuringSignInIsNotALoginFailure(t *testing.T) {
	rig := newTokenRig(t)
	failing := failSignInReads(t, rig)
	const good = `{"username":"admin","password":"gpuworks-test-password-2026"}`

	failing.Store(true)
	for i := 0; i < 3*loginFailureAllowance; i++ {
		rec := rig.do("", http.MethodPost, "/api/v1/auth/login", good)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("attempt %d while the store fails: %d %s, want 500", i+1, rec.Code, rec.Body)
		}
	}
	failing.Store(false)
	if rec := rig.do("", http.MethodPost, "/api/v1/auth/login", good); rec.Code != http.StatusOK {
		t.Fatalf("first sign-in after the store recovered: %d %s, want 200", rec.Code, rec.Body)
	}

	// The control: wrong passwords are counted as before.
	for i := 0; i < loginFailureAllowance; i++ {
		rec := rig.do("", http.MethodPost, "/api/v1/auth/login", `{"username":"admin","password":"not-the-password-2026"}`)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("wrong password %d: %d %s, want 401", i+1, rec.Code, rec.Body)
		}
	}
	if rec := rig.do("", http.MethodPost, "/api/v1/auth/login", good); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("after %d wrong passwords: %d %s, want 429", loginFailureAllowance, rec.Code, rec.Body)
	}
}

// The current-password check of a password change is throttled like a
// sign-in, and a store failure there is not counted either.
func TestStoreFailureDuringPasswordChangeIsNotALoginFailure(t *testing.T) {
	rig := newTokenRig(t)
	failing := failSignInReads(t, rig)
	body := `{"current_password":"gpuworks-test-password-2026","new_password":"Tiger#Lake9-2026"}`

	failing.Store(true)
	for i := 0; i < 3*loginFailureAllowance; i++ {
		rec := rig.do(rig.session, http.MethodPost, "/api/v1/auth/password", body)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("attempt %d while the store fails: %d %s, want 500", i+1, rec.Code, rec.Body)
		}
	}
	failing.Store(false)
	if rec := rig.do(rig.session, http.MethodPost, "/api/v1/auth/password", body); rec.Code != http.StatusOK {
		t.Fatalf("password change after the store recovered: %d %s, want 200", rec.Code, rec.Body)
	}
}
