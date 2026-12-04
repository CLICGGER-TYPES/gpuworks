package cluster

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
)

// transportIdentityFiles are what the transport marker binds: the cluster,
// its authority and the member key. The member certificate is not among
// them, so a renewal can replace it alone (docs/adr/0119).
var transportIdentityFiles = []string{"config.json", "ca.pem", "member.key"}

// legacyTransportMarkerFiles is the marker of a bundle written before
// renewal existed, which also bound the certificate. Such a marker is still
// accepted, and the first renewal rewrites it in the current form.
var legacyTransportMarkerFiles = []string{"config.json", "ca.pem", "member.pem", "member.key"}

var transportBundleFiles = legacyTransportMarkerFiles

func transportMarker(files map[string][]byte, names []string) []byte {
	hash := sha256.New()
	for _, name := range names {
		fmt.Fprintf(hash, "%d:", len(files[name]))
		_, _ = hash.Write(files[name])
	}
	return []byte(hex.EncodeToString(hash.Sum(nil)) + "\n")
}

// readTransportBundle reads the bundle's files and checks them against the
// durable marker, in either form.
func readTransportBundle(bundle string, marker []byte) (map[string][]byte, error) {
	decoded, err := hex.DecodeString(string(bytes.TrimSuffix(marker, []byte("\n"))))
	if err != nil || len(decoded) != sha256.Size {
		return nil, errors.New("invalid required transport marker")
	}
	files := make(map[string][]byte, len(transportBundleFiles))
	for _, name := range transportBundleFiles {
		data, err := transportRead(filepath.Join(bundle, name))
		if err != nil {
			return nil, err
		}
		files[name] = data
	}
	if !bytes.Equal(marker, transportMarker(files, transportIdentityFiles)) && !bytes.Equal(marker, transportMarker(files, legacyTransportMarkerFiles)) {
		return nil, errors.New("transport bundle does not match durable identity")
	}
	return files, nil
}

// InstallMemberCertificate installs a renewal of this member's certificate
// into the database's own copies: the transport bundle of an initialized
// seed, and the file the database process was started with. Each file is
// replaced whole, so a reader sees the old certificate or the new one. The
// caller holds the runtime lease of raftDir, as the running server does, and
// installs the enrollment copy itself after this returns.
func InstallMemberCertificate(raftDir string, certificatePEM []byte, now time.Time) error {
	if err := installTransportCertificate(raftDir, certificatePEM, now); err != nil {
		return fmt.Errorf("transport bundle: %w", err)
	}
	if err := installHelperCertificate(raftDir+".helper-tls", certificatePEM); err != nil {
		return fmt.Errorf("database process certificate: %w", err)
	}
	return nil
}

func installTransportCertificate(dir string, certificatePEM []byte, now time.Time) error {
	markerPath, bundle := filepath.Join(dir, ".transport-required"), filepath.Join(dir, ".transport")
	if _, err := os.Lstat(markerPath); errors.Is(err, os.ErrNotExist) {
		return nil // A joined member's database has no bundle of its own.
	} else if err != nil {
		return err
	}
	if err := transportDirectory(dir); err != nil {
		return err
	}
	if err := transportDirectory(bundle); err != nil {
		return err
	}
	marker, err := transportRead(markerPath)
	if err != nil {
		return err
	}
	files, err := readTransportBundle(bundle, marker)
	if err != nil {
		return err
	}
	var descriptor transportDescriptor
	decoder := json.NewDecoder(bytes.NewReader(files["config.json"]))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&descriptor); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("transport descriptor has trailing content")
	}
	trust, err := identity.NewTrust(files["ca.pem"], descriptor.ClusterID, descriptor.CAFingerprint, now)
	if err != nil {
		return err
	}
	renewed, err := identity.NewMemberCertificate(trust, certificatePEM, files["member.key"], now, identity.MemberCertificateOptions{})
	if err != nil {
		return err
	}
	host, _, err := net.SplitHostPort(descriptor.Address)
	if err != nil {
		return err
	}
	if err := renewed.Leaf().VerifyHostname(host); err != nil {
		return err
	}
	if bytes.Equal(files["member.pem"], certificatePEM) {
		return nil
	}
	// The marker first: in its current form it holds for the old
	// certificate and the new one, so a crash between the two replacements
	// leaves a bundle that opens.
	if current := transportMarker(files, transportIdentityFiles); !bytes.Equal(marker, current) {
		if err := replaceTransportFile(markerPath, current); err != nil {
			return err
		}
	}
	return replaceTransportFile(filepath.Join(bundle, "member.pem"), certificatePEM)
}

// installHelperCertificate replaces the certificate the database process was
// started with. A process that rereads it presents the renewal on its next
// handshake; one that does not presents it from its next start.
func installHelperCertificate(dir string, certificatePEM []byte) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("database process certificate directory must be a private directory")
	}
	key, err := transportRead(filepath.Join(dir, "key.pem"))
	if err != nil {
		return err
	}
	if _, err := tls.X509KeyPair(certificatePEM, key); err != nil {
		return errors.New("renewed certificate does not match the database process key")
	}
	return replaceTransportFile(filepath.Join(dir, "cert.pem"), certificatePEM)
}

// replaceTransportFile writes a complete private file beside path and renames
// it over path, then syncs the directory.
func replaceTransportFile(path string, data []byte) (resultErr error) {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".renewal-")
	if err != nil {
		return err
	}
	defer func() {
		if resultErr != nil {
			_ = os.Remove(temporary.Name())
		}
	}()
	if err := temporary.Chmod(0600); err != nil {
		return errors.Join(err, temporary.Close())
	}
	_, writeErr := temporary.Write(data)
	if err := errors.Join(writeErr, temporary.Sync(), temporary.Close()); err != nil {
		return err
	}
	if err := os.Rename(temporary.Name(), path); err != nil {
		return err
	}
	return transportSync(filepath.Dir(path))
}
