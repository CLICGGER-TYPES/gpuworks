package cluster

import (
	"strings"
	"testing"
)

func TestParseHelperVersion(t *testing.T) {
	t.Run("protocol only without capabilities", func(t *testing.T) {
		got, err := ParseHelperVersion([]byte(`{"protocol":1}` + "\n"))
		if err != nil {
			t.Fatalf("ParseHelperVersion: %v", err)
		}
		if got.Protocol != HelperProtocolVersion {
			t.Fatalf("protocol = %d, want %d", got.Protocol, HelperProtocolVersion)
		}
		if len(got.Capabilities) != 0 || got.HasCapability(HelperCapabilityRaftProgress) {
			t.Fatalf("capabilities = %v, want none", got.Capabilities)
		}
	})

	t.Run("advertised capabilities and forward-compatible extra fields", func(t *testing.T) {
		got, err := ParseHelperVersion([]byte(`{"protocol":1,"capabilities":["other","raft-progress"],"extra":true}`))
		if err != nil {
			t.Fatalf("ParseHelperVersion: %v", err)
		}
		if !got.HasCapability(HelperCapabilityRaftProgress) || !got.HasCapability("other") || got.HasCapability("missing") {
			t.Fatalf("capabilities = %v", got.Capabilities)
		}
	})

	for name, tc := range map[string]struct {
		raw  string
		want string
	}{
		"missing protocol": {`{}`, "did not report a protocol version"},
		"wrong protocol":   {`{"protocol":2,"capabilities":["raft-progress"]}`, "speaks protocol version 2"},
		"malformed json":   {`not-json`, "parse dqlite helper version"},
		"empty":            {``, "parse dqlite helper version"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseHelperVersion([]byte(tc.raw)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ParseHelperVersion(%q) err = %v, want %q", tc.raw, err, tc.want)
			}
		})
	}
}
