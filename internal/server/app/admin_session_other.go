//go:build !linux || !dqlite

package app

import (
	"context"
	"os"
	"runtime"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// LocalAdminSessionTTL is the fixed, non-renewable lifetime of a session
// issued by `gpuworks admin-session` (ADR 0109 decision 19).
const LocalAdminSessionTTL = 15 * time.Minute

// LocalAdminSessionResult is the credential returned by `gpuworks admin-session`.
type LocalAdminSessionResult struct {
	Token      string    `json:"token"`
	CookieName string    `json:"cookie_name"`
	User       string    `json:"user"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// RequestLocalAdminSession refuses on builds without the control-plane cluster
// runtime (ADR 0109 decision 19).
func RequestLocalAdminSession(_ context.Context, _, _, _ string) (LocalAdminSessionResult, error) {
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		return LocalAdminSessionResult{}, messages.NewProductError(messages.ErrorAdminSessionRootRequired, "gpuworks admin-session must be run as root on the member host", nil)
	}
	return LocalAdminSessionResult{}, messages.NewProductError(messages.ErrorAdminSessionNotAMember, "this build has no control-plane cluster runtime; use gpuworks reset-password on a standalone server", nil)
}
