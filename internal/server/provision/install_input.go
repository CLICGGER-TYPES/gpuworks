package provision

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The rules for what a caller gives an install, shared by the manual
// enrollment, the SSH install, a cloud provider's install and the change of a
// node's recorded server address. They read and write nothing, so a caller
// asks them before it creates a node. Every refusal is a product error and
// means the request itself is wrong.

// InstallServerURL is the server address an install records for the agent
// to dial: none for an agent the server dials (server_dial), which never
// contacts the server, whatever the caller sent; otherwise the caller's,
// required and validated (NormalizeInstallServerURL).
func InstallServerURL(raw, connectMode string) (string, error) {
	if connectMode == "server_dial" {
		return "", nil
	}
	return NormalizeInstallServerURL(raw)
}

// NormalizeInstallServerURL validates and canonicalizes the control-plane base
// URL before it is persisted or embedded in a shell command. Query strings,
// fragments, and userinfo are not meaningful for the bootstrap endpoint and
// make accidental command/URL composition harder to reason about.
func NormalizeInstallServerURL(raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return "", messages.NewProductError(messages.ErrorServerURLRequired, "server_url is required: the address the agent dials", nil)
	}
	invalid := func(reason string) error {
		return messages.NewProductError(messages.ErrorServerURLInvalid, "server_url "+reason, map[string]any{"url": raw})
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", invalid("must be an absolute http(s) URL")
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return "", invalid("must use http:// or https://")
	}
	if u.User != nil {
		return "", invalid("must not contain userinfo")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", invalid("must not contain a query or fragment")
	}
	return raw, nil
}

// CheckServerDialListen rejects a listen address a server_dial agent cannot
// listen on before anything is created for it.
func CheckServerDialListen(listen string) error {
	if ValidServerDialListen(listen) {
		return nil
	}
	return messages.NewProductError(messages.ErrorServerDialListenInvalid, fmt.Sprintf("invalid server_dial_listen %q: use host:port or :port", listen), map[string]any{"address": listen})
}

// CheckCloudInstallDir accepts the install directory of a cloud install: an
// absolute path other than /, or "" for the default. Some providers hand it
// to install.sh on the instance, where nobody expands "~" for the server to
// record where the agent went.
func CheckCloudInstallDir(dir string) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil
	}
	if strings.HasPrefix(dir, "/") && strings.TrimRight(dir, "/") != "" && !strings.ContainsAny(dir, "\x00\n\r") {
		return nil
	}
	return messages.NewProductError(messages.ErrorInstallDirInvalid, fmt.Sprintf("invalid install_dir %q: use an absolute path other than /", dir), map[string]any{"dir": dir})
}

// InstallDirRefusal is the stable error for an install the
// installer stopped because a directory above the install directory is closed
// to the dedicated runtime user ({dir}: that directory, {mode}, {install_dir},
// {fix}: the command that opens it); false for any other error.
// Its text is the check's own, with the repair.
func InstallDirRefusal(err error) (error, bool) {
	var blocked *InstallDirUntraversableError
	if !errors.As(err, &blocked) {
		return nil, false
	}
	return messages.WrapProductError(messages.ErrorNodeInstallDirUntraversable, blocked.Error(),
		map[string]any{"dir": blocked.Ancestor, "mode": blocked.Mode, "install_dir": blocked.InstallDir, "fix": blocked.FixCommand()}, err), true
}
