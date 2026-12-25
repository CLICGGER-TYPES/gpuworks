package messages

// Installation root-ownership check and migration codes (ADR 0067).
// These describe the trust boundary between root-executed commands and the
// unprivileged service account for Linux systemd installations.
const (
	// CheckInstallDirRootOwned: {dir} and its ancestor directory chain are
	// owned by root and not writable by the service account.
	CheckInstallDirRootOwned = "INSTALL_DIR_ROOT_OWNED"
	// CheckInstallDirOwnershipMigrated: legacy service-writable install
	// directory {dir} (uid {from_uid}, mode {from_mode}) was migrated to
	// root-owned mode {to_mode}.
	CheckInstallDirOwnershipMigrated = "INSTALL_DIR_OWNERSHIP_MIGRATED"
	// CheckInstallDirUntrusted: {dir} or an ancestor ({path}) failed the
	// root-ownership trust check ({reason}).
	CheckInstallDirUntrusted = "INSTALL_DIR_UNTRUSTED"
	// CheckInstallBinaryRootOwned: {path} is a root-owned 0755 regular file
	// with a single link.
	CheckInstallBinaryRootOwned = "INSTALL_BINARY_ROOT_OWNED"
	// CheckInstallBinaryOwnershipMigrated: legacy writable binary {path}
	// (uid {from_uid}, mode {from_mode}) was replaced via a new root-owned
	// 0755 inode.
	CheckInstallBinaryOwnershipMigrated = "INSTALL_BINARY_OWNERSHIP_MIGRATED"
	// CheckInstallBinaryUntrusted: {path} failed the root-executable trust
	// check ({reason}) and was not executed as root.
	CheckInstallBinaryUntrusted = "INSTALL_BINARY_UNTRUSTED"
	// CheckInstallConfigIsolated: server.yaml in {dir} is isolated at
	// {target} behind a root-owned compatibility alias.
	CheckInstallConfigIsolated = "INSTALL_CONFIG_ISOLATED"
	// CheckInstallLayoutNeedsPrivilege: {dir} still has legacy service-writable
	// ownership and requires root/sudo (for example `sudo {binary} upgrade`)
	// to migrate.
	CheckInstallLayoutNeedsPrivilege = "INSTALL_LAYOUT_NEEDS_PRIVILEGE"
)

// InstallLayoutTrustCodeParams maps each root-owned install layout check code
// to the interpolation parameter names its client text must display.
func InstallLayoutTrustCodeParams() map[string][]string {
	return map[string][]string{
		CheckInstallDirRootOwned:            {"dir"},
		CheckInstallDirOwnershipMigrated:    {"dir", "from_uid", "from_mode", "to_mode"},
		CheckInstallDirUntrusted:            {"dir", "path", "reason"},
		CheckInstallBinaryRootOwned:         {"path"},
		CheckInstallBinaryOwnershipMigrated: {"path", "from_uid", "from_mode"},
		CheckInstallBinaryUntrusted:         {"path", "reason"},
		CheckInstallConfigIsolated:          {"dir", "target"},
		CheckInstallLayoutNeedsPrivilege:    {"dir", "binary"},
	}
}
