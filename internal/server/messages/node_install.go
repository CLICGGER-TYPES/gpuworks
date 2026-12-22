package messages

// Codes that refuse what a caller gives a node's install, or the server
// address recorded for its agent.
const (
	// ErrorServerURLRequired: the agent dials the server and no address was
	// given for it.
	ErrorServerURLRequired = "SERVER_URL_REQUIRED"
	// ErrorServerURLInvalid: the address ({url}) is not an absolute http(s)
	// URL without userinfo, query or fragment.
	ErrorServerURLInvalid = "SERVER_URL_INVALID"
	// ErrorServerDialListenInvalid: an agent the server dials cannot listen
	// on this address ({address}).
	ErrorServerDialListenInvalid = "SERVER_DIAL_LISTEN_INVALID"
	// ErrorInstallDirInvalid: a cloud install's directory ({dir}) is not an
	// absolute path other than /.
	ErrorInstallDirInvalid = "INSTALL_DIR_INVALID"
	// ErrorNodeInstallDirUntraversable: a directory ({dir}, {mode}) above the
	// install directory ({install_dir}) is closed to the dedicated runtime
	// user; {fix} is the command that opens it.
	ErrorNodeInstallDirUntraversable = "NODE_INSTALL_DIR_UNTRAVERSABLE"
)
