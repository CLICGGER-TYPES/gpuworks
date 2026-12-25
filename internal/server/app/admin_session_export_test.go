//go:build linux && dqlite

package app

import (
	"os"
	"testing"
)

// AllowCurrentUIDForAdminSessionTest lets a dqlite integration test running
// without root exercise the real admin-session Unix socket and SO_PEERCRED
// verification against the current process UID.
func AllowCurrentUIDForAdminSessionTest(t *testing.T) {
	t.Helper()
	origRoot := adminSessionRootCheck
	origPeer := adminSessionPeerAllowed
	uid := uint32(os.Geteuid())
	adminSessionRootCheck = func() bool { return true }
	adminSessionPeerAllowed = func(peer uint32) bool { return peer == uid }
	t.Cleanup(func() {
		adminSessionRootCheck = origRoot
		adminSessionPeerAllowed = origPeer
	})
}
