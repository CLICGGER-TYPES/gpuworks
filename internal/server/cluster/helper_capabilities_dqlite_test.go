//go:build linux && dqlite

package cluster

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
)

// helperAllowMissingCapabilitiesEnv names a comma-separated list of helper
// capabilities that tests may skip when the configured gpuworks-dqlite binary
// does not advertise them in its "version" JSON reply. Unset (the default), a
// test that requires an unadvertised capability fails regardless of
// GPUWORKS_TEST_STRICT, matching requirePatchedDqliteClient.
const helperAllowMissingCapabilitiesEnv = "GPUWORKS_DQLITE_ALLOW_MISSING_CAPABILITIES"

var knownHelperCapabilities = map[string]struct{}{
	HelperCapabilityRaftProgress: {},
}

type helperVersionCacheKey struct {
	path    string
	size    int64
	modTime int64
}

type helperVersionCacheEntry struct {
	version HelperVersion
	err     error
}

var helperVersionCache = struct {
	mu      sync.Mutex
	entries map[helperVersionCacheKey]helperVersionCacheEntry
}{
	entries: make(map[helperVersionCacheKey]helperVersionCacheEntry),
}

// allowedMissingHelperCapabilities parses helperAllowMissingCapabilitiesEnv
// and rejects unknown or empty capability names so typos fail loudly.
func allowedMissingHelperCapabilities() (map[string]bool, error) {
	raw := strings.TrimSpace(os.Getenv(helperAllowMissingCapabilitiesEnv))
	if raw == "" {
		return nil, nil
	}
	allowed := make(map[string]bool)
	for _, token := range strings.Split(raw, ",") {
		name := strings.TrimSpace(token)
		if name == "" {
			return nil, fmt.Errorf("%s=%q contains an empty capability name", helperAllowMissingCapabilitiesEnv, raw)
		}
		if _, ok := knownHelperCapabilities[name]; !ok {
			return nil, fmt.Errorf("%s=%q: unknown capability %q", helperAllowMissingCapabilitiesEnv, raw, name)
		}
		allowed[name] = true
	}
	return allowed, nil
}

// probeConfiguredHelperVersion runs "gpuworks-dqlite version" for the helper
// resolved by helperBinary and caches the result per binary identity (path,
// size, mtime) so repeated tests against the same real binary probe once
// while fakeHelper scripts in tests always probe freshly.
func probeConfiguredHelperVersion(ctx context.Context) (string, HelperVersion, error) {
	path, err := helperBinary()
	if err != nil {
		return "", HelperVersion{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return path, HelperVersion{}, err
	}
	key := helperVersionCacheKey{
		path:    path,
		size:    info.Size(),
		modTime: info.ModTime().UnixNano(),
	}
	helperVersionCache.mu.Lock()
	cached, ok := helperVersionCache.entries[key]
	helperVersionCache.mu.Unlock()
	if ok {
		return path, cached.version, cached.err
	}
	version, err := probeHelperVersion(ctx)
	if err == nil || ctx.Err() == nil {
		helperVersionCache.mu.Lock()
		helperVersionCache.entries[key] = helperVersionCacheEntry{version: version, err: err}
		helperVersionCache.mu.Unlock()
	}
	return path, version, err
}

func formatAdvertisedCapabilities(caps []string) string {
	if len(caps) == 0 {
		return "none"
	}
	return strings.Join(caps, ", ")
}

type capabilityVerdict int

const (
	capabilityPresent capabilityVerdict = iota
	capabilitySkip
	capabilityFail
)

func evaluateHelperCapability(path string, version HelperVersion, capability string, allowed map[string]bool) (capabilityVerdict, string) {
	if version.HasCapability(capability) {
		return capabilityPresent, ""
	}
	advertised := formatAdvertisedCapabilities(version.Capabilities)
	if allowed[capability] {
		return capabilitySkip, fmt.Sprintf(
			"needs a dqlite helper with capability %q (helper %s, protocol %d, advertised: %s); %s allows skipping it",
			capability, path, version.Protocol, advertised, helperAllowMissingCapabilitiesEnv,
		)
	}
	return capabilityFail, fmt.Sprintf(
		"dqlite helper %s (protocol %d) does not advertise capability %q (advertised: %s); update the helper binary or set %s=%s to skip tests that require it",
		path, version.Protocol, capability, advertised, helperAllowMissingCapabilitiesEnv, capability,
	)
}

// requireHelperCapability fails a test that requires capability when the
// configured database process does not advertise it in "version", whatever
// GPUWORKS_TEST_STRICT says, unless GPUWORKS_DQLITE_ALLOW_MISSING_CAPABILITIES
// explicitly names capability; then the test skips with a reason.
func requireHelperCapability(t testing.TB, capability string) {
	t.Helper()
	requireDatabaseHelper(t)
	allowed, err := allowedMissingHelperCapabilities()
	if err != nil {
		t.Fatal(err)
	}
	path, version, err := probeConfiguredHelperVersion(t.Context())
	if err != nil {
		t.Fatalf("dqlite helper capability probe (%s): %v", path, err)
	}
	verdict, message := evaluateHelperCapability(path, version, capability, allowed)
	switch verdict {
	case capabilityPresent:
		return
	case capabilitySkip:
		t.Skip(message)
	default:
		t.Fatal(message)
	}
}

func TestHelperCapabilityProbeParsesVersionReply(t *testing.T) {
	t.Run("legacy version reply without capabilities", func(t *testing.T) {
		fakeHelper(t, `[ "$1" = version ] || exit 9; echo '{"protocol":1}'`)
		_, version, err := probeConfiguredHelperVersion(t.Context())
		if err != nil {
			t.Fatalf("probeConfiguredHelperVersion: %v", err)
		}
		if version.Protocol != HelperProtocolVersion || version.HasCapability(HelperCapabilityRaftProgress) {
			t.Fatalf("version = %+v", version)
		}
	})

	t.Run("version reply advertising raft-progress", func(t *testing.T) {
		fakeHelper(t, `[ "$1" = version ] || exit 9; echo '{"protocol":1,"capabilities":["raft-progress"]}'`)
		_, version, err := probeConfiguredHelperVersion(t.Context())
		if err != nil {
			t.Fatalf("probeConfiguredHelperVersion: %v", err)
		}
		if version.Protocol != HelperProtocolVersion || !version.HasCapability(HelperCapabilityRaftProgress) {
			t.Fatalf("version = %+v", version)
		}
	})

	t.Run("wrong protocol fails probe", func(t *testing.T) {
		fakeHelper(t, `[ "$1" = version ] || exit 9; echo '{"protocol":2,"capabilities":["raft-progress"]}'`)
		if _, _, err := probeConfiguredHelperVersion(t.Context()); err == nil || !strings.Contains(err.Error(), "speaks protocol version 2") {
			t.Fatalf("err = %v, want protocol mismatch", err)
		}
	})

	t.Run("malformed json fails probe", func(t *testing.T) {
		fakeHelper(t, `[ "$1" = version ] || exit 9; echo 'not-json'`)
		if _, _, err := probeConfiguredHelperVersion(t.Context()); err == nil || !strings.Contains(err.Error(), "parse dqlite helper version") {
			t.Fatalf("err = %v, want parse error", err)
		}
	})

	t.Run("canceled context does not poison probe cache", func(t *testing.T) {
		fakeHelper(t, `[ "$1" = version ] || exit 9; echo '{"protocol":1,"capabilities":["raft-progress"]}'`)
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if _, _, err := probeConfiguredHelperVersion(canceled); err == nil {
			t.Fatal("expected error with canceled context")
		}
		_, version, err := probeConfiguredHelperVersion(t.Context())
		if err != nil || !version.HasCapability(HelperCapabilityRaftProgress) {
			t.Fatalf("subsequent probe after cancellation = %+v, err=%v; cache was poisoned", version, err)
		}
	})

	t.Run("requireHelperCapability passes when advertised", func(t *testing.T) {
		fakeHelper(t, `[ "$1" = version ] || exit 9; echo '{"protocol":1,"capabilities":["raft-progress"]}'`)
		requireHelperCapability(t, HelperCapabilityRaftProgress)
	})
}

func TestAllowedMissingHelperCapabilitiesValidation(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		t.Setenv(helperAllowMissingCapabilitiesEnv, "")
		got, err := allowedMissingHelperCapabilities()
		if err != nil || len(got) != 0 {
			t.Fatalf("got=%v err=%v", got, err)
		}
	})
	t.Run("valid capability with spaces", func(t *testing.T) {
		t.Setenv(helperAllowMissingCapabilitiesEnv, " raft-progress ")
		got, err := allowedMissingHelperCapabilities()
		if err != nil || !got[HelperCapabilityRaftProgress] {
			t.Fatalf("got=%v err=%v", got, err)
		}
	})
	t.Run("unknown capability rejected", func(t *testing.T) {
		t.Setenv(helperAllowMissingCapabilitiesEnv, "raft_progress")
		if _, err := allowedMissingHelperCapabilities(); err == nil || !strings.Contains(err.Error(), "unknown capability") {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("empty token rejected", func(t *testing.T) {
		t.Setenv(helperAllowMissingCapabilitiesEnv, "raft-progress,")
		if _, err := allowedMissingHelperCapabilities(); err == nil || !strings.Contains(err.Error(), "empty capability name") {
			t.Fatalf("err=%v", err)
		}
	})
}

func TestEvaluateHelperCapabilityGate(t *testing.T) {
	legacy := HelperVersion{Protocol: HelperProtocolVersion}
	capable := HelperVersion{Protocol: HelperProtocolVersion, Capabilities: []string{HelperCapabilityRaftProgress}}

	if verdict, msg := evaluateHelperCapability("/bin/helper", capable, HelperCapabilityRaftProgress, nil); verdict != capabilityPresent || msg != "" {
		t.Fatalf("capable helper: verdict=%v msg=%q", verdict, msg)
	}
	if verdict, msg := evaluateHelperCapability("/bin/helper", legacy, HelperCapabilityRaftProgress, nil); verdict != capabilityFail ||
		!strings.Contains(msg, HelperCapabilityRaftProgress) || !strings.Contains(msg, helperAllowMissingCapabilitiesEnv) {
		t.Fatalf("legacy helper without opt-out: verdict=%v msg=%q", verdict, msg)
	}
	if verdict, msg := evaluateHelperCapability("/bin/helper", legacy, HelperCapabilityRaftProgress, map[string]bool{HelperCapabilityRaftProgress: true}); verdict != capabilitySkip ||
		!strings.Contains(msg, HelperCapabilityRaftProgress) || !strings.Contains(msg, helperAllowMissingCapabilitiesEnv) {
		t.Fatalf("legacy helper with opt-out: verdict=%v msg=%q", verdict, msg)
	}
	if verdict, _ := evaluateHelperCapability("/bin/helper", legacy, HelperCapabilityRaftProgress, map[string]bool{"other": true}); verdict != capabilityFail {
		t.Fatalf("legacy helper with unrelated opt-out: verdict=%v, want fail", verdict)
	}
}
