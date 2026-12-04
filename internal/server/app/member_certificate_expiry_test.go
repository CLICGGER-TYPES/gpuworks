//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
)

// A member started after its certificate ran out is told how to recover, as
// the running member's renewer tells it.
func TestAMemberStartedAfterItsCertificateExpiredIsToldToRejoin(t *testing.T) {
	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	c := newRenewalCluster(t)
	joined := c.join(t, "127.0.0.1:9923", "127.0.0.1:9923", time.Hour)
	c.installEnrollment(t, joined)
	csr, err := identity.NewMemberCSR(joined.member.KeyPEM())
	if err != nil {
		t.Fatal(err)
	}
	// Issued at the authority's first minute for one minute: already over.
	expired, err := c.authority.IssueMember(csr, joined.member.KeyFingerprint(), "127.0.0.1:9923", c.now.Add(-4*time.Minute), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := replaceEnrollmentFile(filepath.Join(joined.dataDir, enrollmentDirectory, "server.pem"), expired); err != nil {
		t.Fatal(err)
	}
	_, err = readEnrollmentBundle(joined.dataDir, false)
	if !errors.Is(err, errMemberCertificateExpired) || !strings.Contains(err.Error(), "re-join this member with a new invitation") {
		t.Fatalf("err = %v", err)
	}
}

// An observation of the database process that brings no answer keeps the
// last one, so the reported expiry stays the earlier certificate's.
func TestAnUnansweredObservationKeepsTheDatabaseProcessExpiry(t *testing.T) {
	c := newRenewalCluster(t)
	member := c.join(t, "127.0.0.1:9924", "127.0.0.1:9924", identity.MemberLifetime)
	clock := c.now
	var log bytes.Buffer
	renewer := c.renewer(t, member, &clock, &log)
	earlier := leafOf(t, c, member, 30*24*time.Hour)
	renewer.database = earlier
	// This store has no database process: every observation is unanswered.
	renewer.observeDatabase(t.Context(), member.leaf())
	if !renewer.expiresAt().Equal(earlier.NotAfter) {
		t.Fatalf("expiry %s after an unanswered observation, want %s", renewer.expiresAt(), earlier.NotAfter)
	}
}

func leafOf(t *testing.T, c *renewalCluster, member *enrollmentBundle, lifetime time.Duration) *x509.Certificate {
	t.Helper()
	certificate, _, _ := c.issue(t, member.member.KeyPEM(), "127.0.0.1:9924", lifetime)
	leaf, err := identity.ParseMemberCertificate(certificate)
	if err != nil {
		t.Fatal(err)
	}
	return leaf
}

// A certificate that already ends with the authority is not renewed: a
// renewal could only reissue the same end.
func TestACertificateEndingWithItsAuthorityIsNotRenewedAgain(t *testing.T) {
	c := newRenewalCluster(t)
	// An authority with a hundred days left, and a member certificate that
	// the authority's end cuts short.
	start := time.Now().UTC().AddDate(-10, 0, 100)
	ca, caKey, err := identity.NewAuthority(c.clusterID, start)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := identity.CertificateFingerprint(ca)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	authority, err := identity.LoadAuthority(ca, caKey, c.clusterID, pin, now)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := identity.NewTrust(ca, c.clusterID, pin, now)
	if err != nil {
		t.Fatal(err)
	}
	key, err := identity.NewMemberKey()
	if err != nil {
		t.Fatal(err)
	}
	csr, err := identity.NewMemberCSR(key)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, err := identity.CSRKeyFingerprint(csr)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := authority.IssueMemberCertificate(csr, fingerprint, "127.0.0.1:9925", "", now)
	if err != nil {
		t.Fatal(err)
	}
	member, err := identity.NewMemberCertificate(trust, certificate, key, now, identity.MemberCertificateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !member.Leaf().NotAfter.Equal(trust.AuthorityNotAfter()) || !identity.MemberRenewalDue(member.Leaf(), now) {
		t.Fatal("the fixture's certificate does not end with its authority inside the window")
	}
	bundle := &enrollmentBundle{info: EnrollmentInfo{ClusterID: c.clusterID, CAFingerprint: pin}, dataDir: t.TempDir(), trust: trust, member: member}
	var log bytes.Buffer
	renewer := newMemberCertificateRenewer(bundle, c.store, Config{DataDir: bundle.dataDir}, slog.New(slog.NewTextHandler(&log, nil)))
	renewer.now = func() time.Time { return now }
	renewer.issuer = func(context.Context) (string, string, error) {
		t.Error("a certificate ending with its authority asked for a renewal")
		return "", "", errors.New("not asked")
	}
	wait, err := renewer.check(t.Context())
	if err != nil || wait != certificateRenewalCheckInterval || !strings.Contains(log.String(), "limited by the cluster authority's expiry") {
		t.Fatalf("wait %s err %v log %s", wait, err, log.String())
	}
}
