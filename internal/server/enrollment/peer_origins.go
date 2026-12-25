package enrollment

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	peerOriginsFileLimit = 128 << 10
	maxPeerOrigins       = 512
)

// PeerOrigin records one active cluster member's HTTPS enrollment origin and
// public-key fingerprint so a restarted member can refresh a stale local
// transport policy before replicated SQL is open.
type PeerOrigin struct {
	KeyFingerprint   string `json:"key_fingerprint"`
	EnrollmentOrigin string `json:"enrollment_origin"`
}

// PeerOriginsFile is the locally persisted cache of active peer enrollment
// origins bound to one cluster authority. Missing files are valid on upgrades
// from earlier releases.
type PeerOriginsFile struct {
	ClusterID     string       `json:"cluster_id"`
	CAFingerprint string       `json:"ca_fingerprint"`
	Peers         []PeerOrigin `json:"peers"`
}

// Equal reports whether two normalized peer origin files represent the exact
// same authority and peer list.
func (f PeerOriginsFile) Equal(other PeerOriginsFile) bool {
	return f.ClusterID == other.ClusterID &&
		f.CAFingerprint == other.CAFingerprint &&
		slices.Equal(f.Peers, other.Peers)
}

// NormalizePeerOrigins validates, deduplicates, and canonically sorts state.
func NormalizePeerOrigins(state PeerOriginsFile) (PeerOriginsFile, error) {
	if !validHexDigest(state.ClusterID, 32) || !validCatalogDigest(state.CAFingerprint) {
		return PeerOriginsFile{}, errors.New("peer origins require valid cluster identity and CA fingerprint")
	}
	if len(state.Peers) > maxPeerOrigins {
		return PeerOriginsFile{}, errors.New("peer origins exceed maximum count")
	}
	normalized := make([]PeerOrigin, 0, len(state.Peers))
	for _, peer := range state.Peers {
		if !validCatalogDigest(peer.KeyFingerprint) || !canonicalEnrollmentOrigin(peer.EnrollmentOrigin) {
			return PeerOriginsFile{}, errors.New("peer origin requires canonical HTTPS origin and member key fingerprint")
		}
		normalized = append(normalized, peer)
	}
	slices.SortFunc(normalized, func(a, b PeerOrigin) int {
		if c := strings.Compare(a.KeyFingerprint, b.KeyFingerprint); c != 0 {
			return c
		}
		return strings.Compare(a.EnrollmentOrigin, b.EnrollmentOrigin)
	})
	normalized = slices.Compact(normalized)
	return PeerOriginsFile{
		ClusterID:     state.ClusterID,
		CAFingerprint: state.CAFingerprint,
		Peers:         normalized,
	}, nil
}

// LoadPeerOrigins reads a locally persisted peer origins cache. When the file
// does not exist, it returns (zero, false, nil) so existing installations
// without the cache keep working without error.
func LoadPeerOrigins(path string) (PeerOriginsFile, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return PeerOriginsFile{}, false, nil
	}
	if err != nil {
		return PeerOriginsFile{}, false, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() <= 0 || info.Size() > peerOriginsFileLimit {
		return PeerOriginsFile{}, false, errors.New("peer origins file must be a private bounded regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return PeerOriginsFile{}, false, err
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil {
		return PeerOriginsFile{}, false, err
	}
	if !os.SameFile(info, actual) {
		return PeerOriginsFile{}, false, errors.New("peer origins file changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(f, peerOriginsFileLimit+1))
	if err != nil {
		return PeerOriginsFile{}, false, err
	}
	if len(data) > peerOriginsFileLimit {
		return PeerOriginsFile{}, false, errors.New("peer origins file exceeds size limit")
	}
	var parsed PeerOriginsFile
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&parsed); err != nil {
		return PeerOriginsFile{}, false, errors.New("invalid peer origins JSON")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return PeerOriginsFile{}, false, errors.New("trailing peer origins JSON")
	}
	if parsed.Peers == nil {
		return PeerOriginsFile{}, false, errors.New("peer origins require a non-null peers list")
	}
	normalized, err := NormalizePeerOrigins(parsed)
	if err != nil {
		return PeerOriginsFile{}, false, err
	}
	return normalized, true, nil
}

// SavePeerOrigins atomically persists state to path with owner-only
// permissions. When the on-disk file already matches the normalized content,
// no disk write or fsync is performed.
func SavePeerOrigins(path string, state PeerOriginsFile) error {
	normalized, err := NormalizePeerOrigins(state)
	if err != nil {
		return err
	}
	if existing, ok, err := LoadPeerOrigins(path); err == nil && ok && existing.Equal(normalized) {
		return nil
	}
	data, err := json.Marshal(normalized)
	if err != nil {
		return err
	}
	if len(data) > peerOriginsFileLimit {
		return errors.New("peer origins exceed size limit")
	}
	dir := filepath.Dir(path)
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("peer origins directory must be a plain directory")
	}
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("peer origins destination must be a regular file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".cluster-peer-origins-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	_, writeErr := tmp.Write(data)
	if err := errors.Join(writeErr, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func validHexDigest(value string, length int) bool {
	if len(value) != length {
		return false
	}
	for _, c := range value {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
