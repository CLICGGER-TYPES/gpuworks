package outbound

import (
	"context"
	"errors"
	"net/netip"
	"testing"
)

func TestPrivateRepositoryDNS(t *testing.T) {
	const host = "hub.corp"
	tr := TransportWithRoute(func() (Route, error) { t.Fatal("consulted proxy"); return Route{}, nil }, func() []string { return []string{host} })
	var answers []netip.Addr
	tr.policy.lookup = func(context.Context, string, string) ([]netip.Addr, error) { return answers, nil }
	isolated := tr.PrivateOnly()
	if isolated.Proxy != nil || tr.Proxy == nil {
		t.Fatal("incorrect proxy isolation")
	}
	for _, ip := range []string{"10.11.12.13", "fd00::123", "127.0.0.1"} {
		answers = []netip.Addr{netip.MustParseAddr(ip)}
		if _, err := isolated.policy.addresses(t.Context(), host); err != nil {
			t.Fatal(err)
		}
	}
	for _, ip := range []string{"1.1.1.1", "::ffff:8.8.8.8", "2606:4700:4700::1111", "169.254.169.254"} {
		answers = []netip.Addr{netip.MustParseAddr("10.1.2.3"), netip.MustParseAddr(ip)}
		if _, err := isolated.policy.addresses(t.Context(), host); !errors.Is(err, ErrTargetDenied) {
			t.Fatalf("allowed mixed DNS with %s", ip)
		}
	}
	if _, err := isolated.policy.addresses(t.Context(), "10.0.1.2"); !errors.Is(err, ErrTargetNeedsAllow) {
		t.Fatal("bypassed private host policy")
	}
}
