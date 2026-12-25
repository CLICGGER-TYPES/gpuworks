package api

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// settingReadFailureRig is a store and router whose reads of one setting
// key fail like a replicated read during an election while fail is set.
type settingReadFailureRig struct {
	st     *store.Store
	router http.Handler
	admin  string
	fail   atomic.Bool
}

func newSettingReadFailureRig(t *testing.T, key store.SettingKey) *settingReadFailureRig {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	signer, admin := roleTestToken(t, st, "admin")
	rig := &settingReadFailureRig{st: st, router: Router(Deps{Store: st, AuthSigner: signer}), admin: admin}
	name := "test:fail-read-" + key.String()
	if err := st.DB().Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		if rig.fail.Load() && tx.Statement.Table == "settings" && strings.Contains(fmt.Sprint(tx.Statement.Clauses["WHERE"].Expression), key.String()) {
			_ = tx.AddError(driver.ErrBadConn)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DB().Callback().Query().Remove(name) })
	return rig
}

func (r *settingReadFailureRig) call(method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.router.ServeHTTP(rec, req)
	return rec
}

// A form that saves one field of a setting must not save the rest from a
// read that failed. Each case stores a value, makes reads of that setting
// fail, sends what the console sends, and checks the answer is an error and
// the stored value unchanged. The injected driver error is not a refusal in
// this build, so the answer is 500 (ADR 0147 decision 3). Before, the deployment policy PUT and the branding
// PATCH overlaid the body on the defaults, and the branding GET answered 200
// with empty fields, which the settings page then saved back whole.
func TestASettingFormWhoseReadFailsChangesNothing(t *testing.T) {
	t.Run("deployment policy PUT", func(t *testing.T) {
		rig := newSettingReadFailureRig(t, store.SettingDeploymentPolicy)
		saved := store.DefaultDeploymentPolicy()
		saved.PendingTimeoutSec *= 2
		saved.EventRetentionDays += 7
		raw, _ := json.Marshal(saved)
		if err := rig.st.SetSetting(store.SettingDeploymentPolicy, string(raw)); err != nil {
			t.Fatal(err)
		}
		rig.fail.Store(true)
		rec := rig.call(http.MethodPut, "/api/v1/settings/deployment", rig.admin, fmt.Sprintf(`{"start_timeout_sec":%d}`, saved.StartTimeoutSec+60))
		rig.fail.Store(false)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("PUT over a failed read = %d %s, want 500", rec.Code, rec.Body.String())
		}
		if got := rig.st.DeploymentPolicy(); got != saved {
			t.Fatalf("policy after a PUT over a failed read = %+v, want %+v", got, saved)
		}
	})
	t.Run("branding PATCH", func(t *testing.T) {
		rig := newSettingReadFailureRig(t, store.SettingBranding)
		saved := store.Branding{ProductName: "Acme AI", ConsoleTitle: "Acme", LoginDescription: "welcome"}
		if err := rig.st.SetBranding(saved); err != nil {
			t.Fatal(err)
		}
		rig.fail.Store(true)
		rec := rig.call(http.MethodPatch, "/api/v1/branding", rig.admin, `{"console_title":"Acme 算力平台"}`)
		rig.fail.Store(false)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("PATCH over a failed read = %d %s, want 500", rec.Code, rec.Body.String())
		}
		if got := rig.st.Branding(); got != saved {
			t.Fatalf("branding after a PATCH over a failed read = %+v, want %+v", got, saved)
		}
	})
	t.Run("branding GET", func(t *testing.T) {
		rig := newSettingReadFailureRig(t, store.SettingBranding)
		if err := rig.st.SetBranding(store.Branding{ProductName: "Acme AI", ConsoleTitle: "Acme", LoginDescription: "welcome"}); err != nil {
			t.Fatal(err)
		}
		rig.fail.Store(true)
		rec := rig.call(http.MethodGet, "/api/v1/branding", "", "")
		rig.fail.Store(false)
		// Anyone reads this route: the answer is a code, never the
		// database's error text.
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), ErrorBrandingUnavailable) || strings.Contains(rec.Body.String(), "bad connection") {
			t.Fatalf("GET over a failed read = %d %s, want 503 %s without the cause", rec.Code, rec.Body.String(), ErrorBrandingUnavailable)
		}
		if rec := rig.call(http.MethodGet, "/api/v1/branding", "", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Acme AI") {
			t.Fatalf("GET once the read succeeds = %d %s", rec.Code, rec.Body.String())
		}
	})
}
