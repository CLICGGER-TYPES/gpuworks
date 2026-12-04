package proxyproto

import (
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
)

// Sources are the entries whose connections must begin with a header: the
// addresses TCP-mode entries connect from. A connection from anywhere else
// must not begin with one.
type Sources struct {
	prefixes []netip.Prefix
}

var (
	loopback4    = netip.MustParsePrefix("127.0.0.0/8")
	loopback6    = netip.MustParseAddr("::1")
	unspecified4 = netip.IPv4Unspecified()
	unspecified6 = netip.IPv6Unspecified()
	mapped4      = netip.MustParsePrefix("::ffff:0:0/96")
)

// ParseSources parses entries, each an IP address or a CIDR. An entry that
// covers a loopback or unspecified address, or every address, is refused:
// this host's own commands reach the server over loopback without a header,
// and a list that took in everyone would let anyone name any client.
func ParseSources(entries []string) (Sources, error) {
	var s Sources
	for _, raw := range entries {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		prefix, err := parseEntry(raw)
		if err != nil {
			return Sources{}, err
		}
		if !slices.Contains(s.prefixes, prefix) {
			s.prefixes = append(s.prefixes, prefix)
		}
	}
	return s, nil
}

func parseEntry(raw string) (netip.Prefix, error) {
	var prefix netip.Prefix
	if addr, err := netip.ParseAddr(raw); err == nil {
		if addr.Zone() != "" {
			return netip.Prefix{}, fmt.Errorf("%q names an interface zone", raw)
		}
		prefix = netip.PrefixFrom(addr, addr.BitLen())
	} else if prefix, err = netip.ParsePrefix(raw); err != nil {
		return netip.Prefix{}, fmt.Errorf("%q is neither an IP address nor a CIDR", raw)
	}
	addr := prefix.Addr()
	if addr.Is4In6() && prefix.Bits() >= 96 {
		prefix = netip.PrefixFrom(addr.Unmap(), prefix.Bits()-96)
	}
	prefix = prefix.Masked()
	switch {
	case prefix.Bits() == 0:
		return netip.Prefix{}, fmt.Errorf("%q covers every address", raw)
	case prefix.Overlaps(loopback4) || prefix.Contains(loopback6):
		return netip.Prefix{}, fmt.Errorf("%q covers a loopback address", raw)
	case prefix.Contains(unspecified4) || prefix.Contains(unspecified6):
		return netip.Prefix{}, fmt.Errorf("%q covers the unspecified address", raw)
	case prefix.Addr().Is6() && prefix.Overlaps(mapped4):
		// A peer's IPv4-mapped address is compared as IPv4, so this part
		// of the prefix could never match.
		return netip.Prefix{}, fmt.Errorf("%q covers IPv4-mapped addresses without being one; write the IPv4 addresses instead", raw)
	}
	return prefix, nil
}

// Empty reports a list that names no entry.
func (s Sources) Empty() bool { return len(s.prefixes) == 0 }

// Contains reports whether addr, a socket's peer, is a listed entry.
func (s Sources) Contains(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok {
		return false
	}
	ip, ok := netip.AddrFromSlice(tcp.IP)
	if !ok {
		return false
	}
	ip = ip.Unmap()
	for _, p := range s.prefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}
