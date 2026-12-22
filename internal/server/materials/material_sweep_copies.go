//go:build linux && dqlite

package materials

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
)

// The same cleanup goes through this member's canonical copies
// (material-replicas/, ADR 0148 decisions 1 and 4). The copies it keeps are
// exactly: (a) the keys of the wanted set; (b) the published manifests of
// members that are not revoked; (c) their non-secret trust-root entries; (d)
// a manifest received by push in transit and its non-secret trust-root
// entries. A copy whose key a derivation of this process wanted, or that
// this process wrote or took for a majority write, is a data candidate,
// with the consumer files' grace and limit. Any other copy is removed at the
// next cleanup, after this member's index row of it: a copy of another
// member's master key or identity left by an earlier version, an
// interrupted push's, and this member's own trust roots no publication
// lists yet, which its pass writes again. The holder routes open only after
// the first cleanup.

// CopiesDirectory is the canonical copies' directory under the data
// directory.
const CopiesDirectory = "material-replicas"

// CopySweep is what the cleanup of the canonical copies needs
// besides the wanted set: the holder routes' state, the cluster and this
// member.
type CopySweep struct {
	holders   *Holders
	clusterID string
	self      uint64
}

// PublicationSource is the publications a cleanup reads: the admitted
// sources', whose files it keeps, and every source's, from which it learns
// the secrets a revoked member listed. Both are required: a source without
// the second would leave a revoked member's private key in place.
type PublicationSource interface {
	AdmittedMaterialManifests(ctx context.Context, clusterID string) ([]materialmodel.MaterialManifestRecord, error)
	ClusterMaterialManifests(ctx context.Context, clusterID string) ([]materialmodel.MaterialManifestRecord, error)
}

// copiesKept answers which canonical copies the cleanup keeps whatever the
// wanted set says: (b), (c) and (d). The publications are read once, here:
// they end the transits they supersede and replace the recent manifests,
// so a superseded manifest is served until here and kept no longer (ADR
// 0148 decision 1); the transits are read at each call, so a push taken
// since is kept too. Revoked sources' manifests are never served or kept,
// but their secret entries are recorded so a shared digest with a data row
// never keeps or serves a revoked member's secret (GWKS-1107).
func (h *Holders) copiesKept(ctx context.Context, st PublicationSource, clusterID, replicas string) (func(digest string, now time.Time) bool, error) {
	pointers, err := st.AdmittedMaterialManifests(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	allPointers, err := st.ClusterMaterialManifests(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	type pointerKey struct {
		member int64
		key    string
		digest string
	}
	admitted := make(map[pointerKey]bool, len(pointers))
	for _, p := range pointers {
		admitted[pointerKey{member: p.SourceMemberID, key: p.SourceKey, digest: p.Digest}] = true
	}
	revokedSecrets := map[string]bool{}
	for _, p := range allPointers {
		if admitted[pointerKey{member: p.SourceMemberID, key: p.SourceKey, digest: p.Digest}] {
			continue
		}
		for _, digest := range manifestSecrets(clusterID, replicas, p) {
			revokedSecrets[digest] = true
		}
	}
	h.recordKnownSecrets(revokedSecrets)
	h.observePointers(pointers)
	h.cleanedUp(pointers, time.Now())
	published := h.listedBy(clusterID, replicas, pointers)
	return func(digest string, now time.Time) bool {
		if published.served[digest] {
			return true
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.inTransitLocked(digest, now)
	}, nil
}

// heldSince answers whether a push held digest for a majority write after
// since.
func (h *Holders) heldSince(digest string, since time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	hold, ok := h.held[digest]
	return ok && hold.at.After(since)
}

// keptCopy answers whether this process wrote or took digest for a
// majority write and its cleanup has not removed it since.
func (h *Holders) keptCopy(digest string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.kept[digest]
}

// keepKeptCopies forgets the kept digests that still does not name: copies
// that are gone or were removed.
func (h *Holders) keepKeptCopies(still map[string]bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for digest := range h.kept {
		if !still[digest] {
			delete(h.kept, digest)
		}
	}
}

// materialCopyCandidates lists the canonical copies under data that keep
// does not keep, by path relative to data: a data candidate when known says
// so, otherwise one removed at once. Stages and names that are not a digest
// under its own prefix are not candidates. When keptByTrustRoot is provided,
// a copy kept only via the wanted set (not as a published or in-transit
// non-secret trust root) is still inspected for raw PEM private key blocks:
// if it holds a PEM private key, onSecret records its digest and it is
// emitted as a non-data candidate to be purged at once (GWKS-1107).
func materialCopyCandidates(data *os.Root, keep, known, keptByTrustRoot func(digest string) bool, onSecret func(digest string)) ([]materialsync.Candidate, error) {
	prefixes, err := fsReadDir(data, CopiesDirectory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var candidates []materialsync.Candidate
	for _, prefix := range prefixes {
		if !prefix.IsDir() {
			continue
		}
		dir := path.Join(CopiesDirectory, prefix.Name())
		entries, err := fsReadDir(data, dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			digest := entry.Name()
			if !entry.Type().IsRegular() || !ValidDigest(digest) || digest[:2] != prefix.Name() {
				continue
			}
			relPath := path.Join(dir, digest)
			isSecretPEM := false
			if keep(digest) {
				if keptByTrustRoot != nil && keptByTrustRoot(digest) {
					continue
				}
				if !isPEMPrivateKeyFile(data, relPath) {
					continue
				}
				isSecretPEM = true
				if onSecret != nil {
					onSecret(digest)
				}
			} else if isPEMPrivateKeyFile(data, relPath) {
				isSecretPEM = true
				if onSecret != nil {
					onSecret(digest)
				}
			}
			info, err := entry.Info()
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			candidates = append(candidates, materialsync.Candidate{Path: relPath, ModTime: info.ModTime(), Data: !isSecretPEM && known(digest)})
		}
	}
	return candidates, nil
}

// materialCopyDigest answers the digest of a canonical copy's candidate
// path, false for a consumer file.
func materialCopyDigest(name string) (string, bool) {
	dir, digest := path.Split(name)
	if path.Dir(path.Clean(dir)) != CopiesDirectory || !ValidDigest(digest) {
		return "", false
	}
	return digest, true
}

// keep answers the canonical copies the cleanup keeps this time, from the
// wanted set and the holder routes' state, plus trustRootKeep for copies kept
// specifically as published or in-transit non-secret trust roots.
func (s *CopySweep) keep(ctx context.Context, st PublicationSource, dataDir string, wanted Wanted) (keepAll, keepTrustRoot func(digest string, now time.Time) bool, err error) {
	kept, err := s.holders.copiesKept(ctx, st, s.clusterID, filepath.Join(dataDir, CopiesDirectory))
	if err != nil {
		return nil, nil, err
	}
	keys := make(map[string]bool, len(wanted.Items))
	for _, item := range wanted.Items {
		keys[item.Key] = true
	}
	return func(digest string, now time.Time) bool {
		return keys[digest] || kept(digest, now)
	}, kept, nil
}
