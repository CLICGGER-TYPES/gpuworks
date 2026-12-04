package cluster

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
)

// renewal issues a new certificate for the fixture's key at address.
func (f configuredFixture) renewal(t *testing.T, address string, lifetime time.Duration) []byte {
	t.Helper()
	authority, err := identity.LoadAuthority(f.ca, f.caKey, f.id, f.pin, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	csr, err := identity.NewMemberCSR(f.key)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, err := identity.CSRKeyFingerprint(csr)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := authority.IssueMember(csr, fingerprint, address, time.Now().UTC(), lifetime)
	if err != nil {
		t.Fatal(err)
	}
	return certificate
}

// opensAs checks that the bundle passes the configured database's own
// validation and presents certificate; the canceled context stops it before
// any database process starts.
func opensAs(t *testing.T, f configuredFixture, certificate []byte) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := OpenConfiguredDatabase(ctx, f.dir, "test.db"); !errors.Is(err, context.Canceled) {
		t.Fatalf("bundle does not open: %v", err)
	}
	installed, err := os.ReadFile(filepath.Join(f.dir, ".transport", "member.pem"))
	if err != nil || !bytes.Equal(installed, certificate) {
		t.Fatalf("bundle presents another certificate: %v", err)
	}
}

func preparedWithRaftIdentity(t *testing.T) configuredFixture {
	t.Helper()
	f := newConfiguredFixture(t)
	if err := f.prepare(); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"info.yaml": "ID: 1\nAddress: " + f.address + "\n", "cluster.yaml": "- ID: 1\n  Address: " + f.address + "\n"} {
		if err := os.WriteFile(filepath.Join(f.dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func TestARenewedCertificateReplacesOnlyTheCertificateOfTheTransportBundle(t *testing.T) {
	f := preparedWithRaftIdentity(t)
	marker := filepath.Join(f.dir, ".transport-required")
	before, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	helper := f.dir + ".helper-tls"
	if err := os.Mkdir(helper, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{"cert.pem": f.cert, "key.pem": f.key} {
		if err := os.WriteFile(filepath.Join(helper, name), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	renewed := f.renewal(t, f.address, identity.MemberLifetime)
	if err := InstallMemberCertificate(f.dir, renewed, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	opensAs(t, f, renewed)
	if after, err := os.ReadFile(marker); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("a renewal changed the identity marker: %v", err)
	}
	if installed, err := os.ReadFile(filepath.Join(helper, "cert.pem")); err != nil || !bytes.Equal(installed, renewed) {
		t.Fatalf("the database process certificate was not replaced: %v", err)
	}
	for _, dir := range []string{filepath.Join(f.dir, ".transport"), helper} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".renewal-") {
				t.Fatalf("installation left %s in %s", entry.Name(), dir)
			}
			if info, err := entry.Info(); err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("%s is not private: %v", entry.Name(), err)
			}
		}
	}
	// Installing the same renewal again changes nothing.
	if err := InstallMemberCertificate(f.dir, renewed, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	opensAs(t, f, renewed)
	// Preparing the same transport again, from the renewed certificate the
	// member's other files now hold, is still the same intent.
	f.cert = renewed
	if err := f.prepare(); err != nil {
		t.Fatalf("retry with the renewed certificate: %v", err)
	}
}

func TestABundleWrittenBeforeRenewalExistedIsRenewedAndKeepsOpening(t *testing.T) {
	f := preparedWithRaftIdentity(t)
	marker := filepath.Join(f.dir, ".transport-required")
	files := map[string][]byte{"member.pem": f.cert, "member.key": f.key, "ca.pem": f.ca}
	config, err := os.ReadFile(filepath.Join(f.dir, ".transport", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	files["config.json"] = config
	legacy := transportMarker(files, legacyTransportMarkerFiles)
	if err := os.WriteFile(marker, legacy, 0600); err != nil {
		t.Fatal(err)
	}
	opensAs(t, f, f.cert)
	if err := f.prepare(); err != nil {
		t.Fatalf("an earlier marker is not the same intent: %v", err)
	}
	renewed := f.renewal(t, f.address, identity.MemberLifetime)
	if err := InstallMemberCertificate(f.dir, renewed, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	opensAs(t, f, renewed)
	if current, err := os.ReadFile(marker); err != nil || bytes.Equal(current, legacy) || !bytes.Equal(current, transportMarker(files, transportIdentityFiles)) {
		t.Fatalf("the marker was not rewritten in the current form: %v", err)
	}
}

func TestAnInterruptedRenewalLeavesABundleThatOpens(t *testing.T) {
	f := preparedWithRaftIdentity(t)
	marker := filepath.Join(f.dir, ".transport-required")
	files := map[string][]byte{"member.pem": f.cert, "member.key": f.key, "ca.pem": f.ca}
	config, err := os.ReadFile(filepath.Join(f.dir, ".transport", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	files["config.json"] = config
	if err := os.WriteFile(marker, transportMarker(files, legacyTransportMarkerFiles), 0600); err != nil {
		t.Fatal(err)
	}
	// The marker was rewritten and the certificate not yet replaced.
	if err := replaceTransportFile(marker, transportMarker(files, transportIdentityFiles)); err != nil {
		t.Fatal(err)
	}
	opensAs(t, f, f.cert)
	// A temporary file a crash left behind is ignored and does not count.
	if err := os.WriteFile(filepath.Join(f.dir, ".transport", ".renewal-123"), []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	opensAs(t, f, f.cert)
}

func TestARenewalThatDoesNotFitTheBundleIsRefused(t *testing.T) {
	f := preparedWithRaftIdentity(t)
	other := newConfiguredFixture(t)
	stranger := f
	key, err := identity.NewMemberKey()
	if err != nil {
		t.Fatal(err)
	}
	stranger.key = key
	for name, certificate := range map[string][]byte{
		"another host":      f.renewal(t, "127.0.0.2:19877", identity.MemberLifetime),
		"another key":       stranger.renewal(t, f.address, identity.MemberLifetime),
		"another authority": other.renewal(t, f.address, identity.MemberLifetime),
		"not a certificate": []byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"),
	} {
		t.Run(name, func(t *testing.T) {
			if err := InstallMemberCertificate(f.dir, certificate, time.Now().UTC()); err == nil {
				t.Fatal("installed")
			}
			opensAs(t, f, f.cert)
		})
	}
	expired := time.Now().UTC().Add(2 * time.Hour)
	if err := InstallMemberCertificate(f.dir, f.renewal(t, f.address, time.Hour), expired); err == nil {
		t.Fatal("a certificate that is not valid at installation was installed")
	}
	helper := f.dir + ".helper-tls"
	if err := os.Mkdir(helper, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(helper, "key.pem"), other.key, 0600); err != nil {
		t.Fatal(err)
	}
	if err := InstallMemberCertificate(f.dir, f.renewal(t, f.address, identity.MemberLifetime), time.Now().UTC()); err == nil || !strings.Contains(err.Error(), "database process") {
		t.Fatalf("a certificate for another key was installed for the database process: %v", err)
	}
}

func TestAJoinedMemberWithoutABundleInstallsOnlyTheDatabaseProcessCertificate(t *testing.T) {
	f := newConfiguredFixture(t)
	if err := InstallMemberCertificate(f.dir, f.cert, time.Now().UTC()); err != nil {
		t.Fatalf("nothing to install: %v", err)
	}
	helper := f.dir + ".helper-tls"
	if err := os.Mkdir(helper, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(helper, "key.pem"), f.key, 0600); err != nil {
		t.Fatal(err)
	}
	renewed := f.renewal(t, f.address, identity.MemberLifetime)
	if err := InstallMemberCertificate(f.dir, renewed, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if installed, err := os.ReadFile(filepath.Join(helper, "cert.pem")); err != nil || !bytes.Equal(installed, renewed) {
		t.Fatalf("database process certificate: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(f.dir, ".transport")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a joined member gained a transport bundle: %v", err)
	}
}
