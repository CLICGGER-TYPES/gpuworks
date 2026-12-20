//go:build linux && dqlite

package app

import (
	"errors"
	"net"
	"os"
	"path/filepath"

	"gpuworks.ai/gpuworks/internal/server/serverconfig"
)

// resolveStatusHTTPAddr discovers the local HTTP address to probe for business
// readiness when ObserveClusterStatus is called without an explicit --http-addr.
// It prefers a loopback address derived from cfg.Listen, cfg.ConfigPath, or the
// installation's server.yaml beside cfg.DataDir. When none can be resolved, it
// returns an empty address and a short reason naming what could not be read.
func resolveStatusHTTPAddr(cfg Config) (string, string) {
	if !cfg.Listen.Empty() {
		if addr := statusProbeAddr(cfg.Listen); addr != "" {
			return addr, ""
		}
		return "", "configured listen addresses are empty"
	}
	if cfg.ConfigPath != "" {
		return statusHTTPAddrFromFile(cfg.ConfigPath, "", false)
	}
	if cfg.DataDir == "" {
		return "", "data directory is not set"
	}
	absDataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		absDataDir = filepath.Clean(cfg.DataDir)
	}
	installDir := filepath.Dir(absDataDir)
	for _, candidate := range []string{
		serverconfig.Path(installDir),
		filepath.Join(installDir, "server-config", serverconfig.FileName),
	} {
		_, statErr := os.Stat(candidate)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		return statusHTTPAddrFromFile(candidate, absDataDir, true)
	}
	return "", "server.yaml not found beside data directory"
}

func statusHTTPAddrFromFile(path, expectedDataDir string, checkDataDir bool) (string, string) {
	file, err := serverconfig.Load(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", "server.yaml not found"
		}
		return "", "server.yaml could not be read"
	}
	if checkDataDir && file.DataDir != "" {
		installDir := filepath.Dir(expectedDataDir)
		cfgDataDir := file.DataDir
		if !filepath.IsAbs(cfgDataDir) {
			cfgDataDir = filepath.Join(installDir, cfgDataDir)
		}
		if !sameStatusPath(cfgDataDir, expectedDataDir) {
			return "", "server.yaml data_dir does not match"
		}
	}
	if file.Listen.Empty() {
		return "", "server.yaml records no listen address"
	}
	addr := statusProbeAddr(file.Listen)
	if addr == "" {
		return "", "server.yaml records no usable listen address"
	}
	return addr, ""
}

func sameStatusPath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if ca == cb {
		return true
	}
	ra, errA := filepath.EvalSymlinks(ca)
	rb, errB := filepath.EvalSymlinks(cb)
	return errA == nil && errB == nil && ra == rb
}

// statusProbeAddr picks the local HTTP address for readyz probes from l,
// preferring a loopback address on a console port (serverconfig.Bindings
// guarantees 127.0.0.1 is bound or covered by a wildcard on every port).
func statusProbeAddr(l serverconfig.Listen) string {
	bindings := serverconfig.Bindings(l)
	if len(bindings) == 0 {
		return ""
	}
	consolePorts := map[string]bool{}
	for _, addr := range l.Of(serverconfig.FunctionConsole) {
		if _, port, err := serverconfig.SplitAddr(addr); err == nil {
			consolePorts[port] = true
		}
	}
	loopbackOf := func(b serverconfig.Binding) (string, string, bool) {
		ip, port, err := serverconfig.SplitAddr(b.Addr)
		if err != nil || (!ip.IsUnspecified() && !serverconfig.ServesEverything(ip)) {
			return "", "", false
		}
		if ip.To4() == nil {
			return net.JoinHostPort("::1", port), port, true
		}
		return net.JoinHostPort("127.0.0.1", port), port, true
	}
	for _, b := range bindings {
		if addr, port, ok := loopbackOf(b); ok && consolePorts[port] {
			return addr
		}
	}
	for _, b := range bindings {
		if addr, _, ok := loopbackOf(b); ok {
			return addr
		}
	}
	for _, b := range bindings {
		if b.Serves(serverconfig.FunctionConsole) {
			return b.Addr
		}
	}
	return bindings[0].Addr
}
