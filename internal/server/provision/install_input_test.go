package provision

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// wantRefusal checks a refusal's code, text and params.
func wantRefusal(t *testing.T, name string, err error, code, text string, params map[string]any) {
	t.Helper()
	var product *messages.ProductError
	if !errors.As(err, &product) {
		t.Errorf("%s: error = %v, want a product error", name, err)
		return
	}
	if product.Code() != code || product.Error() != text || !reflect.DeepEqual(product.Params(), params) {
		t.Errorf("%s: %s %q %v, want %s %q %v", name, product.Code(), product.Error(), product.Params(), code, text, params)
	}
}

func TestNormalizeInstallServerURLAccepts(t *testing.T) {
	for raw, want := range map[string]string{
		"https://control.example":            "https://control.example",
		" http://10.0.0.1:8800/ ":            "http://10.0.0.1:8800",
		"https://control.example/gpuworks//": "https://control.example/gpuworks",
		"HTTPS://Control.example":            "HTTPS://Control.example",
		"http://[fd00::1]:8800":              "http://[fd00::1]:8800",
	} {
		if got, err := NormalizeInstallServerURL(raw); err != nil || got != want {
			t.Errorf("%q = %q, %v; want %q", raw, got, err, want)
		}
	}
}

// The first rule an address breaks names it, and the params carry the
// address without its surrounding space and trailing slash.
func TestNormalizeInstallServerURLRefusals(t *testing.T) {
	for _, raw := range []string{"", " \t", " // "} {
		got, err := NormalizeInstallServerURL(raw)
		if got != "" {
			t.Errorf("%q: refused with the address %q", raw, got)
		}
		wantRefusal(t, raw, err, "SERVER_URL_REQUIRED", "server_url is required: the address the agent dials", nil)
	}
	const (
		absolute = "server_url must be an absolute http(s) URL"
		scheme   = "server_url must use http:// or https://"
		userinfo = "server_url must not contain userinfo"
		query    = "server_url must not contain a query or fragment"
	)
	for _, tc := range []struct{ raw, url, text string }{
		{"control.example", "control.example", absolute},
		{"10.0.0.1:8800", "10.0.0.1:8800", absolute},
		{"http://", "http:", absolute},
		{"//control.example", "//control.example", absolute},
		{"https://control.example/%zz", "https://control.example/%zz", absolute},
		{" ftp://control.example/ ", "ftp://control.example", scheme},
		{"ftp://admin@control.example?x=1", "ftp://admin@control.example?x=1", scheme},
		{"https://admin@control.example?x=1", "https://admin@control.example?x=1", userinfo},
		{"https://control.example?x=1", "https://control.example?x=1", query},
		{"https://control.example/#top", "https://control.example/#top", query},
	} {
		got, err := NormalizeInstallServerURL(tc.raw)
		if got != "" {
			t.Errorf("%q: refused with the address %q", tc.raw, got)
		}
		wantRefusal(t, tc.raw, err, "SERVER_URL_INVALID", tc.text, map[string]any{"url": tc.url})
	}
}

// Only an agent the server dials goes without an address, and only the exact
// mode name says so.
func TestInstallServerURL(t *testing.T) {
	for _, raw := range []string{"", "ftp://control.example", "https://control.example"} {
		if got, err := InstallServerURL(raw, "server_dial"); got != "" || err != nil {
			t.Errorf("server_dial %q = %q, %v; want none", raw, got, err)
		}
	}
	for _, mode := range []string{"", "agent_dial", " server_dial"} {
		if got, err := InstallServerURL("https://control.example/", mode); err != nil || got != "https://control.example" {
			t.Errorf("%q = %q, %v", mode, got, err)
		}
		_, err := InstallServerURL("", mode)
		wantRefusal(t, "mode "+mode, err, "SERVER_URL_REQUIRED", "server_url is required: the address the agent dials", nil)
	}
}

func TestCheckServerDialListen(t *testing.T) {
	for _, listen := range []string{"", " ", ":19090", "0.0.0.0:1", "[::]:65535", "6006"} {
		if err := CheckServerDialListen(listen); err != nil {
			t.Errorf("%q: %v", listen, err)
		}
	}
	for _, listen := range []string{"host-only", " host-only ", ":0", "0.0.0.0:65536", ":http"} {
		wantRefusal(t, listen, CheckServerDialListen(listen), "SERVER_DIAL_LISTEN_INVALID",
			fmt.Sprintf("invalid server_dial_listen %q: use host:port or :port", listen), map[string]any{"address": listen})
	}
}

func TestCheckCloudInstallDir(t *testing.T) {
	for _, dir := range []string{"", "  ", "/data", " /data/gpuworks/ "} {
		if err := CheckCloudInstallDir(dir); err != nil {
			t.Errorf("%q: %v", dir, err)
		}
	}
	for raw, dir := range map[string]string{
		"gpuworks": "gpuworks", " ~/gpuworks ": "~/gpuworks", "/": "/", "//": "//",
		"/data/a\nb": "/data/a\nb", "/data/a\rb": "/data/a\rb", "/data/a\x00b": "/data/a\x00b",
	} {
		wantRefusal(t, raw, CheckCloudInstallDir(raw), "INSTALL_DIR_INVALID",
			fmt.Sprintf("invalid install_dir %q: use an absolute path other than /", dir), map[string]any{"dir": dir})
	}
}

func TestInstallDirRefusal(t *testing.T) {
	for _, err := range []error{nil, errors.New("ssh: handshake failed"), ErrInstallDirUntraversable} {
		if refusal, ok := InstallDirRefusal(err); ok || refusal != nil {
			t.Errorf("%v = %v, %v; want no refusal", err, refusal, ok)
		}
	}
	blocked := &InstallDirUntraversableError{InstallDir: "/home/a b/gpuworks", Ancestor: "/home/a b", Mode: "700", Detail: "closed"}
	cause := fmt.Errorf("provider: %w", blocked)
	refusal, ok := InstallDirRefusal(cause)
	if !ok {
		t.Fatal("a wrapped untraversable directory is not a refusal")
	}
	// The text is the check's own, without what wrapped it; the cause stays.
	wantRefusal(t, "untraversable", refusal, "NODE_INSTALL_DIR_UNTRAVERSABLE",
		"the dedicated runtime user cannot reach the install directory: install directory path access: closed",
		map[string]any{"dir": "/home/a b", "mode": "700", "install_dir": "/home/a b/gpuworks", "fix": "chmod o+x " + shellQuote("/home/a b")})
	if !errors.Is(refusal, cause) || !errors.Is(refusal, ErrInstallDirUntraversable) {
		t.Errorf("the refusal lost its cause: %v", errors.Unwrap(refusal))
	}
}
