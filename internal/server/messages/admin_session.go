package messages

// Codes returned by the local `gpuworks admin-session` command and its
// member-local Unix socket (ADR 0109 decision 19).
const (
	// ErrorAdminSessionRootRequired: `gpuworks admin-session` must be run as
	// root on the member host.
	ErrorAdminSessionRootRequired = "ADMIN_SESSION_ROOT_REQUIRED"
	// ErrorAdminSessionNotAMember: the target data directory has no cluster
	// member identity (or this build has no control-plane cluster runtime).
	ErrorAdminSessionNotAMember = "ADMIN_SESSION_NOT_A_MEMBER"
	// ErrorAdminSessionServerNotRunning: the member server's local
	// admin-session socket does not exist or refuses connections.
	ErrorAdminSessionServerNotRunning = "ADMIN_SESSION_SERVER_NOT_RUNNING"
	// ErrorAdminSessionUserRefused: the requested account cannot receive a
	// local admin session; params carry reason (not_found, not_admin,
	// disabled, locked).
	ErrorAdminSessionUserRefused = "ADMIN_SESSION_USER_REFUSED"
)

// Values of the reason parameter on ErrorAdminSessionUserRefused.
const (
	AdminSessionUserNotFound = "not_found"
	AdminSessionUserNotAdmin = "not_admin"
	AdminSessionUserDisabled = "disabled"
	AdminSessionUserLocked   = "locked"
)
