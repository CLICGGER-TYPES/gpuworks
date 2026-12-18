//go:build linux && dqlite

package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	// maxLocalSecretInspectBytes bounds hashing a member's own secret files on
	// disk (keys, certificates, cluster enrollment configs).
	maxLocalSecretInspectBytes = 1 << 20
	// maxPEMPrivateKeyInspectBytes bounds inspecting a canonical copy for raw
	// PEM private key blocks when no parseable manifest labels it.
	maxPEMPrivateKeyInspectBytes = 64 << 10
)

// recordKnownSecrets remembers digests identified as peer-private secrets
// (from revoked members' manifests, local secret files, peer-private index
// rows, or PEM private key copies). Unlike h.recent and h.manifests, these
// survive cleanup cycles so read and push routes continue to refuse them even
// after the revoked member's manifest copy has been removed (ADR 0148
// decisions 1 and 4).
func (h *materialHolders) recordKnownSecrets(digests map[string]bool) {
	if h == nil || len(digests) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.knownSecrets == nil {
		h.knownSecrets = map[string]bool{}
	}
	for digest := range digests {
		if validMaterialDigest(digest) {
			h.knownSecrets[digest] = true
		}
	}
}

// secretLocked answers whether digest is a known secret, or the master key or
// a member identity listed by a recent publication this member holds a parse
// of or by a manifest in transit.
func (h *materialHolders) secretLocked(digest string, now time.Time) bool {
	if h.knownSecrets[digest] {
		return true
	}
	for _, seen := range h.recent {
		for _, pointer := range seen {
			if slices.Contains(h.manifests[pointer.Digest].secrets, digest) {
				return true
			}
		}
	}
	for sender, transit := range h.transit {
		if h.transitEndedLocked(sender, transit, now) {
			continue
		}
		if transit.secrets[digest] {
			return true
		}
	}
	return false
}

// secretDigests answers the master key and member identity digests known to
// this holder from revoked/local/legacy secret discovery, recent publications
// and manifests in transit.
func (h *materialHolders) secretDigests(now time.Time) map[string]bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	secret := make(map[string]bool, len(h.knownSecrets))
	for digest := range h.knownSecrets {
		secret[digest] = true
	}
	for _, seen := range h.recent {
		for _, pointer := range seen {
			for _, digest := range h.manifests[pointer.Digest].secrets {
				secret[digest] = true
			}
		}
	}
	for sender, transit := range h.transit {
		if h.transitEndedLocked(sender, transit, now) {
			continue
		}
		for digest := range transit.secrets {
			secret[digest] = true
		}
	}
	return secret
}

// manifestSecrets reads pointer's manifest copy on disk (supporting both
// current and earlier manifest versions) and returns only the secret digests
// it lists. Used for revoked or non-admitted sources without adding their
// manifests or entries to served/recent sets.
func manifestSecrets(clusterID, replicas string, pointer store.MaterialManifestRecord) []string {
	if !validMaterialDigest(pointer.Digest) || pointer.Bytes <= 0 || pointer.Bytes > maxMaterialManifestBytes {
		return nil
	}
	copyPath := filepath.Join(replicas, pointer.Digest[:2], pointer.Digest)
	info, err := os.Lstat(copyPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() != pointer.Bytes {
		return nil
	}
	raw, err := os.ReadFile(copyPath)
	if err != nil || int64(len(raw)) != pointer.Bytes {
		return nil
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != pointer.Digest {
		return nil
	}
	manifest, err := parseMaterialManifest(raw, store.ClusterIdentity{ClusterID: clusterID}, uint64(pointer.SourceMemberID), pointer.SourceKey)
	if errors.Is(err, errMaterialManifestVersion) {
		manifest, err = earlierMaterialManifest(raw, clusterID, uint64(pointer.SourceMemberID), pointer.SourceKey)
	}
	if err != nil {
		return nil
	}
	return manifestDigestsOf(manifest).secrets
}

// isSecretRegisteredRelPath reports whether rel (slash path relative to a
// member's data directory) is classified by memberdata as a secret material
// class (master-secret or member-identity), excluding derived trust roots.
func isSecretRegisteredRelPath(rel string) bool {
	p, ok := memberdata.Lookup(rel)
	return ok && p.Kind == memberdata.KindMaterial && memberdata.Secret(p.Class)
}

// isPeerPrivateMaterialPath reports whether a stored replica path (absolute or
// relative) sits under a secret material path/namespace registered in
// memberdata (master.key, cluster-enrollment/, gpuworks.db.join/member.key,
// gpuworks.db.join/materials/, gpuworks.db.dqlite/.transport/, etc.).
func isPeerPrivateMaterialPath(rawPath string) bool {
	slashed := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(rawPath)), "/")
	if slashed == "" || slashed == "." {
		return false
	}
	for candidate := slashed; candidate != ""; {
		if isSecretRegisteredRelPath(candidate) {
			return true
		}
		_, rest, ok := strings.Cut(candidate, "/")
		if !ok {
			break
		}
		candidate = rest
	}
	return false
}

// localSecretDigests hashes the member's own secret material files under data
// (master-secret and member-identity classes, skipping derived trust roots).
// These digests identify shared secrets (master.key, ca.key) and this member's
// own identity even when no parseable manifest is present on disk.
func localSecretDigests(data *os.Root) (map[string]bool, error) {
	secrets := map[string]bool{}
	seenDirs := map[string]bool{}
	hashRel := func(rel string) error {
		if !isSecretRegisteredRelPath(rel) {
			return nil
		}
		info, err := data.Lstat(rel)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxLocalSecretInspectBytes {
			return nil
		}
		f, err := data.Open(rel)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer f.Close()
		h := sha256.New()
		if _, err := io.Copy(h, io.LimitReader(f, maxLocalSecretInspectBytes+1)); err != nil {
			return err
		}
		secrets[hex.EncodeToString(h.Sum(nil))] = true
		return nil
	}
	for _, class := range []MaterialClass{MaterialMasterSecret, MaterialMemberIdentity} {
		for _, reg := range memberdata.ClassPaths(class) {
			if !reg.Dir() {
				if err := hashRel(reg.Name); err != nil {
					return nil, err
				}
				continue
			}
			dir := strings.TrimSuffix(reg.Name, "/")
			if seenDirs[dir] {
				continue
			}
			seenDirs[dir] = true
			if _, err := data.Lstat(dir); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return nil, err
			}
			if err := fs.WalkDir(data.FS(), dir, func(p string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					if errors.Is(walkErr, os.ErrNotExist) {
						return nil
					}
					return walkErr
				}
				if d.IsDir() || !d.Type().IsRegular() {
					return nil
				}
				return hashRel(p)
			}); err != nil {
				return nil, err
			}
		}
	}
	return secrets, nil
}

// isPEMPrivateKeyFile reports whether relPath under data is a small regular
// file containing a PEM-encoded private key block (e.g. PRIVATE KEY, RSA
// PRIVATE KEY, EC PRIVATE KEY, ENCRYPTED PRIVATE KEY, OPENSSH PRIVATE KEY).
func isPEMPrivateKeyFile(data *os.Root, relPath string) bool {
	info, err := data.Lstat(relPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxPEMPrivateKeyInspectBytes {
		return false
	}
	f, err := data.Open(relPath)
	if err != nil {
		return false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxPEMPrivateKeyInspectBytes+1))
	if err != nil || int64(len(raw)) > maxPEMPrivateKeyInspectBytes {
		return false
	}
	for rest := raw; len(rest) > 0; {
		block, next := pem.Decode(rest)
		if block == nil {
			return false
		}
		if strings.HasSuffix(block.Type, "PRIVATE KEY") {
			return true
		}
		rest = next
	}
	return false
}

// peerPrivateCopyCandidates lists any legacy files placed under peer-private
// path namespaces inside material-replicas/ (e.g. material-replicas/master.key
// or material-replicas/cluster-enrollment/server.key). It inspects only the
// registered secret top-level names under material-replicas/, never walking
// canonical hex buckets.
func peerPrivateCopyCandidates(data *os.Root) ([]materialsync.Candidate, error) {
	topLevels := map[string]bool{}
	for _, class := range []MaterialClass{MaterialMasterSecret, MaterialMemberIdentity} {
		for _, reg := range memberdata.ClassPaths(class) {
			topLevels[reg.TopLevel()] = true
		}
	}
	var candidates []materialsync.Candidate
	for top := range topLevels {
		relInReplicas := path.Join(materialCopiesDirectory, top)
		info, err := data.Lstat(relInReplicas)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			if info.Mode().IsRegular() && isSecretRegisteredRelPath(top) {
				candidates = append(candidates, materialsync.Candidate{Path: relInReplicas, ModTime: info.ModTime(), Data: false})
			}
			continue
		}
		if err := fs.WalkDir(data.FS(), relInReplicas, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if errors.Is(walkErr, os.ErrNotExist) {
					return nil
				}
				return walkErr
			}
			if d.IsDir() || !d.Type().IsRegular() {
				return nil
			}
			underReplicas := strings.TrimPrefix(p, materialCopiesDirectory+"/")
			if !isSecretRegisteredRelPath(underReplicas) {
				return nil
			}
			fi, err := d.Info()
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			candidates = append(candidates, materialsync.Candidate{Path: p, ModTime: fi.ModTime(), Data: false})
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return candidates, nil
}
