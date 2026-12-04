//go:build linux && dqlite

package cluster

import (
	"crypto/tls"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
)

// A dialing configuration names its own certificate either through its
// callback or through a fixed list; one that names none is an error, never
// a panic.
func TestOwnMemberCertificateReadsEitherForm(t *testing.T) {
	f := newConfiguredFixture(t)
	trust, err := identity.NewTrust(f.ca, f.id, f.pin, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	fixed, _, err := trust.TLSConfigs(f.cert, f.key, time.Now().UTC(), func(string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	member, err := identity.NewMemberCertificate(trust, f.cert, f.key, time.Now().UTC(), identity.MemberCertificateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, callback, err := trust.MemberTLSConfigs(member, func(string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	for name, config := range map[string]*tls.Config{"fixed": fixed, "callback": callback} {
		own, err := ownMemberCertificate(config)
		if err != nil || !own.Equal(member.Leaf()) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, err := ownMemberCertificate(&tls.Config{}); err == nil {
		t.Fatal("a configuration without a certificate named one")
	}
}
