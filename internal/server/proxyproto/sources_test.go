package proxyproto

import (
	"net"
	"strings"
	"testing"
)

func TestParseSourcesRefusesWhatWouldLetAnyoneNameAClient(t *testing.T) {
	for _, tc := range []struct {
		entry, err string
	}{
		{"127.0.0.1", "loopback"},
		{"127.0.0.0/8", "loopback"},
		{"126.0.0.0/7", "loopback"},
		{"::1", "loopback"},
		{"::1/128", "loopback"},
		{"::ffff:127.0.0.1", "loopback"},
		{"0.0.0.0", "unspecified"},
		{"0.0.0.0/8", "unspecified"},
		{"::", "unspecified"},
		{"::/1", "loopback"},
		{"0.0.0.0/0", "every address"},
		{"::/0", "every address"},
		{"fe80::1%eth0", "zone"},
		{"::ffff:0:0/95", "IPv4-mapped"},
		{"::ff00:0:0/88", "IPv4-mapped"},
		{"haproxy.example", "neither an IP address nor a CIDR"},
		{"192.0.2.1/33", "neither an IP address nor a CIDR"},
	} {
		if _, err := ParseSources([]string{"192.0.2.10", tc.entry}); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("ParseSources(%q) = %v, want an error with %q", tc.entry, err, tc.err)
		}
	}
}

func TestSourcesContainTheListedEntries(t *testing.T) {
	s, err := ParseSources([]string{" 192.0.2.10 ", "198.51.100.0/24", "", "2001:db8::/64", "::ffff:203.0.113.5"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Empty() {
		t.Fatal("a list with entries is empty")
	}
	for addr, want := range map[string]bool{
		"192.0.2.10":          true,
		"192.0.2.11":          false,
		"198.51.100.200":      true,
		"::ffff:198.51.100.7": true, // an IPv4 peer on a dual-stack socket
		"2001:db8::7":         true,
		"2001:db8:1::7":       false,
		"203.0.113.5":         true,
		"127.0.0.1":           false,
	} {
		if got := s.Contains(&net.TCPAddr{IP: net.ParseIP(addr), Port: 40000}); got != want {
			t.Errorf("Contains(%s) = %t, want %t", addr, got, want)
		}
	}
	if s.Contains(&net.UnixAddr{Name: "/run/x.sock", Net: "unix"}) {
		t.Error("a unix peer is listed")
	}
	if again, err := ParseSources([]string{"192.0.2.10", "192.0.2.10/32", "::ffff:192.0.2.10"}); err != nil || len(again.prefixes) != 1 {
		t.Errorf("one entry written three ways = %v, %v", again.prefixes, err)
	}
	if empty, err := ParseSources(nil); err != nil || !empty.Empty() {
		t.Errorf("ParseSources(nil) = %+v, %v", empty, err)
	}
}
