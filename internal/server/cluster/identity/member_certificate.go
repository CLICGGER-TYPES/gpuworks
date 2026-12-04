package identity

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// MemberLifetime is the lifetime of every member certificate the cluster
// authority issues: the seed's at initialization, a joining member's at
// enrollment and recovery, and every renewal (docs/adr/0119).
const MemberLifetime = MaxMemberLifetime

// MemberRenewalWindow is how long before its expiry a member renews its
// certificate. It is measured against MemberLifetime, not against the
// certificate's own lifetime, so a certificate issued with a shorter lifetime
// by an earlier build is renewed at the first check after an upgrade.
const MemberRenewalWindow = MemberLifetime / 3

// MemberRenewalDue reports whether a member holding certificate at now must
// renew it. An expired certificate is due as well; it can no longer
// authenticate the request, which the caller reports separately.
func MemberRenewalDue(certificate *x509.Certificate, now time.Time) bool {
	return certificate != nil && certificate.NotAfter.Sub(now) < MemberRenewalWindow
}

// IssueMemberCertificate issues a member certificate for MemberLifetime, the
// one lifetime every member certificate has. The caller's obligations are
// those of IssueMemberWithAdditionalHost.
func (a *Authority) IssueMemberCertificate(csrPEM []byte, admittedKey, address, additionalHost string, now time.Time) ([]byte, error) {
	return a.IssueMemberWithAdditionalHost(csrPEM, admittedKey, address, additionalHost, now, MemberLifetime)
}

// MemberCertificateOptions says where a member certificate is installed and
// how it is presented.
type MemberCertificateOptions struct {
	// Path is the file a renewed certificate is installed into. When set,
	// every handshake first rereads it if it changed since the last look, so
	// the next connection presents the renewed certificate without a restart.
	// Empty keeps the certificate until Replace.
	Path string
	// Chain presents the pinned authority after the member certificate, for
	// endpoints whose clients pin the authority from the handshake.
	Chain bool
}

// MemberCertificate is the certificate a member presents, with the private
// key it was issued for. The key never changes; the certificate may be
// replaced by a renewal of the same key. TLS configurations take it through
// callbacks, so a replacement reaches every configuration and its clones,
// while a handshake that already took the previous certificate completes with
// it. Safe for concurrent use.
type MemberCertificate struct {
	trust       *Trust
	keyPEM      []byte
	fingerprint string
	options     MemberCertificateOptions
	clock       func() time.Time

	mu       sync.Mutex
	stamp    memberCertificateStamp
	rejected error
	current  atomic.Pointer[presentedCertificate]
}

type presentedCertificate struct {
	pem         []byte
	leaf        *x509.Certificate
	certificate tls.Certificate
}

// memberCertificateStamp identifies one version of the installed file. An
// atomic installation replaces the file, which changes its inode.
type memberCertificateStamp struct {
	inode, size uint64
	modified    time.Time
}

// NewMemberCertificate validates certificatePEM against the pinned trust and
// keyPEM at now. With options.Path set, certificatePEM is the content the
// caller already read from that file.
func NewMemberCertificate(trust *Trust, certificatePEM, keyPEM []byte, now time.Time, options MemberCertificateOptions) (*MemberCertificate, error) {
	if trust == nil || trust.certificate == nil {
		return nil, errors.New("member certificate requires pinned cluster trust")
	}
	m := &MemberCertificate{trust: trust, keyPEM: bytes.Clone(keyPEM), options: options, clock: func() time.Time { return time.Now().UTC() }}
	presented, fingerprint, err := m.parse(certificatePEM, now)
	if err != nil {
		return nil, err
	}
	m.fingerprint = fingerprint
	// The file's current version counts as seen only when it holds what the
	// caller read; a renewal installed since is then taken on first use.
	if options.Path != "" {
		if stamp, err := statMemberCertificate(options.Path); err == nil {
			if data, err := readMemberCertificate(options.Path); err == nil && bytes.Equal(data, certificatePEM) {
				m.stamp = stamp
			}
		}
	}
	m.current.Store(presented)
	return m, nil
}

// KeyFingerprint is the admitted public-key identity this certificate binds.
func (m *MemberCertificate) KeyFingerprint() string { return m.fingerprint }

// KeyPEM is the private key, for requests that sign with it.
func (m *MemberCertificate) KeyPEM() []byte { return bytes.Clone(m.keyPEM) }

// Leaf is the certificate presented now. Callers must not modify it.
func (m *MemberCertificate) Leaf() *x509.Certificate {
	m.refresh()
	return m.current.Load().leaf
}

// PEM is the certificate presented now, without the authority.
func (m *MemberCertificate) PEM() []byte {
	m.refresh()
	return bytes.Clone(m.current.Load().pem)
}

// Certificate is the pair presented now, with its parsed leaf.
func (m *MemberCertificate) Certificate() tls.Certificate {
	m.refresh()
	return m.current.Load().certificate
}

// Rejected is why the last change of the installed file was not taken, or
// nil when the file presents what this member presents.
func (m *MemberCertificate) Rejected() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rejected
}

// GetCertificate serves tls.Config.GetCertificate. The returned pair is never
// modified afterwards, so a handshake in flight keeps what it took.
func (m *MemberCertificate) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	certificate := m.Certificate()
	return &certificate, nil
}

// GetClientCertificate serves tls.Config.GetClientCertificate.
func (m *MemberCertificate) GetClientCertificate(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
	certificate := m.Certificate()
	return &certificate, nil
}

// Replace installs a renewal of the same key in memory. The renewal must be
// valid at now, cover every host the current certificate names and expire no
// earlier than it; anything else leaves the current certificate presented.
func (m *MemberCertificate) Replace(certificatePEM []byte, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.replaceLocked(certificatePEM, now)
}

func (m *MemberCertificate) replaceLocked(certificatePEM []byte, now time.Time) error {
	current := m.current.Load()
	if bytes.Equal(current.pem, certificatePEM) {
		return nil
	}
	presented, fingerprint, err := m.parse(certificatePEM, now)
	if err != nil {
		return err
	}
	if fingerprint != m.fingerprint {
		return errors.New("renewed member certificate binds a different key")
	}
	if presented.leaf.NotAfter.Before(current.leaf.NotAfter) {
		return errors.New("renewed member certificate expires before the current one")
	}
	for _, host := range certificateHosts(current.leaf) {
		if presented.leaf.VerifyHostname(host) != nil {
			return errors.New("renewed member certificate drops host " + host)
		}
	}
	m.current.Store(presented)
	return nil
}

// refresh takes a changed installed file. A file that cannot be read or does
// not hold a valid renewal leaves the current certificate presented; Rejected
// says why until the file changes again.
func (m *MemberCertificate) refresh() {
	if m.options.Path == "" {
		return
	}
	stamp, err := statMemberCertificate(m.options.Path)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		m.rejected = err
		return
	}
	if stamp == m.stamp {
		return
	}
	data, err := readMemberCertificate(m.options.Path)
	if err == nil {
		err = m.replaceLocked(data, m.clock())
	}
	m.stamp, m.rejected = stamp, err
}

func (m *MemberCertificate) parse(certificatePEM []byte, now time.Time) (*presentedCertificate, string, error) {
	leaf, err := parseCertificate(certificatePEM)
	if err != nil {
		return nil, "", err
	}
	fingerprint, err := m.trust.VerifyMember(leaf, now)
	if err != nil {
		return nil, "", err
	}
	chain := bytes.Clone(certificatePEM)
	if m.options.Chain {
		chain = append(append(chain, '\n'), m.trust.CACertificatePEM()...)
	}
	pair, err := tls.X509KeyPair(chain, m.keyPEM)
	if err != nil {
		return nil, "", errors.New("member certificate and private key mismatch")
	}
	pair.Leaf = leaf
	return &presentedCertificate{pem: bytes.Clone(certificatePEM), leaf: leaf, certificate: pair}, fingerprint, nil
}

func (m *MemberCertificate) now() time.Time { return m.clock() }

// certificateHosts are the names a member certificate covers.
func certificateHosts(certificate *x509.Certificate) []string {
	hosts := slices.Clone(certificate.DNSNames)
	for _, ip := range certificate.IPAddresses {
		hosts = append(hosts, ip.String())
	}
	return hosts
}

// CertificateCoversHosts reports whether renewed covers every host current
// names, so peers dialing any of them still verify it.
func CertificateCoversHosts(current, renewed *x509.Certificate) bool {
	if current == nil || renewed == nil {
		return false
	}
	for _, host := range certificateHosts(current) {
		if renewed.VerifyHostname(host) != nil {
			return false
		}
	}
	return true
}

// ParseMemberCertificate decodes one member certificate PEM block.
func ParseMemberCertificate(certificatePEM []byte) (*x509.Certificate, error) {
	return parseCertificate(certificatePEM)
}

func statMemberCertificate(path string) (memberCertificateStamp, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return memberCertificateStamp{}, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() <= 0 || info.Size() > 64<<10 {
		return memberCertificateStamp{}, errors.New("member certificate must be a private regular file")
	}
	return memberCertificateStamp{inode: fileInode(info), size: uint64(info.Size()), modified: info.ModTime()}, nil
}

func readMemberCertificate(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, (64<<10)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > 64<<10 {
		return nil, errors.New("member certificate exceeds size limit")
	}
	return data, nil
}

// MemberTLSConfigs is TLSConfigs for a certificate that may be renewed while
// the configurations are in use: they present member's current certificate
// through callbacks and verify peers at member's clock.
func (t *Trust) MemberTLSConfigs(member *MemberCertificate, authorize PeerAuthorizer) (*tls.Config, *tls.Config, error) {
	if authorize == nil {
		return nil, nil, errors.New("member transport authorization policy is required")
	}
	if t == nil || member == nil || member.trust == nil || !bytes.Equal(member.trust.certificate.Raw, t.certificate.Raw) || member.trust.clusterID != t.clusterID {
		return nil, nil, errors.New("member certificate belongs to a different cluster authority")
	}
	verify := func(state tls.ConnectionState) error {
		if len(state.VerifiedChains) == 0 || len(state.PeerCertificates) == 0 {
			return errors.New("member TLS requires a verified certificate chain")
		}
		fingerprint, err := t.VerifyMember(state.PeerCertificates[0], member.now())
		if err != nil {
			return err
		}
		return authorize(fingerprint)
	}
	base := &tls.Config{
		MinVersion: tls.VersionTLS13, RootCAs: t.roots.Clone(),
		GetCertificate: member.GetCertificate, GetClientCertificate: member.GetClientCertificate,
		SessionTicketsDisabled: true, VerifyConnection: verify,
	}
	listen, dial := base.Clone(), base.Clone()
	listen.ClientAuth = tls.RequireAndVerifyClientCert
	listen.ClientCAs = t.roots.Clone()
	// The standard chain check and VerifyConnection read the same clock.
	listen.Time, dial.Time = member.now, member.now
	return listen, dial, nil
}
